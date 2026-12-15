package p2p

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"

	"github.com/moltbunker/moltbunker/pkg/types"
)

func TestBootstrapFallbackAndRestart(t *testing.T) {
	net, err := mocknet.FullMeshLinked(4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = net.Close() })
	hosts := net.Hosts()
	seed := hosts[0]
	addr := fmt.Sprintf("%s/p2p/%s", seed.Addrs()[0], seed.ID())
	stale := "/ip4/127.0.0.1/tcp/9000/p2p/" + randTestPeerID(t).String()
	path := filepath.Join(t.TempDir(), "addressbook.json")
	cfg := &BootstrapConfig{
		DNSDomains: []string{"example.test"},
		resolver: &mockDNSResolver{records: map[string][]string{
			"_dnsaddr.example.test": {"dnsaddr=" + stale},
		}},
		HTTPEndpoints: []string{"https://example.test/peers"},
		httpClient: &mockHTTPClient{
			statusCode: http.StatusOK,
			body:       fmt.Sprintf(`{"peers":[{"addrs":[%q]}]}`, addr),
		},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := func(i int, dns *BootstrapConfig, explicit ...string) *DHT {
		t.Helper()
		d, err := newDHTWithHost(ctx, &DHTConfig{
			DNSBootstrap: dns, BootstrapPeers: explicit, AddressBookPath: path,
		}, nil, hosts[i])
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	first := start(1, cfg)
	if first.host.Network().Connectedness(seed.ID()) != network.Connected {
		t.Fatal("unreachable DNS peer prevented HTTP fallback")
	}
	first.addressBook.AddPeer(hosts[2].ID(), hosts[2].Addrs(), "dht")
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	saved := NewAddressBook()
	if err := saved.Load(path); err != nil {
		t.Fatal(err)
	}
	if entries := saved.GetPeers(); len(entries) != 1 || entries[0].PeerID != seed.ID() {
		t.Fatalf("expected only the successfully dialed peer, got %v", entries)
	}

	// Explicit peers override both configured and persisted sources.
	offline := start(2, cfg, stale)
	if offline.PeerCount() != 0 || offline.Bootstrap(ctx) == nil {
		t.Fatal("expected degraded startup with only the unreachable explicit peer")
	}
	if err := offline.Close(); err != nil {
		t.Fatal(err)
	}

	restarted := start(3, &BootstrapConfig{})
	defer func() {
		if err := restarted.Close(); err != nil {
			t.Error(err)
		}
	}()
	if restarted.host.Network().Connectedness(seed.ID()) != network.Connected {
		t.Fatal("failed to reconnect using saved addresses")
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if err := restarted.Bootstrap(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled bootstrap, got %v", err)
	}
}

func TestLookupNodeSeparatesRecipientsFromDiscovery(t *testing.T) {
	net, err := mocknet.FullMeshLinked(2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = net.Close() })
	hosts := net.Hosts()
	local, remote := hosts[0], hosts[1]
	peers, err := newPeerDHT(local)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peers.Close() })
	d := &DHT{host: local, dht: peers, peers: make(map[types.NodeID]*types.Node)}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Give the local peerstore a dialable address without populating the
	// application cache. Inbound connections may have no advertised address.
	if err := local.Connect(ctx, peer.AddrInfo{ID: remote.ID(), Addrs: remote.Addrs()}); err != nil {
		t.Fatal(err)
	}
	id := nodeIDForPeer(remote.ID())
	exact, err := d.LookupNode(ctx, id)
	if err != nil || exact == nil || exact.ID != id || exact.Address == "" {
		t.Fatalf("cold lookup got %v, error %v", exact, err)
	}
	d.AddPeer(exact)
	if cached, err := d.LookupNode(ctx, id); err != nil || cached != exact {
		t.Fatalf("cached lookup got %v, error %v", cached, err)
	}

	missing := types.NodeID{9}
	if candidates, err := d.FindNode(ctx, missing); err != nil || len(candidates) != 1 || candidates[0].ID != id {
		t.Fatalf("discovery got %v, error %v", candidates, err)
	}
	r := &Router{dht: d, peers: make(map[types.NodeID]*PeerConnection)}
	if err := r.SendMessage(ctx, missing, &types.Message{}); err == nil || len(r.peers) != 0 {
		t.Fatal("missing recipient must not select or cache a neighbor")
	}
	d.peers[missing] = exact
	if node, err := d.LookupNode(ctx, missing); err == nil || node != nil {
		t.Fatal("accepted a mismatched cached identity")
	}
	cancel()
	if _, err := d.LookupNode(ctx, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled lookup, got %v", err)
	}
}
