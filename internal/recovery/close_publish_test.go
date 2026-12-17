package recovery

import (
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

// quietSessionRig is two sessions on three producers, the prematch producer recovered from
// session 2's lost queue with the completion moving the point past what session 1 took, and
// session 1 then silent for longer than the limit with the producers' alives still coming and no
// tick since: the lane is quiet, which only the look the close makes finds. finished is session
// 1's checkpoint when it took its last message.
func quietSessionRig(t *testing.T) (r *actorRig, finished time.Time) {
	t.Helper()
	r = newActorRig(t)
	blockRecoveryPosts(r)
	r.startWith(types.AllMessageInterest, 1, 2)
	m := r.a.machine
	producers := []int{liveID, preID, 3}
	second := func(sessions ...int) {
		r.clock.advance(time.Second)
		now := r.stamp()
		for _, p := range producers {
			r.postAlive(p, true)
			for _, n := range sessions {
				r.a.postSample(factSessionAlive{gen: m.session(sid(n)).gen, session: sid(n), producer: p, generatedAt: now.Wall(), taken: now, subscribed: true})
			}
		}
		r.drainAll()
		r.a.tickTurn()
	}
	complete := func(tr *track, sessions ...int) {
		a := tr.active
		r.a.postAnswer(a.requestID, nil)
		for _, n := range sessions {
			r.a.postEssential(factSnapshotComplete{session: sid(n), producer: tr.id, requestID: a.requestID, taken: r.stamp()})
			r.a.postEssential(factMarkerSettled{session: sid(n), producer: tr.id, requestID: a.requestID})
		}
	}
	for _, p := range producers {
		r.postAlive(p, true)
	}
	r.drainAll()
	for _, tr := range m.tracks {
		if tr.active != nil {
			complete(tr, 1, 2)
		}
	}
	r.drainAll()
	for range 30 {
		second(1, 2)
	}
	finished = m.session(sid(1)).lane(preID).checkpoint
	for range 15 {
		second(2)
	}
	r.a.postEssential(factChannelLost{session: sid(2), gen: 1})
	r.a.postEssential(factChannelReopened{session: sid(2), gen: 2})
	r.drainAll()
	second(2)
	tr := m.byID[preID]
	if tr.active == nil || !tr.active.after.After(finished) {
		t.Fatal("setup: no recovery of the prematch producer from after session 1's checkpoint")
	}
	complete(tr, 1, 2)
	r.a.drainEssential()
	if tr.active != nil || !r.timestampForRecovery(preID).After(finished) {
		t.Fatal("setup: the completion did not move the resume point past session 1's checkpoint")
	}
	// session 1 has taken nothing for longer than the limit, the alives go on, no tick came
	r.clock.advance(10 * time.Second)
	for _, p := range producers {
		r.postAlive(p, true)
	}
	r.drainAll()
	if l := m.session(sid(1)).lane(preID); l.late || l.lateSet {
		t.Fatalf("setup: the lane is late before the close looks: %+v", l)
	}
	return r, finished
}

// A lane that is quiet as the close begins keeps where it was late from (beginClosing), and that
// point is published before the first queued fact: the first queued fact is the closure of its
// session, which takes the lane and the start with it.
func TestActorClose_QuietLanePointIsPublishedBeforeTheFirstQueuedClosure(t *testing.T) {
	r, finished := quietSessionRig(t)
	r.a.postEssential(factClosed{session: sid(1)})
	r.closeBeforeRunning()
	if got := r.timestampForRecovery(preID); got.After(finished) {
		t.Fatalf("resume point %s, past session 1's checkpoint %s before its last take", fmtTime(got), fmtTime(finished))
	}
}

// A first live delivery of a lane that missed a full snapshot, taken on time and still reported by
// the session when the close comes (a sample), with the producer's alives going on for longer
// than the limit since the take: the running handler records the take and the next look finds the
// lane quiet, which keeps a late start, and a lane that missed a full snapshot and is late owes
// the zero. The close records the take as the handler does and looks again after the samples.
func TestSampleAtClose_RecordsTheTakeSoTheLaneIsQuietAfterTheSamples(t *testing.T) {
	f, ln := missedFullQuiet(t)
	if ln.taken {
		t.Fatal("setup: the lane has taken a message already")
	}
	taken := f.stamp()
	f.advance(30 * time.Second)
	f.alive(pre)
	f.alive(live)
	queued := []fact{factProcessed{gen: f.gen(2), session: sid(2), producer: pre, generatedAt: taken.Wall(), taken: taken}}
	closeWithSamplesQueued(f.m, queued, nil)
	if !ln.taken || ln.lastAt != taken.mono {
		t.Fatalf("the take is not recorded: taken %v at %v, want %v", ln.taken, ln.lastAt, taken.mono)
	}
	if !ln.lateSet {
		t.Fatalf("the lane is not late after the samples: %+v", ln)
	}
	point, ok := f.out.lastPoint(pre)
	if !ok {
		t.Fatal("no point published")
	}
	wantZeroAndFullRestart(t, point)
}

// The same through the actor: the sample's report is queued when the close comes.
func TestActorClose_QueuedFirstDeliveryOfAMissedFullLaneThatWentQuietKeepsTheZero(t *testing.T) {
	r := missedFullActor(t)
	m := r.a.machine
	// session 2's lane forgets its takes: as a lane whose first delivery is still queued
	two := m.session(sid(2)).lane(liveID)
	two.taken = false
	taken := r.stamp()
	r.clock.advance(30 * time.Second)
	r.postAlive(liveID, true)
	r.a.drainEssential()
	r.a.postSample(factProcessed{gen: 1, session: sid(2), producer: liveID, generatedAt: taken.Wall(), taken: taken})
	point, unhandled := closeWith(r, 2*time.Second)
	if unhandled != 0 || !point.IsZero() {
		t.Fatalf("unhandled %d point %v, want none unhandled and the zero time", unhandled, point)
	}
}
