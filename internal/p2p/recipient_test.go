package p2p

import (
	"context"
	"errors"
	"testing"

	"github.com/moltbunker/moltbunker/pkg/types"
)

func TestRouterRecipientRejectsMissingOrMismatchedPeer(t *testing.T) {
	target := types.NodeID{1}
	other := &types.Node{ID: types.NodeID{2}}
	for _, tt := range []struct {
		name  string
		peers map[types.NodeID]*PeerConnection
	}{
		{"no DHT", nil},
		{"nil connection", map[types.NodeID]*PeerConnection{target: nil}},
		{"nil node", map[types.NodeID]*PeerConnection{target: {}}},
		{"wrong identity", map[types.NodeID]*PeerConnection{target: {Node: other}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &Router{peers: tt.peers}
			if conn, err := r.recipient(t.Context(), target); err == nil || conn != nil {
				t.Fatalf("unexpected recipient %v, error %v", conn, err)
			}
		})
	}
}

func TestRouterRecipientHonorsAdmissionAndReusesExactPeer(t *testing.T) {
	target := &types.Node{ID: types.NodeID{1}, Address: "127.0.0.1:9000"}
	other := &types.Node{ID: types.NodeID{2}}
	r := &Router{
		dht:      &DHT{peers: map[types.NodeID]*types.Node{target.ID: target}},
		peers:    map[types.NodeID]*PeerConnection{other.ID: {Node: other, Connected: true}},
		maxPeers: 1,
	}
	if conn, err := r.recipient(t.Context(), target.ID); err == nil || conn != nil {
		t.Fatal("lookup bypassed the full routing table")
	}
	if _, ok := r.peers[target.ID]; ok {
		t.Fatal("rejected recipient was cached")
	}
	r.RemovePeer(other.ID)
	conn, err := r.recipient(t.Context(), target.ID)
	if err != nil || conn == nil || conn.Node.ID != target.ID {
		t.Fatalf("expected exact recipient, got %v, error %v", conn, err)
	}
	r.dht = nil
	if cached, err := r.recipient(t.Context(), target.ID); err != nil || cached != conn {
		t.Fatalf("expected cached connection, got %v, error %v", cached, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.SendMessage(ctx, target.ID, &types.Message{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled send, got %v", err)
	}
}
