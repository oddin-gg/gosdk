package gosdk

import (
	"strings"
	"testing"

	"github.com/oddin-gg/gosdk/types"
)

// A system-alive subscription is never awaited by a recovery: it must not be bound to the
// snapshot_complete key, or the completions it took would register settlement waiters that
// nothing ever cancels.
func TestRoutingKeys_ASystemAliveSubscriptionIsNotBoundToSnapshotComplete(t *testing.T) {
	c := &Client{}
	has := func(mi types.MessageInterest) bool {
		keys, err := c.routingKeys(resolveSubscribeConfig(WithMessageInterest(mi)))
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if strings.Contains(k, "snapshot_complete") {
				return true
			}
		}
		return false
	}
	if has(types.SystemAliveOnly) {
		t.Fatal("a system-alive subscription is bound to the snapshot_complete key")
	}
	if !has(types.AllMessageInterest) {
		t.Fatal("a user subscription lost its snapshot_complete binding")
	}
}

// The feed writes the node digits of a routing key only for a positive node id and a dash for
// any other: a subscription of node 0 (or of no node) is bound to the snapshot_complete key
// with the dash, or it never receives the receipt of a recovery it awaits.
func TestRoutingKeys_TheSnapshotCompleteKeyOfANonPositiveNodeEndsWithADash(t *testing.T) {
	snapshotKeys := func(t *testing.T, nodeID *int) []string {
		t.Helper()
		opts := []Option{}
		if nodeID != nil {
			opts = append(opts, WithNodeID(*nodeID))
		}
		c := &Client{cfg: NewConfig("token", types.IntegrationEnvironment, opts...)}
		keys, err := c.routingKeys(resolveSubscribeConfig(WithMessageInterest(types.LowPriorityOnlyMessageInterest)))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, k := range keys {
			if strings.Contains(k, "snapshot_complete") {
				out = append(out, k)
			}
		}
		return out
	}
	const dash = snapshotKeyTemplate + "-"
	zero, neg, seven := 0, -1, 7
	for name, tc := range map[string]struct {
		node *int
		want string
	}{
		"no node id":       {nil, dash},
		"node id 0":        {&zero, dash},
		"negative node id": {&neg, dash},
		"node id 7":        {&seven, snapshotKeyTemplate + "7"},
	} {
		t.Run(name, func(t *testing.T) {
			got := snapshotKeys(t, tc.node)
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("snapshot_complete bindings = %v, want [%s]", got, tc.want)
			}
		})
	}
}
