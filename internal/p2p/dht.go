package p2p

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	"github.com/libp2p/go-libp2p-kad-dht/dual"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/p2p/discovery/mdns"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/moltbunker/moltbunker/internal/identity"
	"github.com/moltbunker/moltbunker/internal/logging"
	"github.com/moltbunker/moltbunker/internal/util"
	"github.com/moltbunker/moltbunker/pkg/types"
)

// DHTConfig contains DHT configuration
type DHTConfig struct {
	Port           int
	BootstrapPeers []string // Explicit peers override discovery and saved addresses.
	EnableMDNS     bool
	EnableNAT      bool // Enable NAT traversal (AutoNAT, port mapping, relay, hole punching)
	ExternalIP     string
	AnnounceAddrs  []string
	MaxPeers       int

	// Connection manager watermarks for automatic pruning.
	// When connections exceed HighWatermark, the manager prunes down to LowWatermark.
	ConnManagerLowWatermark  int
	ConnManagerHighWatermark int

	// AddressBookPath is the file path for persisting the peer address book.
	// If empty, the address book is kept in memory only.
	AddressBookPath string

	// DNSBootstrap configures DNS-based bootstrap peer resolution.
	// Try DNS, HTTP and static peers in order until a connection succeeds.
	// If nil, the default BootstrapConfig is used for DNS resolution.
	DNSBootstrap *BootstrapConfig
}

// DHT implements Kademlia DHT for node discovery
type DHT struct {
	host            host.Host
	dht             *dual.DHT
	mdns            mdns.Service
	peers           map[types.NodeID]*types.Node
	peersMu         sync.RWMutex
	config          *DHTConfig
	keyManager      *identity.KeyManager
	localNode       *types.Node
	addressBook     *AddressBook
	addressBookPath string

	// Callbacks
	onPeerConnected    func(*types.Node)
	onPeerDisconnected func(*types.Node)
}

// DefaultBootstrapPeers returns default bootstrap peers.
// It returns the first usable addresses from DNS or HTTP.
// We intentionally do NOT fall back to public IPFS/libp2p bootstrap nodes
// to avoid untrusted peers polluting our routing table.
func DefaultBootstrapPeers() []string {
	resolved := BootstrapPeerStrings(DefaultBootstrapConfig())
	if len(resolved) > 0 {
		return resolved
	}

	logging.Info("no bootstrap peers resolved",
		logging.Component("dht"))
	return []string{}
}

// Both networks use peer routing. Neither needs content provider records.
func newPeerDHT(h host.Host) (*dual.DHT, error) {
	return dual.New(h, dual.DHTOption(
		dht.Mode(dht.ModeAutoServer),
		dht.ProtocolPrefix("/moltbunker"),
		dht.BucketSize(20),
		dht.DisableProviders(),
	))
}

// NewDHT creates a new DHT instance
func NewDHT(ctx context.Context, config *DHTConfig, keyManager *identity.KeyManager) (*DHT, error) {
	if config == nil {
		config = &DHTConfig{
			Port:       9000,
			EnableMDNS: true,
			EnableNAT:  true,
			MaxPeers:   50,
		}
	}

	// Build listen addresses
	listenAddrs := []string{
		fmt.Sprintf("/ip4/0.0.0.0/tcp/%d", config.Port),
		fmt.Sprintf("/ip6/::/tcp/%d", config.Port),
	}

	// Build libp2p options
	opts := []libp2p.Option{
		libp2p.ListenAddrStrings(listenAddrs...),
	}

	// Configure resource manager to prevent resource exhaustion from connection flooding
	rm, err := NewResourceManager()
	if err != nil {
		logging.Warn("failed to create resource manager, continuing without it", "error", err)
	} else {
		opts = append(opts, libp2p.ResourceManager(rm))
	}

	// Configure connection manager with watermark-based pruning
	{
		low := config.ConnManagerLowWatermark
		if low <= 0 {
			low = DefaultConnManagerLowWatermark
		}
		high := config.ConnManagerHighWatermark
		if high <= 0 {
			high = DefaultConnManagerHighWatermark
		}
		cm, cmErr := NewConnectionManager(low, high, DefaultConnManagerGracePeriod)
		if cmErr != nil {
			logging.Warn("failed to create connection manager, continuing without it", "error", cmErr)
		} else {
			opts = append(opts, libp2p.ConnectionManager(cm))
		}
	}

	// Enable NAT traversal options when configured
	if config.EnableNAT {
		opts = append(opts,
			libp2p.NATPortMap(),         // Automatic port mapping via UPnP/NAT-PMP
			libp2p.EnableNATService(),   // Help other nodes determine their NAT status
			libp2p.EnableRelay(),        // Act as a relay for nodes behind NAT
			libp2p.EnableHolePunching(), // Direct connection upgrade via hole punching
		)
	}

	// Add external addresses if configured
	if config.ExternalIP != "" {
		extAddr := fmt.Sprintf("/ip4/%s/tcp/%d", config.ExternalIP, config.Port)
		opts = append(opts, libp2p.AddrsFactory(func(addrs []ma.Multiaddr) []ma.Multiaddr {
			extMA, err := ma.NewMultiaddr(extAddr)
			if err == nil {
				addrs = append(addrs, extMA)
			}
			return addrs
		}))
	}

	// Add announce addresses
	if len(config.AnnounceAddrs) > 0 {
		var announceAddrs []ma.Multiaddr
		for _, addr := range config.AnnounceAddrs {
			maddr, err := ma.NewMultiaddr(addr)
			if err == nil {
				announceAddrs = append(announceAddrs, maddr)
			}
		}
		if len(announceAddrs) > 0 {
			opts = append(opts, libp2p.AddrsFactory(func(addrs []ma.Multiaddr) []ma.Multiaddr {
				return append(addrs, announceAddrs...)
			}))
		}
	}

	// Create libp2p host
	h, err := libp2p.New(opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create libp2p host: %w", err)
	}

	return newDHTWithHost(ctx, config, keyManager, h)
}

func newDHTWithHost(ctx context.Context, config *DHTConfig, keyManager *identity.KeyManager, h host.Host) (*DHT, error) {
	dhtInstance, err := newPeerDHT(h)
	if err != nil {
		_ = h.Close()
		return nil, fmt.Errorf("failed to create DHT: %w", err)
	}

	d := &DHT{
		host:        h,
		dht:         dhtInstance,
		peers:       make(map[types.NodeID]*types.Node),
		config:      config,
		keyManager:  keyManager,
		addressBook: NewAddressBook(),
	}

	// Create local node info
	d.localNode = d.createLocalNode()

	// Preserve an unreadable address book instead of overwriting it on shutdown.
	if config.AddressBookPath != "" {
		if err := d.addressBook.Load(config.AddressBookPath); err != nil {
			logging.Warn("failed to load address book", "error", err, logging.Component("dht"))
		} else {
			d.addressBookPath = config.AddressBookPath
		}
	}

	// Set up connection notifier
	h.Network().Notify(&network.NotifyBundle{
		ConnectedF: func(n network.Network, conn network.Conn) {
			d.handlePeerConnected(conn.RemotePeer())
		},
		DisconnectedF: func(n network.Network, conn network.Conn) {
			d.handlePeerDisconnected(conn.RemotePeer())
		},
	})

	// Start mDNS if enabled
	if config.EnableMDNS {
		notifee := &mdnsNotifee{dht: d}
		mdnsService := mdns.NewMdnsService(h, "moltbunker-discovery", notifee)
		if mdnsService != nil {
			d.mdns = mdnsService
		}
	}

	// Offline startup is allowed, but a canceled caller no longer needs a host.
	if err := d.Bootstrap(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, errors.Join(ctx.Err(), d.Close())
		}
		logging.Warn("peer discovery started in degraded mode", logging.Err(err), logging.Component("dht"))
	}

	return d, nil
}

// createLocalNode creates the local node info
func (d *DHT) createLocalNode() *types.Node {
	var nodeID types.NodeID

	if d.keyManager != nil {
		nodeID = d.keyManager.NodeID()
	} else {
		nodeID = nodeIDForPeer(d.host.ID())
	}

	// Get addresses
	addrs := d.host.Addrs()
	address := ""
	port := d.config.Port

	for _, addr := range addrs {
		addrStr := addr.String()
		// Prefer non-localhost addresses
		if !strings.Contains(addrStr, "127.0.0.1") && !strings.Contains(addrStr, "::1") {
			address = addrStr
			break
		}
	}

	if address == "" && len(addrs) > 0 {
		address = addrs[0].String()
	}

	return &types.Node{
		ID:       nodeID,
		Address:  address,
		Port:     port,
		LastSeen: time.Now(),
		Capabilities: types.NodeCapabilities{
			ContainerRuntime: true,
			TorSupport:       true,
		},
	}
}

// Bootstrap tries the next source if a whole set of resolved peers is unreachable.
func (d *DHT) Bootstrap(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	cfg := d.config.DNSBootstrap
	explicit := len(d.config.BootstrapPeers) > 0
	if explicit {
		cfg = &BootstrapConfig{StaticPeers: d.config.BootstrapPeers}
	}
	connected := tryBootstrapSources(ctx, cfg, func(peers []peer.AddrInfo) bool {
		return d.connectBootstrapPeers(ctx, peers)
	})
	if !connected && !explicit && ctx.Err() == nil {
		connected = d.connectBootstrapPeers(ctx, d.savedBootstrapPeers())
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.dht.Bootstrap(ctx); err != nil {
		return fmt.Errorf("DHT bootstrap failed: %w", err)
	}
	if !connected {
		return errors.New("no bootstrap peers connected")
	}
	return nil
}

// Share a time budget across each source so slow peers cannot block fallback.
func (d *DHT) connectBootstrapPeers(ctx context.Context, peers []peer.AddrInfo) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
dial:
	for _, pi := range peers {
		if pi.ID == d.host.ID() || len(pi.Addrs) == 0 {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			break dial
		}
		wg.Add(1)
		util.SafeGoWithName("dht-bootstrap-connect", func() {
			defer wg.Done()
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			err := d.host.Connect(ctx, pi)
			if err == nil {
				d.addressBook.AddPeer(pi.ID, pi.Addrs, "bootstrap")
			}
			d.addressBook.RecordConnectionAttempt(pi.ID, err == nil)
		})
	}
	wg.Wait()
	for _, pi := range peers {
		if pi.ID != d.host.ID() && d.host.Network().Connectedness(pi.ID) == network.Connected {
			return true
		}
	}
	return false
}

// handlePeerConnected handles new peer connections
func (d *DHT) handlePeerConnected(peerID peer.ID) {
	node := d.peerIDToNode(peerID)

	d.peersMu.Lock()
	d.peers[node.ID] = node
	callback := d.onPeerConnected
	d.peersMu.Unlock()

	// Track in address book
	addrs := d.host.Peerstore().Addrs(peerID)
	if len(addrs) > 0 {
		d.addressBook.AddPeer(peerID, addrs, "dht")
	}

	if callback != nil {
		callback(node)
	}
}

// handlePeerDisconnected handles peer disconnections
func (d *DHT) handlePeerDisconnected(peerID peer.ID) {
	node := d.peerIDToNode(peerID)

	d.peersMu.Lock()
	delete(d.peers, node.ID)
	callback := d.onPeerDisconnected
	d.peersMu.Unlock()

	// Update last seen in address book (peer was known until now)
	d.addressBook.UpdateLastSeen(peerID)

	if callback != nil {
		callback(node)
	}
}

// peerIDToNode converts a peer.ID to a types.Node
func (d *DHT) peerIDToNode(peerID peer.ID) *types.Node {
	node := nodeFromPeerInfo(peer.AddrInfo{ID: peerID, Addrs: d.host.Peerstore().Addrs(peerID)})
	ip, err := netip.ParseAddr(extractIPFromMultiaddr(node.Address))
	if err == nil && ip.IsGlobalUnicast() && !ip.IsPrivate() {
		if loc, err := NewGeoLocator().GetLocationFromIP(ip.String()); err == nil && loc != nil {
			node.Country = loc.Country
			node.Region = GetRegionFromCountry(loc.Country)
		}
	}
	return node
}

func nodeFromPeerInfo(info peer.AddrInfo) *types.Node {
	address := ""
	port := 0

	for _, addr := range info.Addrs {
		addrStr := addr.String()
		// Parse address to extract IP and port
		if strings.Contains(addrStr, "/tcp/") {
			address = addrStr
			// Extract port from multiaddr
			parts := strings.Split(addrStr, "/tcp/")
			if len(parts) > 1 {
				portParts := strings.Split(parts[1], "/")
				if len(portParts) > 0 {
					// If parsing fails, port keeps its zero value, which is fine.
					_, _ = fmt.Sscanf(portParts[0], "%d", &port)
				}
			}
			break
		}
	}

	return &types.Node{
		ID:       nodeIDForPeer(info.ID),
		Address:  address,
		Port:     port,
		LastSeen: time.Now(),
		Capabilities: types.NodeCapabilities{
			ContainerRuntime: true,
			TorSupport:       true,
		},
	}
}

// extractIPFromMultiaddr extracts IP address from multiaddr string
func extractIPFromMultiaddr(addr string) string {
	// /ip4/1.2.3.4/tcp/9000 -> 1.2.3.4
	if strings.HasPrefix(addr, "/ip4/") {
		parts := strings.Split(addr, "/")
		if len(parts) > 2 {
			return parts[2]
		}
	}
	return ""
}

func nodeIDForPeer(id peer.ID) types.NodeID {
	return sha256.Sum256([]byte(id))
}

// LookupNode resolves a single recipient. An application node ID is a digest,
// so it cannot be decoded into a libp2p peer ID.
func (d *DHT) LookupNode(ctx context.Context, targetID types.NodeID) (*types.Node, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if node, ok := d.GetPeer(targetID); ok && node != nil && node.ID == targetID {
		return node, nil
	}

	// Only query libp2p for a known peer whose derived ID matches the request.
	if d.host != nil && d.dht != nil {
		for _, id := range d.host.Peerstore().Peers() {
			if id == d.host.ID() || nodeIDForPeer(id) != targetID {
				continue
			}
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			info, err := d.dht.FindPeer(ctx, id)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				return nil, fmt.Errorf("find peer: %w", err)
			}
			if info.ID == id {
				return nodeFromPeerInfo(info), nil
			}
			break
		}
	}
	return nil, fmt.Errorf("peer not found: %s", targetID.String()[:16])
}

// FindNode returns discovery candidates. Directed callers must use LookupNode.
func (d *DHT) FindNode(ctx context.Context, targetID types.NodeID) ([]*types.Node, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if node, ok := d.GetPeer(targetID); ok && node != nil && node.ID == targetID {
		return []*types.Node{node}, nil
	}
	return d.GetConnectedPeers(), nil
}

// GetConnectedPeers returns all currently connected peers
func (d *DHT) GetConnectedPeers() []*types.Node {
	connectedPeers := d.host.Network().Peers()
	nodes := make([]*types.Node, 0, len(connectedPeers))

	for _, pID := range connectedPeers {
		node := d.peerIDToNode(pID)
		nodes = append(nodes, node)
	}

	return nodes
}

// AddPeer adds a peer to the peer list
func (d *DHT) AddPeer(node *types.Node) {
	d.peersMu.Lock()
	defer d.peersMu.Unlock()
	node.LastSeen = time.Now()
	d.peers[node.ID] = node
}

// GetPeer retrieves a peer by node ID
func (d *DHT) GetPeer(nodeID types.NodeID) (*types.Node, bool) {
	d.peersMu.RLock()
	defer d.peersMu.RUnlock()
	node, exists := d.peers[nodeID]
	return node, exists
}

// GetPeers returns all known peers
func (d *DHT) GetPeers() []*types.Node {
	d.peersMu.RLock()
	defer d.peersMu.RUnlock()

	peers := make([]*types.Node, 0, len(d.peers))
	for _, node := range d.peers {
		peers = append(peers, node)
	}
	return peers
}

// LocalNode returns the local node info
func (d *DHT) LocalNode() *types.Node {
	return d.localNode
}

// Host returns the libp2p host
func (d *DHT) Host() host.Host {
	return d.host
}

// PeerCount returns the number of connected peers
func (d *DHT) PeerCount() int {
	return len(d.host.Network().Peers())
}

// SetPeerConnectedCallback sets the callback for peer connections
func (d *DHT) SetPeerConnectedCallback(cb func(*types.Node)) {
	d.peersMu.Lock()
	defer d.peersMu.Unlock()
	d.onPeerConnected = cb
}

// SetPeerDisconnectedCallback sets the callback for peer disconnections
func (d *DHT) SetPeerDisconnectedCallback(cb func(*types.Node)) {
	d.peersMu.Lock()
	defer d.peersMu.Unlock()
	d.onPeerDisconnected = cb
}

// ConnectToPeer connects to a specific peer address
func (d *DHT) ConnectToPeer(ctx context.Context, addr string) error {
	peerInfo, err := peer.AddrInfoFromString(addr)
	if err != nil {
		return fmt.Errorf("invalid peer address: %w", err)
	}

	d.host.Peerstore().AddAddrs(peerInfo.ID, peerInfo.Addrs, peerstore.PermanentAddrTTL)

	if err := d.host.Connect(ctx, *peerInfo); err != nil {
		return fmt.Errorf("failed to connect to peer: %w", err)
	}

	return nil
}

// Addresses returns the multiaddresses this node is listening on
func (d *DHT) Addresses() []string {
	addrs := d.host.Addrs()
	peerID := d.host.ID()

	fullAddrs := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		fullAddrs = append(fullAddrs, fmt.Sprintf("%s/p2p/%s", addr.String(), peerID.String()))
	}

	return fullAddrs
}

// AddressBook returns the address book for this DHT instance.
func (d *DHT) AddressBook() *AddressBook {
	return d.addressBook
}

// Only retry peers we have dialed successfully, never arbitrary inbound peers.
func (d *DHT) savedEntries() []*AddressEntry {
	limit := d.config.MaxPeers
	if limit <= 0 {
		limit = 50
	}
	saved := make([]*AddressEntry, 0)
	for _, entry := range d.addressBook.GetBestPeers(limit) {
		if entry.ConnSuccess > 0 && entry.PeerID != d.host.ID() {
			saved = append(saved, entry)
		}
	}
	return saved
}

func (d *DHT) savedBootstrapPeers() []peer.AddrInfo {
	var peers []peer.AddrInfo
	for _, entry := range d.savedEntries() {
		pi := peer.AddrInfo{ID: entry.PeerID}
		for _, raw := range entry.Addrs {
			if addr, err := ma.NewMultiaddr(raw); err == nil {
				pi.Addrs = append(pi.Addrs, addr)
			}
		}
		if len(pi.Addrs) > 0 {
			peers = append(peers, pi)
		}
	}
	return peers
}

// Close closes the DHT and its underlying libp2p host.
// Both resources are closed regardless of individual errors.
func (d *DHT) Close() error {
	if d.mdns != nil {
		_ = d.mdns.Close()
	}
	dhtErr := d.dht.Close()
	hostErr := d.host.Close()
	var saveErr error
	if d.addressBookPath != "" {
		saveErr = saveAddressEntries(d.addressBookPath, d.savedEntries())
	}
	return errors.Join(dhtErr, hostErr, saveErr)
}

// mdnsNotifee handles mDNS peer discovery
type mdnsNotifee struct {
	dht *DHT
}

func (m *mdnsNotifee) HandlePeerFound(pi peer.AddrInfo) {
	// Don't connect to ourselves
	if pi.ID == m.dht.host.ID() {
		return
	}

	// Add addresses to peerstore
	m.dht.host.Peerstore().AddAddrs(pi.ID, pi.Addrs, peerstore.TempAddrTTL)

	// Track in address book
	m.dht.addressBook.AddPeer(pi.ID, pi.Addrs, "mdns")

	// Try to connect
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := m.dht.host.Connect(ctx, pi); err != nil {
		m.dht.addressBook.RecordConnectionAttempt(pi.ID, false)
		// Connection failed, but that's okay for mDNS discovery
		return
	}
	m.dht.addressBook.RecordConnectionAttempt(pi.ID, true)
}
