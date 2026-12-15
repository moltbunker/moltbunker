package p2p

import (
	"context"
	"errors"
	"testing"
	"time"

	dht "github.com/libp2p/go-libp2p-kad-dht"
	"github.com/libp2p/go-libp2p-kad-dht/dual"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/routing"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
)

func TestPeerDHTDisablesProviderRecords(t *testing.T) {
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

	// A peer using the previous provider-enabled configuration can still
	// communicate over both peer routing protocols.
	other, err := dual.New(remote, dual.DHTOption(
		dht.Mode(dht.ModeAutoServer), dht.ProtocolPrefix("/moltbunker"), dht.BucketSize(20),
	))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := local.Connect(ctx, peer.AddrInfo{ID: remote.ID(), Addrs: remote.Addrs()}); err != nil {
		t.Fatal(err)
	}
	found, err := peers.FindPeer(ctx, remote.ID())
	if err != nil {
		t.Fatal(err)
	}
	if found.ID != remote.ID() || len(found.Addrs) == 0 {
		t.Fatalf("FindPeer returned %v, want the connected peer and its address", found)
	}

	key := peer.ToCid(local.ID())
	for name, network := range map[string]*dht.IpfsDHT{"WAN": peers.WAN, "LAN": peers.LAN} {
		if err := network.Ping(ctx, remote.ID()); err != nil {
			t.Errorf("%s peer ping failed: %v", name, err)
		}
		if err := network.Provide(ctx, key, false); !errors.Is(err, routing.ErrNotSupported) {
			t.Errorf("%s Provide returned %v, want ErrNotSupported", name, err)
		}
		if _, err := network.FindProviders(ctx, key); !errors.Is(err, routing.ErrNotSupported) {
			t.Errorf("%s FindProviders returned %v, want ErrNotSupported", name, err)
		}
	}
}
