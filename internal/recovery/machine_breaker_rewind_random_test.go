package recovery

import (
	"flag"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

var brkClampedSeeds = flag.Int("brk.seeds", 450, "randomized runs of the facts after a clamped recovery")

// brkClampedShortTimeout is whether the run of the seed has a snapshot_complete deadline of
// twenty seconds, under the edge margin: the first start is then still inside the window when
// the deadline fires, so the timeout rows of the event table are judged. The others keep the
// default deadline of five minutes, with which the first start has left the window by then.
func brkClampedShortTimeout(seed int64) bool { return (seed/3)%2 == 0 }

// brkClampedOwed is a clamped recovery that ended without completing: while one of the gaps it
// covered is still open and its start is inside the window, the next request asks from no
// later than it did.
type brkClampedOwed struct {
	after   time.Time
	id      int
	gaps    []*gap
	refused bool
}

func brkClampedCurrent(t *track, m *machine, g *gap) bool {
	if t.gap == g || t.rewind == g {
		return true
	}
	for _, s := range m.sessions {
		if l := s.lane(t.id); l != nil && l.gap == g {
			return true
		}
	}
	return false
}

// brkClampedRun drives a clamped recovery of the live producer through random facts and checks after each
// step: the request that follows an ended one asks no later than it did.
type brkClampedOp struct{ k, a, b int }

func brkClampedGen(seed int64, steps int) []brkClampedOp {
	r := rand.New(rand.NewSource(seed))
	ops := make([]brkClampedOp, steps)
	for i := range ops {
		ops[i] = brkClampedOp{r.Intn(26), r.Intn(1 << 20), r.Intn(1 << 20)}
	}
	return ops
}

func brkClampedRun(t *testing.T, seed int64, steps int) string {
	ops := brkClampedGen(seed, steps)
	bad := brkClampedExec(t, seed, ops)
	if bad == "" {
		return ""
	}
	for changed := true; changed; {
		changed = false
		for i := 0; i < len(ops); i++ {
			try := append(append([]brkClampedOp{}, ops[:i]...), ops[i+1:]...)
			if brkClampedExec(t, seed, try) != "" {
				ops, changed = try, true
				i--
			}
		}
	}
	return brkClampedExec(t, seed, ops)
}

func brkClampedExec(t *testing.T, seed int64, ops []brkClampedOp) (bad string) {
	var (
		f     *feed
		first snapshotRequest
	)
	settings := defaultSettings()
	if brkClampedShortTimeout(seed) {
		settings.snapshotCompleteTimeout = 20 * time.Second
	}
	switch seed % 3 {
	case 0:
		f, first = clampedFeedWith(t, settings, 1, 2)
	case 1:
		f, first = clampedFeedWith(t, settings, 1)
	default:
		f, first = laneGapClampedWith(t, settings, 1, 2)
	}
	tr := f.m.byID[live]
	var (
		log      []string
		owed     []*brkClampedOwed
		curID    = first.requestID
		cur      *brkClampedOwed
		complete = f.m.counters.completed
		known    = map[int]bool{}
	)
	_ = known
	capture := func(a *active) *brkClampedOwed {
		o := &brkClampedOwed{after: a.after, id: a.requestID}
		if tr.gap != nil && tr.gap.seq <= a.covers && tr.gap.from.Before(a.after) {
			o.gaps = append(o.gaps, tr.gap)
		}
		if tr.rewind != nil && tr.rewind.seq <= a.covers && tr.rewind.from.Before(a.after) {
			o.gaps = append(o.gaps, tr.rewind)
		}
		for _, s := range f.m.sessions {
			if l := s.lane(live); l != nil && l.gap != nil && l.gap.seq <= a.covers && l.gap.from.Before(a.after) {
				o.gaps = append(o.gaps, l.gap)
			}
		}
		return o
	}
	cur = capture(tr.active)
	observe := func(what string) {
		a := tr.active
		done := f.m.counters.completed != complete
		complete = f.m.counters.completed
		if a != nil && a.requestID == curID {
			return
		}
		// the one tracked ended
		if cur != nil && !done && !cur.refused {
			// clamped ones only
			owed = append(owed, cur)
		}
		cur = nil
		if a == nil {
			curID = 0
			return
		}
		curID = a.requestID
		// a new request: judge it
		low := tr.earliestNow(f.stamp()).Add(-time.Hour)
		kept := owed[:0]
		for _, o := range owed {
			open := false
			for _, g := range o.gaps {
				if brkClampedCurrent(tr, f.m, g) && g.from.Before(o.after) {
					open = true
				}
			}
			if !open {
				continue
			}
			kept = append(kept, o)
			if !tr.refused && !o.after.Before(low) && a.after.After(o.after) && !a.after.IsZero() {
				bad = fmt.Sprintf("seed %d after %q: request %d asks from %s, later than the ended request %d which asked from %s (window start %s)",
					seed, what, a.requestID, a.after.Sub(f.start), o.id, o.after.Sub(f.start), low.Sub(f.start))
			}
		}
		owed = kept
		if a.after.After(a.netAfter) {
			cur = capture(a)
		}
	}
	disabled := false
	for _, op := range ops {
		if bad != "" {
			break
		}
		var what string
		ri := func(n int) int { return op.a % n }
		rj := func(n int) int { return op.b % n }
		switch op.k {
		case 0, 1:
			d := time.Duration(1+ri(8)) * time.Second
			what = fmt.Sprintf("runWithAlives %s", d)
			f.runWithAlives(d)
		case 2:
			d := time.Duration(15+ri(30)) * time.Second
			what = fmt.Sprintf("silence %s", d)
			f.advance(d)
		case 3:
			what = "unsubscribed alive"
			f.unsubscribed(live)
		case 4:
			what = "accept"
			if a := tr.active; a != nil {
				f.m.answered(a.requestID, nil)
			}
		case 5:
			what = "refuse"
			if a := tr.active; a != nil {
				f.m.answered(a.requestID, fmt.Errorf("503"))
				if cur != nil && cur.id == a.requestID {
					cur.refused = true
				}
			}
		case 6:
			n := 1 + ri(2)
			what = fmt.Sprintf("lost %d", n)
			f.lost(n)
			f.advance(time.Second)
			f.reopened(n)
		case 7:
			what = "connection down/up"
			f.connectionDown()
			f.advance(time.Second)
			f.m.connectionUp()
			for _, n := range f.opened {
				f.m.channelReopened(sid(n), f.gen(n))
			}
		case 8:
			what = "disable"
			f.cat.setDisabled(live, true)
			disabled = true
			f.advance(time.Second)
		case 9:
			what = "enable"
			f.cat.setDisabled(live, false)
			disabled = false
			f.advance(time.Second)
		case 10:
			off := time.Duration(ri(120)-60) * time.Second
			what = fmt.Sprintf("alive off by %s", off)
			f.aliveOffBy(live, off, true)
		case 11:
			n := 1 + ri(2)
			age := time.Duration(ri(60)) * time.Second
			what = fmt.Sprintf("live %d aged %s", n, age)
			f.live(n, live, age)
		case 12:
			what = "discard"
			ids := f.snapshots(live)
			if len(ids) > 0 {
				c := ids[ri(len(ids))]
				f.m.recoveryDiscarded(sid(1+rj(2)), live, c.requestID)
			}
		case 13:
			what = "rewind"
			f.m.rewind(live, f.now().Add(-time.Duration(1+ri(300))*time.Minute), f.stamp())
		case 14:
			what = "snapshot_complete of a session"
			if a := tr.active; a != nil && rj(3) == 0 {
				f.snapshotComplete(1+ri(2), live, a.requestID)
			}
		case 15:
			d := time.Duration(1+ri(10)) * time.Minute
			what = fmt.Sprintf("long wait %s with alives", d)
			f.runWithAlives(d)
		case 16:
			what = "aliveChannelOnly"
			aliveChannelOnly(f, time.Duration(10+ri(60))*time.Second, 1, 2)
		case 17:
			what = "processed"
			if a := tr.active; a != nil {
				f.processed(1+ri(2), live, a.after, a.requestID)
			}
		case 18:
			what = "pre alive"
			f.alive(pre)
		case 19:
			what = "session alive"
			f.sessionAlive(1+ri(2), live)
		case 20:
			what = "silence short"
			f.advance(time.Duration(1+ri(10)) * time.Second)
		case 21:
			what = "alive"
			f.alive(live)
		case 22:
			what = "close session 2"
			if f.m.session(sid(2)) != nil {
				f.close(2)
			}
		case 23:
			what = "open session 2"
			if f.m.session(sid(2)) == nil {
				f.open(2, all)
			}
		case 25:
			what = "very long wait"
			if rj(6) == 0 {
				d := time.Duration(30+ri(340)) * time.Minute
				what = fmt.Sprintf("very long wait %s", d)
				f.runWithAlives(d)
			}
		case 24:
			what = "close and reopen session 1"
			f.close(1)
			f.advance(time.Second)
			f.open(1, all)
		}
		_ = disabled
		observe(what)
		log = append(log, what+" => "+brkClampedState(f, tr))
	}
	if bad != "" {
		return bad + "\n  " + strings.Join(log, "\n  ")
	}
	return ""
}

// The clamped random test with the client rewind among the gaps it tracks. Random facts after a clamped recovery of the live producer: 300 seeds by default, about a
// second; -clamped.seeds=N runs more (the longer runs of TestInvariant_RandomRuns have their
// flag too). Half of the seeds have a snapshot_complete deadline under the edge margin.
func TestBreaker_RandomFactsAfterAClampedRecovery(t *testing.T) {
	if *brkClampedSeeds <= 0 {
		t.Skip("-clamped.seeds=0")
	}
	seeds, steps := int64(*brkClampedSeeds), 80
	failed := 0
	for seed := int64(1); seed <= seeds && failed < 3; seed++ {
		if bad := brkClampedRun(t, seed, steps); bad != "" {
			failed++
			t.Errorf("%s", bad)
		}
	}
}

func brkClampedState(f *feed, tr *track) string {
	rel := func(at time.Time) string { return at.Sub(f.start).Round(time.Second).String() }
	var b strings.Builder
	if a := tr.active; a != nil {
		fmt.Fprintf(&b, "R%d after=%s covers=%d acc=%v; ", a.requestID, rel(a.after), a.covers, a.accepted)
	} else {
		b.WriteString("noR; ")
	}
	if g := tr.gap; g != nil {
		fmt.Fprintf(&b, "tgap(%s,#%d,asked%v) ", rel(g.from), g.seq, brkRelAll(f, g.asked))
	}
	if g := tr.rewind; g != nil {
		fmt.Fprintf(&b, "rewind(%s,#%d) ", rel(g.from), g.seq)
	}
	for _, s := range f.m.sessions {
		if l := s.lane(live); l != nil && l.gap != nil {
			fmt.Fprintf(&b, "lane%d(%s,#%d,asked%v) ", s.id[15], rel(l.gap.from), l.gap.seq, brkRelAll(f, l.gap.asked))
		}
	}
	return b.String()
}

func brkRelAll(f *feed, s starts) []string {
	out := make([]string, 0, len(s))
	for _, at := range s {
		out = append(out, at.Sub(f.start).Round(time.Second).String())
	}
	return out
}
