package recovery

import (
	"reflect"
	"testing"
	"time"
)

// The close handles the deliveries it still holds with the running handler (sampleAtClose): these
// tests keep the two from drifting apart.

// i2/i6: the first delivery after a clamped completion is late and still queued when the close
// comes: the close reads the completion's jump before the take moves the lane, as the running
// handler does, so the point keeps the start the clamped recovery asked from.
func TestSampleAtClose_FirstLateDeliveryAfterAClampedCompletionKeepsTheClampedStart(t *testing.T) {
	for _, alive := range []bool{false, true} {
		f, clamped, l := clampedAfterALoss(t)
		running, _, rl := clampedAfterALoss(t)
		at := f.now().Add(-25 * time.Second)
		taken := f.stamp()
		var sample fact = factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: at, taken: taken}
		if alive {
			sample = factSessionAlive{gen: f.gen(1), session: sid(1), producer: live, generatedAt: at, taken: taken, subscribed: true}
		}
		runningHandles(running, sample)
		f.m.beginClosing()
		f.m.sampleAtClose(sample)
		f.m.quietLanesAtClose()
		f.m.settleAtClose()
		f.m.publishResumePoints()
		expect(t, l.lateSet, true, "the late delivery sets the late start")
		expectTime(t, l.lateFrom, rl.lateFrom, "the start the running machine keeps")
		point, ok := f.out.lastPoint(live)
		expect(t, ok, true, "a point is published")
		if point.After(clamped.after) {
			t.Fatalf("alive %v: point %s is past the clamped request's start %s", alive, fmtTime(point), fmtTime(clamped.after))
		}
	}
}

// i3/i13: a replay delivery (a request id) is the first a lane that missed a full snapshot takes,
// still queued at the close, and the producer's alives go on past the limit: the running handler
// records its take, so the lane is found quiet and owes the zero, as at the close.
func TestSampleAtClose_QueuedReplayDeliveryRecordsTheTakeAndTheQuietLaneOwesTheZero(t *testing.T) {
	f, ln := missedFullQuiet(t)
	if ln.taken {
		t.Fatal("setup: the lane has taken a message already")
	}
	taken := f.stamp()
	f.advance(30 * time.Second)
	f.alive(pre)
	f.alive(live)
	queued := []fact{factProcessed{gen: f.gen(2), session: sid(2), producer: pre, generatedAt: taken.Wall(), taken: taken, requestID: 777}}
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

// runningHandles is the running loop's handling of a delivery: the actor's handle, with the mark
// the actor gives it (markOf, the timestamp capped at the producer's clock).
func runningHandles(f *feed, d fact) {
	switch d := d.(type) {
	case factProcessed:
		f.m.processed(d.session, d.gen, d.producer, d.generatedAt, f.m.markOf(d.producer, d.generatedAt, d.taken), d.taken, d.requestID)
	case factSessionAlive:
		f.m.sessionAlive(d.session, d.gen, d.producer, d.generatedAt, f.m.markOf(d.producer, d.generatedAt, d.taken), d.taken, d.subscribed, d.held)
	}
}

// A delivery stamped ahead of the producer's clock moves the checkpoint no further than the
// clock, in the close as in the running loop, so it never holds a checkpoint ahead of what the
// producer sends, and the net's reset decision reads the same checkpoints.
func TestSampleAtClose_FutureStampedDeliveryMovesTheCheckpointOnlyToTheProducersClock(t *testing.T) {
	setup := func() *feed {
		f := newFeedWith(t, defaultSettings(), 60)
		f.open(1, all)
		f.startFeed()
		f.bothUp(1)
		f.runWithAlives(30 * time.Second)
		return f
	}
	cases := map[string]func(f *feed, at time.Time) fact{
		"live": func(f *feed, at time.Time) fact {
			return factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: at, taken: f.stamp()}
		},
		"subscribed alive": func(f *feed, at time.Time) fact {
			return factSessionAlive{gen: f.gen(1), session: sid(1), producer: live, generatedAt: at, taken: f.stamp(), subscribed: true}
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			run, closing := setup(), setup()
			future := run.now().Add(time.Hour)
			want := run.m.markOf(live, future, run.stamp())
			if !want.Before(future) {
				t.Fatalf("setup: the cap %s is not below the stamp %s", fmtTime(want), fmtTime(future))
			}
			runningHandles(run, build(run, future))
			closing.m.beginClosing()
			closing.m.sampleAtClose(build(closing, future))
			got, ran := laneOf(closing, 1, live).checkpoint, laneOf(run, 1, live).checkpoint
			if !got.Equal(want) || !ran.Equal(want) {
				t.Fatalf("checkpoint: close %s, running %s, want the capped %s", fmtTime(got), fmtTime(ran), fmtTime(want))
			}
			// the net's decision reads the checkpoint: neither side starts or notes a reset
			if run.m.session(sid(1)).pending != nil || closing.m.session(sid(1)).wouldReset {
				t.Fatal("a fresh delivery set a reset going")
			}
		})
	}
}

// A stale sample of one producer and a future-stamped delivery of the other: the net's reset
// decision, with the checkpoints the handlers keep, is the same in the close and the running loop.
func TestSampleAtClose_FutureStampedDeliveryDoesNotVetoTheNetsReset(t *testing.T) {
	setup := func() (*feed, []fact) {
		f := newFeedWith(t, defaultSettings(), 60)
		f.open(1, all)
		f.startFeed()
		f.bothUp(1)
		f.runWithAlives(30 * time.Second)
		f.m.settings.staleLimit = 12 * time.Second
		f.m.settings.staleWindow = time.Second
		stale := func() fact {
			return factProcessed{gen: f.gen(1), session: sid(1), producer: pre, generatedAt: f.now().Add(-15 * time.Second), taken: f.stamp()}
		}
		first := stale()
		f.clock.advance(2 * time.Second)
		second := stale()
		future := factSessionAlive{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now().Add(time.Hour), taken: f.stamp(), subscribed: true}
		f.clock.advance(time.Second)
		return f, []fact{first, second, future, stale(), stale()}
	}
	run, facts := setup()
	for _, d := range facts {
		runningHandles(run, d)
	}
	closing, facts := setup()
	closing.m.beginClosing()
	for _, d := range facts {
		closing.m.sampleAtClose(d)
	}
	ran := run.m.session(sid(1)).pending != nil
	if !ran {
		t.Fatal("setup: the running net did not start a reset")
	}
	would := closing.m.session(sid(1)).wouldReset
	if ran != would {
		t.Fatalf("the running net resets %v, the close notes a reset %v", ran, would)
	}
	for _, p := range []int{pre, live} {
		got, want := laneOf(closing, 1, p).checkpoint, laneOf(run, 1, p).checkpoint
		if !got.Equal(want) {
			t.Fatalf("checkpoint of %d: close %s, running %s", p, fmtTime(got), fmtTime(want))
		}
	}
}

// For each kind of delivery the close handling and the running handling leave the lane in the
// same state.
func TestSampleAtClose_LeavesTheLaneAsTheRunningHandlerDoes(t *testing.T) {
	type laneState struct {
		LastAt                            time.Duration
		Taken, Late, LateSet, Above, Samp bool
		LateFrom                          time.Time
		LateAsked                         any
		Genuine                           bool
		Held                              int
		Jumps                             int
		AboveSince, SampledAt             time.Duration
		HasAge                            bool
		Age                               time.Duration
		Checkpoint                        time.Time
	}
	read := func(l *lane) laneState {
		return laneState{l.lastAt, l.taken, l.late, l.lateSet, l.above, l.sampled, l.lateFrom, l.lateAsked, l.genuine,
			len(l.held), len(l.jumps), l.aboveSince, l.sampledAt, l.hasAge, l.age, l.checkpoint}
	}
	cases := []struct {
		name  string
		build func(f *feed) fact
	}{
		{"live on time", func(f *feed) fact {
			return factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now(), taken: f.stamp()}
		}},
		{"live late", func(f *feed) fact {
			return factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now().Add(-25 * time.Second), taken: f.stamp()}
		}},
		{"live stale", func(f *feed) fact {
			return factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now().Add(-3 * time.Minute), taken: f.stamp()}
		}},
		{"replay on time", func(f *feed) fact {
			return factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now(), taken: f.stamp(), requestID: 777}
		}},
		{"replay late", func(f *feed) fact {
			return factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now().Add(-25 * time.Second), taken: f.stamp(), requestID: 777}
		}},
		{"alive on time", func(f *feed) fact {
			return factSessionAlive{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now(), taken: f.stamp(), subscribed: true}
		}},
		{"alive late", func(f *feed) fact {
			return factSessionAlive{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now().Add(-25 * time.Second), taken: f.stamp(), subscribed: true}
		}},
		{"alive late held", func(f *feed) fact {
			return factSessionAlive{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now().Add(-25 * time.Second), taken: f.stamp(), subscribed: true, held: true}
		}},
		{"alive stale", func(f *feed) fact {
			return factSessionAlive{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now().Add(-3 * time.Minute), taken: f.stamp(), subscribed: true}
		}},
		{"live future-stamped", func(f *feed) fact {
			return factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now().Add(time.Hour), taken: f.stamp()}
		}},
		{"alive future-stamped", func(f *feed) fact {
			return factSessionAlive{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now().Add(time.Hour), taken: f.stamp(), subscribed: true}
		}},
		{"live of an old queue", func(f *feed) fact {
			return factProcessed{gen: f.gen(1) - 1, session: sid(1), producer: live, generatedAt: f.now().Add(-25 * time.Second), taken: f.stamp()}
		}},
		{"live of a newer queue", func(f *feed) fact {
			return factProcessed{gen: f.gen(1) + 1, session: sid(1), producer: live, generatedAt: f.now().Add(-25 * time.Second), taken: f.stamp()}
		}},
	}
	for _, c := range cases {
		for _, afterJump := range []bool{false, true} {
			name := c.name
			if afterJump {
				name += " after a clamped completion"
			}
			t.Run(name, func(t *testing.T) {
				setup := func() *feed {
					if afterJump {
						f, _, _ := clampedAfterALoss(t)
						return f
					}
					f := newFeedWith(t, defaultSettings(), 60)
					f.open(1, all)
					f.startFeed()
					f.bothUp(1)
					f.runWithAlives(30 * time.Second)
					return f
				}
				run, closing := setup(), setup()
				run.m.settings.staleLimit, closing.m.settings.staleLimit = 12*time.Second, 12*time.Second
				runningHandles(run, c.build(run))
				closing.m.beginClosing()
				closing.m.sampleAtClose(c.build(closing))
				got, want := read(laneOf(closing, 1, live)), read(laneOf(run, 1, live))
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("close handling %+v, running handling %+v", got, want)
				}
			})
		}
	}
}

// A delivery whose age a stale offset does not show is late for the close, held alive included
// (the running machine does not know its age either).
func TestSampleAtClose_DeliveryOfAStaleOffsetIsLate(t *testing.T) {
	for _, held := range []bool{false, true} {
		f := newFeedWith(t, defaultSettings(), 60)
		f.open(1, all)
		f.startFeed()
		f.bothUp(1)
		f.clock.advance(time.Hour) // the offset is long stale
		l := laneOf(f, 1, live)
		f.m.beginClosing()
		f.m.sampleAtClose(factSessionAlive{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now(), taken: f.stamp(), subscribed: true, held: held})
		expect(t, l.lateSet, true, "late start of a delivery of unknown age")
	}
}

// The late start of a delivery of unknown age keeps the starts the completion's jump asked from.
func TestSampleAtClose_DeliveryOfAStaleOffsetKeepsTheStartsTheJumpAsked(t *testing.T) {
	f, _, l := clampedAfterALoss(t)
	f.clock.advance(time.Hour) // the offset is long stale
	f.m.beginClosing()
	f.m.sampleAtClose(factProcessed{gen: f.gen(1), session: sid(1), producer: live, generatedAt: f.now(), taken: f.stamp()})
	expect(t, l.lateSet, true, "late start of a delivery of unknown age")
	expect(t, len(l.lateAsked) > 0, true, "the start the jump asked from is kept")
}
