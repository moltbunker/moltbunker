package p2p

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/moltbunker/moltbunker/internal/logging"
)

const (
	// DefaultDNSResolveTimeout is the timeout for DNS-based bootstrap resolution.
	DefaultDNSResolveTimeout = 10 * time.Second

	httpBootstrapTimeout = 10 * time.Second

	// DefaultBootstrapDomain is the primary DNS domain for bootstrap peers.
	DefaultBootstrapDomain = "bootstrap.moltbunker.com"

	// dnsaddrPrefix is the TXT record prefix for dnsaddr multiaddrs.
	dnsaddrPrefix = "dnsaddr="
)

// BootstrapConfig holds configuration for bootstrap peer resolution,
// combining DNS-based discovery with HTTP and static fallback peers.
type BootstrapConfig struct {
	// DNSDomains is the list of DNS domains to resolve for bootstrap peers.
	// Each domain should have _dnsaddr.<domain> TXT records containing
	// multiaddr strings prefixed with "dnsaddr=".
	DNSDomains []string

	// HTTPEndpoints is a list of HTTP(S) URLs to query for bootstrap peers
	// when DNS yields no usable peers. The endpoint must return JSON matching
	// the BootstrapResponse format ({"peers": [...]}).
	HTTPEndpoints []string

	// StaticPeers is a list of static fallback multiaddr strings used when
	// neither DNS nor HTTP yields usable peers.
	StaticPeers []string

	// ResolveTimeout is the maximum time allowed for DNS resolution per domain.
	// Defaults to DefaultDNSResolveTimeout if zero.
	ResolveTimeout time.Duration

	// resolver is an injectable DNS resolver for testing. If nil, the
	// default net.Resolver is used.
	resolver dnsResolver

	// httpClient is an injectable HTTP client for testing. If nil, a
	// default client with 10s timeout is used.
	httpClient httpDoer
}

// dnsResolver abstracts DNS TXT lookups for testing.
type dnsResolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// httpDoer abstracts HTTP requests for testing.
type httpDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// DefaultBootstrapConfig returns a BootstrapConfig with sensible defaults.
// StaticPeers is empty — we do NOT use public IPFS nodes as fallbacks to
// prevent untrusted peers from influencing our DHT routing table.
// Once testnet bootstrap nodes are deployed, add them to StaticPeers here.
func DefaultBootstrapConfig() *BootstrapConfig {
	return &BootstrapConfig{
		DNSDomains: []string{
			DefaultBootstrapDomain,
		},
		HTTPEndpoints: []string{
			"https://api.moltbunker.com/v1/bootstrap",
		},
		StaticPeers:    []string{},
		ResolveTimeout: DefaultDNSResolveTimeout,
	}
}

// resolveTimeout returns the configured timeout or the default.
func (bc *BootstrapConfig) resolveTimeout() time.Duration {
	if bc.ResolveTimeout > 0 {
		return bc.ResolveTimeout
	}
	return DefaultDNSResolveTimeout
}

// getResolver returns the configured resolver or the default net.Resolver.
func (bc *BootstrapConfig) getResolver() dnsResolver {
	if bc.resolver != nil {
		return bc.resolver
	}
	return &net.Resolver{}
}

// getHTTPClient returns the configured HTTP client or a default with 10s timeout.
func (bc *BootstrapConfig) getHTTPClient() httpDoer {
	if bc.httpClient != nil {
		return bc.httpClient
	}
	return &http.Client{Timeout: httpBootstrapTimeout}
}

// httpBootstrapPeer matches the JSON format returned by GET /v1/bootstrap.
type httpBootstrapPeer struct {
	NodeID  string   `json:"node_id"`
	Addrs   []string `json:"addrs"`
	Region  string   `json:"region,omitempty"`
	Country string   `json:"country,omitempty"`
}

// httpBootstrapResponse matches the JSON format returned by GET /v1/bootstrap.
type httpBootstrapResponse struct {
	Peers []httpBootstrapPeer `json:"peers"`
}

// ResolveHTTPBootstrap fetches bootstrap peers from an HTTP(S) endpoint.
// The endpoint must return JSON with {"peers": [{node_id, addrs, ...}]}.
// Each addr entry should be a multiaddr string including /p2p/<peerID>.
func ResolveHTTPBootstrap(url string, cfg *BootstrapConfig) ([]peer.AddrInfo, error) {
	return resolveHTTPBootstrap(context.Background(), url, cfg)
}

func resolveHTTPBootstrap(ctx context.Context, url string, cfg *BootstrapConfig) ([]peer.AddrInfo, error) {
	if cfg == nil {
		cfg = DefaultBootstrapConfig()
	}

	httpClient := cfg.getHTTPClient()

	ctx, cancel := context.WithTimeout(ctx, httpBootstrapTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create HTTP request for %s: %w", url, err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTP bootstrap request to %s failed: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP bootstrap %s returned status %d", url, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024)) // 1MB limit
	if err != nil {
		return nil, fmt.Errorf("read HTTP bootstrap response from %s: %w", url, err)
	}

	var result httpBootstrapResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parse HTTP bootstrap response from %s: %w", url, err)
	}

	var peers []peer.AddrInfo
	seen := make(map[peer.ID]int)

	for _, bp := range result.Peers {
		for _, addrStr := range bp.Addrs {
			maddr, err := ma.NewMultiaddr(addrStr)
			if err != nil {
				logging.Debug("skipping invalid multiaddr from HTTP bootstrap",
					logging.Component("bootstrap"))
				continue
			}

			addrInfo, err := peer.AddrInfoFromP2pAddr(maddr)
			if err != nil {
				logging.Debug("skipping multiaddr without peer ID from HTTP bootstrap",
					logging.Component("bootstrap"))
				continue
			}

			if idx, exists := seen[addrInfo.ID]; exists {
				peers[idx].Addrs = append(peers[idx].Addrs, addrInfo.Addrs...)
			} else {
				seen[addrInfo.ID] = len(peers)
				peers = append(peers, *addrInfo)
			}
		}
	}

	return peers, nil
}

// ResolveDNSBootstrap resolves _dnsaddr TXT records for the given domain
// and returns the parsed peer addresses. The TXT record format follows the
// dnsaddr multiaddr convention: each TXT record value is prefixed with
// "dnsaddr=" followed by a full multiaddr string including /p2p/<peerID>.
//
// For example, a TXT record at _dnsaddr.bootstrap.moltbunker.com might contain:
//
//	dnsaddr=/ip4/1.2.3.4/tcp/9000/p2p/12D3KooW...
func ResolveDNSBootstrap(domain string, cfg *BootstrapConfig) ([]peer.AddrInfo, error) {
	return resolveDNSBootstrap(context.Background(), domain, cfg)
}

func resolveDNSBootstrap(ctx context.Context, domain string, cfg *BootstrapConfig) ([]peer.AddrInfo, error) {
	if cfg == nil {
		cfg = DefaultBootstrapConfig()
	}

	resolver := cfg.getResolver()
	timeout := cfg.resolveTimeout()

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	lookupName := "_dnsaddr." + domain
	txtRecords, err := resolver.LookupTXT(ctx, lookupName)
	if err != nil {
		return nil, fmt.Errorf("DNS TXT lookup for %s failed: %w", lookupName, err)
	}

	var peers []peer.AddrInfo
	seen := make(map[peer.ID]int) // peerID -> index in peers slice

	for _, txt := range txtRecords {
		if !strings.HasPrefix(txt, dnsaddrPrefix) {
			continue
		}

		addrStr := strings.TrimPrefix(txt, dnsaddrPrefix)
		addrStr = strings.TrimSpace(addrStr)
		if addrStr == "" {
			continue
		}

		maddr, err := ma.NewMultiaddr(addrStr)
		if err != nil {
			logging.Debug("skipping invalid multiaddr from DNS",
				"domain", domain,
				"addr", addrStr,
				"error", err,
				logging.Component("bootstrap"))
			continue
		}

		addrInfo, err := peer.AddrInfoFromP2pAddr(maddr)
		if err != nil {
			logging.Debug("skipping multiaddr without peer ID",
				"domain", domain,
				"addr", addrStr,
				"error", err,
				logging.Component("bootstrap"))
			continue
		}

		// Merge addresses for the same peer
		if idx, exists := seen[addrInfo.ID]; exists {
			peers[idx].Addrs = append(peers[idx].Addrs, addrInfo.Addrs...)
		} else {
			seen[addrInfo.ID] = len(peers)
			peers = append(peers, *addrInfo)
		}
	}

	return peers, nil
}

// ResolveBootstrapPeers returns the first nonempty set of peers from DNS,
// HTTP or the configured static addresses, in that order.
func ResolveBootstrapPeers(cfg *BootstrapConfig) []peer.AddrInfo {
	var result []peer.AddrInfo
	tryBootstrapSources(context.Background(), cfg, func(peers []peer.AddrInfo) bool {
		result = peers
		return true
	})
	return result
}

// tryBootstrapSources offers each nonempty tier until try accepts one.
// A later tier may supply a different address for an unreachable peer.
func tryBootstrapSources(ctx context.Context, cfg *BootstrapConfig, try func([]peer.AddrInfo) bool) bool {
	if cfg == nil {
		cfg = DefaultBootstrapConfig()
	}

	offer := func(source string, resolved []peer.AddrInfo) bool {
		var peers []peer.AddrInfo
		seen := make(map[peer.ID]int)
		for _, pi := range resolved {
			if len(pi.Addrs) == 0 {
				continue
			}
			if i, ok := seen[pi.ID]; ok {
				peers[i].Addrs = append(peers[i].Addrs, pi.Addrs...)
			} else {
				seen[pi.ID] = len(peers)
				peers = append(peers, pi)
			}
		}
		if len(peers) == 0 || ctx.Err() != nil {
			return false
		}
		for i := range peers {
			peers[i].Addrs = ma.Unique(peers[i].Addrs)
		}
		logging.Info("resolved bootstrap peers", "source", source,
			"count", len(peers), logging.Component("bootstrap"))
		return try(peers) && ctx.Err() == nil
	}

	for _, source := range []struct {
		name    string
		targets []string
		resolve func(context.Context, string, *BootstrapConfig) ([]peer.AddrInfo, error)
	}{
		{"DNS", cfg.DNSDomains, resolveDNSBootstrap},
		{"HTTP", cfg.HTTPEndpoints, resolveHTTPBootstrap},
	} {
		var peers []peer.AddrInfo
		for _, target := range source.targets {
			if ctx.Err() != nil {
				return false
			}
			resolved, err := source.resolve(ctx, target, cfg)
			if err != nil {
				if ctx.Err() != nil {
					return false
				}
				logging.Warn("bootstrap resolution failed", "source", source.name,
					logging.Component("bootstrap"))
				continue
			}
			peers = append(peers, resolved...)
		}
		if offer(source.name, peers) {
			return true
		}
	}

	var peers []peer.AddrInfo
	for _, addr := range cfg.StaticPeers {
		if ctx.Err() != nil {
			return false
		}
		if pi, err := peer.AddrInfoFromString(addr); err == nil {
			peers = append(peers, *pi)
		}
	}
	return offer("static", peers)
}

// BootstrapPeerStrings converts a BootstrapConfig into a list of multiaddr
// strings suitable for DHTConfig.BootstrapPeers. It resolves DNS domains
// and falls back to static peers, returning the results as strings.
func BootstrapPeerStrings(cfg *BootstrapConfig) []string {
	peers := ResolveBootstrapPeers(cfg)
	var result []string
	for _, pi := range peers {
		for _, addr := range pi.Addrs {
			full := fmt.Sprintf("%s/p2p/%s", addr.String(), pi.ID.String())
			result = append(result, full)
		}
	}
	return result
}
