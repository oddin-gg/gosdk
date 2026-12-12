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
