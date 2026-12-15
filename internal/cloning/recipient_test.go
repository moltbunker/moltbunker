package cloning

import (
	"context"
	"errors"
	"testing"

	"github.com/moltbunker/moltbunker/internal/p2p"
	"github.com/moltbunker/moltbunker/pkg/types"
)

func TestDHTNodeSelectorRejectsMissingAndCanceledLookups(t *testing.T) {
	selector := NewDHTNodeSelector(&p2p.DHT{})
	if node, err := selector.GetNodeByID(t.Context(), types.NodeID{1}); node != nil || err == nil {
		t.Fatalf("expected a missing node error, got %v, error %v", node, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	node, err := selector.GetNodeByID(ctx, types.NodeID{1})
	if node != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled lookup, got %v, error %v", node, err)
	}
}
