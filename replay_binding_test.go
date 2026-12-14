package gosdk

import (
	"slices"
	"strings"
	"testing"

	"github.com/oddin-gg/gosdk/types"
)

// topicMatch is a tiny AMQP topic matcher: '*' is exactly one word, '#' is zero or more.
func topicMatch(pattern, key string) bool {
	return matchWords(strings.Split(pattern, "."), strings.Split(key, "."))
}

func matchWords(p, k []string) bool {
	if len(p) == 0 {
		return len(k) == 0
	}
	switch p[0] {
	case "#":
		for i := 0; i <= len(k); i++ {
			if matchWords(p[1:], k[i:]) {
				return true
			}
		}
		return false
	case "*":
		return len(k) > 0 && matchWords(p[1:], k[1:])
	default:
		return len(k) > 0 && k[0] == p[0] && matchWords(p[1:], k[1:])
	}
}

func matchesAny(bindings []string, key string) bool {
	for _, b := range bindings {
		if topicMatch(b, key) {
			return true
		}
	}
	return false
}

func TestTopicMatchHelper(t *testing.T) {
	cases := []struct {
		p, k string
		want bool
	}{
		{"*.*.*", "a.b.c", true},
		{"*.*.*", "a.b.c.d", false},
		{"a.#", "a", true},
		{"a.#", "a.b.c", true},
		{"#.x", "a.b.x", true},
		{"a.*.#", "a", false},
	}
	for _, c := range cases {
		if got := topicMatch(c.p, c.k); got != c.want {
			t.Errorf("topicMatch(%q,%q)=%v want %v", c.p, c.k, got, c.want)
		}
	}
}

func replayKeys(t *testing.T, c *Client) []string {
	t.Helper()
	keys, err := c.routingKeys(resolveSubscribeConfig(WithReplay()))
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(keys)
	return keys
}

func TestReplayBindings_NoNode(t *testing.T) {
	c := newTestClient(t)
	keys := replayKeys(t, c)
	want := []string{
		"*.*.*.*.*.*.*.#",
		"-.-.-.alive.#",
		"-.-.-.snapshot_complete.-.-.-.-",
	}
	if !slices.Equal(keys, want) {
		t.Fatalf("bindings = %q, want %q", keys, want)
	}
	// eight-segment keys as published: priority.scope.scope.type.sport.event.id.node
	for _, k := range []string{
		"hi.pre.-.odds_change.1.od:match.1234.-",
		"lo.live.-.bet_settlement.2.od:match.99.-",
		"hi.-.live.fixture_change.3.od:match.5.-",
		"lo.-.-.bet_stop.4.od:tournament.7.-",
		"-.-.-.alive.-.-.-.-",
		"-.-.-.snapshot_complete.-.-.-.-",
	} {
		if !matchesAny(keys, k) {
			t.Errorf("no replay binding matches feed key %q (bindings %q)", k, keys)
		}
	}
}

func TestReplayBindings_WithNode(t *testing.T) {
	c := newTestClient(t)
	id := 5
	c.cfg.sdkNodeID = &id
	keys := replayKeys(t, c)
	want := []string{
		"*.*.*.*.*.*.*.-.#",
		"*.*.*.*.*.*.*.5.#",
		"-.-.-.alive.#",
		"-.-.-.snapshot_complete.-.-.-.5",
	}
	if !slices.Equal(keys, want) {
		t.Fatalf("bindings = %q, want %q", keys, want)
	}
	for _, k := range []string{
		"hi.pre.-.odds_change.1.od:match.1234.-",
		"lo.live.-.bet_settlement.2.od:match.99.5",
		"-.-.-.snapshot_complete.-.-.-.5",
		"-.-.-.alive.-.-.-.-",
	} {
		if !matchesAny(keys, k) {
			t.Errorf("no replay binding matches feed key %q (bindings %q)", k, keys)
		}
	}
	if matchesAny(keys, "hi.pre.-.odds_change.1.od:match.1234.6") {
		t.Error("another node's key is bound")
	}
}

// A normal all-messages subscription must keep the same shape as the replay one.
func TestReplayBindings_NormalUnchanged(t *testing.T) {
	c := newTestClient(t)
	keys, err := c.routingKeys(resolveSubscribeConfig(WithMessageInterest(types.AllMessageInterest)))
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(keys)
	if want := replayKeys(t, c); !slices.Equal(keys, want) {
		t.Fatalf("normal bindings = %q, replay bindings = %q", keys, want)
	}
}

// A replay subscription is bound by its own interest, exactly like a live one (as in the
// SDK before 1.0), and the session filters with that same interest: what the binding
// admits, the session does not silently drop.
func TestReplayBindings_OwnInterest(t *testing.T) {
	c := newTestClient(t)
	for _, mi := range []types.MessageInterest{
		types.LiveOnlyMessageInterest,
		types.PrematchOnlyMessageInterest,
		types.HiPriorityOnlyMessageInterest,
		types.LowPriorityOnlyMessageInterest,
	} {
		replayCfg := resolveSubscribeConfig(WithReplay(), WithMessageInterest(mi))
		if replayCfg.messageInterest != mi {
			t.Fatalf("replay interest = %q, want %q (the one the session filters with)", replayCfg.messageInterest, mi)
		}
		got, err := c.routingKeys(replayCfg)
		if err != nil {
			t.Fatal(err)
		}
		want, err := c.routingKeys(resolveSubscribeConfig(WithMessageInterest(mi)))
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("interest %q: replay bindings %q, live bindings %q", mi, got, want)
		}
		if all := replayKeys(t, c); slices.Equal(got, all) {
			t.Fatalf("interest %q: replay bindings are not narrowed (%q)", mi, got)
		}
	}

	// Live-only binds live-scope keys and no prematch-only key, so the session's
	// live-only filter has nothing to drop that the binding let in.
	keys, err := c.routingKeys(resolveSubscribeConfig(WithReplay(), WithMessageInterest(types.LiveOnlyMessageInterest)))
	if err != nil {
		t.Fatal(err)
	}
	if !matchesAny(keys, "hi.-.live.odds_change.1.od:match.1.-") {
		t.Errorf("live-only replay does not bind a live key: %q", keys)
	}
	if matchesAny(keys, "hi.pre.-.odds_change.1.od:match.1.-") {
		t.Errorf("live-only replay binds a prematch-only key the session would drop: %q", keys)
	}

	// Specific events: bound by those events, as for a live subscription.
	ev, err := c.routingKeys(resolveSubscribeConfig(WithReplay(), WithSpecificEvents(types.URN{Prefix: "od", Type: "match", ID: 42})))
	if err != nil {
		t.Fatal(err)
	}
	if !matchesAny(ev, "hi.pre.-.odds_change.1.od:match.42.-") || matchesAny(ev, "hi.pre.-.odds_change.1.od:match.43.-") {
		t.Errorf("specific-events replay bindings wrong: %q", ev)
	}

	// No interest given: every message, as for a live subscription.
	if c := resolveSubscribeConfig(WithReplay()); c.messageInterest != types.AllMessageInterest {
		t.Errorf("default replay interest = %q, want all messages", c.messageInterest)
	}
}
