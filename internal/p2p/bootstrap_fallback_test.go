package p2p

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

func TestTryBootstrapSources(t *testing.T) {
	const id = "/p2p/QmNnooDu7bfjPFoTZYxMNLWUQJyrVwtbZg5gBMjTezGAJN"
	const (
		dns      = "/ip4/127.0.0.1/tcp/9000"
		alt      = "/ip4/127.0.0.1/tcp/9001"
		httpAddr = "/ip4/127.0.0.1/tcp/9002"
		static   = "/ip4/127.0.0.1/tcp/9003"
	)
	cfg := &BootstrapConfig{
		DNSDomains: []string{"a.test", "b.test"},
		resolver: &mockDNSResolver{records: map[string][]string{
			"_dnsaddr.a.test": {"dnsaddr=" + dns + id},
			"_dnsaddr.b.test": {"dnsaddr=" + dns + id, "dnsaddr=" + alt + id},
		}},
		HTTPEndpoints: []string{"https://example.test/peers"},
		httpClient: &mockHTTPClient{
			statusCode: http.StatusOK,
			body:       `{"peers":[{"addrs":["` + httpAddr + id + `"]}]}`,
		},
		StaticPeers: []string{"invalid", static + id},
	}

	for _, tt := range []struct {
		name   string
		accept string
		want   []string
	}{
		{"DNS", dns, []string{dns, alt}},
		{"HTTP", httpAddr, []string{dns, alt, httpAddr}},
		{"static", static, []string{dns, alt, httpAddr, static}},
		{"exhausted", "", []string{dns, alt, httpAddr, static}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			ok := tryBootstrapSources(context.Background(), cfg, func(peers []peer.AddrInfo) bool {
				if len(peers) != 1 || len(peers[0].Addrs) == 0 {
					t.Fatalf("expected one peer with addresses, got %v", peers)
				}
				for _, addr := range peers[0].Addrs {
					got = append(got, addr.String())
				}
				return peers[0].Addrs[0].String() == tt.accept
			})
			if ok != (tt.accept != "") || !slices.Equal(got, tt.want) {
				t.Fatalf("got %v (accepted %v), want %v (accept %q)", got, ok, tt.want, tt.accept)
			}
		})
	}
}

type cancelBootstrapLookup struct {
	t      *testing.T
	cancel context.CancelFunc
	calls  []string
}

func (c *cancelBootstrapLookup) checkContext(ctx context.Context, name string, limit time.Duration) {
	c.t.Helper()
	c.calls = append(c.calls, name)
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > limit {
		c.t.Fatalf("expected lookup deadline within %v", limit)
	}
	c.cancel()
	if ctx.Err() != context.Canceled {
		c.t.Fatal("parent cancellation did not reach lookup")
	}
}

func (c *cancelBootstrapLookup) LookupTXT(ctx context.Context, name string) ([]string, error) {
	c.checkContext(ctx, name, time.Second)
	return nil, context.Canceled
}

func (c *cancelBootstrapLookup) Do(req *http.Request) (*http.Response, error) {
	c.checkContext(req.Context(), req.URL.Host, httpBootstrapTimeout)
	return nil, context.Canceled
}

func TestTryBootstrapSourcesCancellation(t *testing.T) {
	for _, source := range []string{"DNS", "HTTP"} {
		t.Run(source, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			lookup := &cancelBootstrapLookup{t: t, cancel: cancel}
			cfg := &BootstrapConfig{
				ResolveTimeout: time.Second,
				HTTPEndpoints:  []string{"https://a.test", "https://b.test"},
				StaticPeers:    []string{"/ip4/127.0.0.1/tcp/9000/p2p/QmNnooDu7bfjPFoTZYxMNLWUQJyrVwtbZg5gBMjTezGAJN"},
				resolver:       lookup,
				httpClient:     lookup,
			}
			want := "a.test"
			if source == "DNS" {
				cfg.DNSDomains = []string{"a.test", "b.test"}
				want = "_dnsaddr.a.test"
			}
			ok := tryBootstrapSources(ctx, cfg, func([]peer.AddrInfo) bool {
				t.Fatal("tried peers after cancellation")
				return false
			})
			if ok || !slices.Equal(lookup.calls, []string{want}) {
				t.Fatalf("got calls %v (accepted %v), want only %q", lookup.calls, ok, want)
			}
		})
	}
}
