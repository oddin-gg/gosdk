package recovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/types"
)

// The machine's tests run it on a clock the test moves, with the producers of
// a small catalog and everything it does captured: what it asks of the REST
// workers, what it publishes and what it tells of the producers' status.

const (
	preProducer  = 1 // prematch
	liveProducer = 2 // live
	testNodeID   = 7
	// statefulWindow is the stateful recovery window of the test producers.
	statefulWindow = 3 * 24 * 60
)

// sid is the id of the test session n.
func sid(n int) uuid.UUID { return uuid.UUID{15: byte(n)} }

// fakeProducer is a catalog producer with the few fields the machine reads.
type fakeProducer struct {
	types.Producer
	id     int
	name   string
	scopes []types.ProducerScope
	window int
}

func (p fakeProducer) ID() int                               { return p.id }
func (p fakeProducer) Name() string                          { return p.name }
func (p fakeProducer) ProducerScopes() []types.ProducerScope { return p.scopes }
func (p fakeProducer) StatefulRecoveryWindowInMinutes() int  { return p.window }

type fakeCatalog struct {
	list     []types.Producer
	disabled map[int]bool
	from     map[int]time.Time
	// hidden producers are known by id but not listed: ones the catalog had not
	// activated when the machine was made.
	hidden map[int]bool
	// epochs are the producers' enable epochs; seen is the state each was last read
	// in. A change made with setDisabled counts at once; one written to disabled counts
	// when a read finds it, as a test that writes the map has the machine read it.
	epochs map[int]uint64
	seen   map[int]bool
	// unreadable are the producers whose state and epoch cannot be read in one reading.
	unreadable map[int]bool
	// flipAfterStateRead toggles a producer after the next reading of its state and epoch,
	// which still gets the old answer: armed by flipAfterNextStateRead.
	flipAfterStateRead map[int]bool
	// afterStateRead runs once after the next reading of a producer's state and epoch, which
	// still gets the answer from before it: armed by afterNextStateRead.
	afterStateRead map[int]func()
}

// observe counts a change of the producer's state that a read finds.
func (c *fakeCatalog) observe(id int) {
	now := !c.disabled[id]
	if was, ok := c.seen[id]; ok && was != now {
		c.epochs[id]++
	}
	c.seen[id] = now
}

func (c *fakeCatalog) enableEpoch(id int) uint64 {
	c.observe(id)
	return c.epochs[id]
}

// enableState reads the state and the epoch at once.
func (c *fakeCatalog) enableState(id int) (bool, uint64) {
	c.observe(id)
	if c.unreadable[id] {
		return false, unknownEpoch
	}
	enabled, epoch := !c.disabled[id], c.epochs[id]
	if c.flipAfterStateRead[id] {
		// a client toggles the producer right after the machine's reading of it
		delete(c.flipAfterStateRead, id)
		c.flip(id)
	}
	if run := c.afterStateRead[id]; run != nil {
		delete(c.afterStateRead, id)
		run()
	}
	return enabled, epoch
}

// afterNextStateRead runs then once right after the next reading of the producer's state and
// epoch, before the machine acts on that reading: what the client and the clock do meanwhile.
func (c *fakeCatalog) afterNextStateRead(id int, then func()) {
	if c.afterStateRead == nil {
		c.afterStateRead = map[int]func(){}
	}
	c.afterStateRead[id] = then
}

// flipAfterNextStateRead arms the toggle of the producer's enabled state after the next
// reading of its state and epoch: that reading gets the old answer, every later one the new.
func (c *fakeCatalog) flipAfterNextStateRead(id int) {
	if c.flipAfterStateRead == nil {
		c.flipAfterStateRead = map[int]bool{}
	}
	c.flipAfterStateRead[id] = true
}

// flip toggles the producer's enabled state; the change counts in its epoch when a read finds it.
func (c *fakeCatalog) flip(id int) {
	if c.disabled[id] {
		delete(c.disabled, id)
	} else {
		c.disabled[id] = true
	}
}

// registration reads every producer's enabled state as a session registers, as the actor's
// catalog does (enableReadings), with no toggle armed for the machine's readings set off.
func (c *fakeCatalog) registration() map[int]enableReading {
	readings := map[int]enableReading{}
	for _, p := range c.list {
		id := p.ID()
		c.observe(id)
		if c.unreadable[id] {
			readings[id] = enableReading{epoch: unknownEpoch}
			continue
		}
		readings[id] = enableReading{enabled: !c.disabled[id], epoch: c.epochs[id]}
	}
	return readings
}

func newFakeCatalog(window int) *fakeCatalog {
	return &fakeCatalog{
		list: []types.Producer{
			fakeProducer{id: preProducer, name: "pre", scopes: []types.ProducerScope{types.PrematchProducerScope}, window: window},
			fakeProducer{id: liveProducer, name: "live", scopes: []types.ProducerScope{types.LiveProducerScope}, window: window},
		},
		disabled: map[int]bool{},
		from:     map[int]time.Time{},
		epochs:   map[int]uint64{},
		seen:     map[int]bool{},
	}
}

func (c *fakeCatalog) producers() []types.Producer {
	return slices.DeleteFunc(slices.Clone(c.list), func(p types.Producer) bool { return c.hidden[p.ID()] })
}
func (c *fakeCatalog) producer(id int) (types.Producer, bool) {
	for _, p := range c.list {
		if p.ID() == id {
			return p, true
		}
	}
	return nil, false
}
func (c *fakeCatalog) enabled(id int) bool {
	c.observe(id)
	return !c.disabled[id]
}
func (c *fakeCatalog) recoveryFrom(id int) time.Time { return c.from[id] }

// setDisabled is the client disabling or enabling the producer: a change counts in its
// enable epoch at once, whether or not the machine reads the producer before the next one.
func (c *fakeCatalog) setDisabled(id int, disabled bool) {
	c.observe(id)
	if disabled == c.disabled[id] {
		return
	}
	if disabled {
		c.disabled[id] = true
	} else {
		delete(c.disabled, id)
	}
	c.epochs[id]++
	c.seen[id] = !disabled
}

// fakeOutbox captures what the machine does.
type fakeOutbox struct {
	calls []snapshotRequest
	// statuses is every status change, public or not.
	statuses []statusChange
	// infos and points are every recovery info and resume point published, in order.
	infos  []publishedInfo
	points []publishedPoint
	down   map[int]bool
	// events are the event recovery requests, and outcomes how each ended, in order.
	events []eventRequest
	// ended is the id of every snapshot request that left flight, in order.
	ended    []int
	finishes []RequestEnd
	// order is every end of a request as the machine reported it ("ended:<id>" the request
	// leaving flight, "finished:<id>" the end told to the sessions, "event:<id>" the
	// outcome), in order.
	order    []string
	outcomes []eventOutcome
	// resets are the sessions the machine asked to reset, with the numbers of
	// the resets, in order.
	resets       []uuid.UUID
	resetNumbers []uint64
	// onRequest, when set, is called for every snapshot request as it is sent.
	onRequest func(snapshotRequest)
	// onReset, when set, is called for every reset as it is asked of the transport.
	onReset func(uuid.UUID, uint64)
}

func newFakeOutbox() *fakeOutbox {
	return &fakeOutbox{down: map[int]bool{}}
}

func (o *fakeOutbox) request(call snapshotRequest) {
	o.calls = append(o.calls, call)
	if o.onRequest != nil {
		o.onRequest(call)
	}
}
func (o *fakeOutbox) requestEnded(id int) {
	o.ended = append(o.ended, id)
	o.order = append(o.order, "ended:"+strconv.Itoa(id))
}
func (o *fakeOutbox) finished(e RequestEnd) {
	o.finishes = append(o.finishes, e)
	o.order = append(o.order, "finished:"+strconv.Itoa(e.RequestID))
}
func (o *fakeOutbox) recoveryInfo(id int, info types.RecoveryInfo) {
	o.infos = append(o.infos, publishedInfo{producerID: id, info: info})
}
func (o *fakeOutbox) resumePoint(id int, point time.Time) {
	o.points = append(o.points, publishedPoint{producerID: id, point: point})
}
func (o *fakeOutbox) eventRequest(call eventRequest) { o.events = append(o.events, call) }
func (o *fakeOutbox) eventEnded(outcome eventOutcome) {
	o.outcomes = append(o.outcomes, outcome)
	o.order = append(o.order, "event:"+strconv.Itoa(outcome.requestID))
}
func (o *fakeOutbox) reset(session uuid.UUID, number uint64) {
	o.resets = append(o.resets, session)
	o.resetNumbers = append(o.resetNumbers, number)
	if o.onReset != nil {
		o.onReset(session, number)
	}
}
func (o *fakeOutbox) status(change statusChange) {
	o.statuses = append(o.statuses, change)
	o.down[change.producerID] = change.down
}

type publishedInfo struct {
	producerID int
	info       types.RecoveryInfo
}

type publishedPoint struct {
	producerID int
	point      time.Time
}

// lastInfo is the last recovery info published for the producer.
func (o *fakeOutbox) lastInfo(p int) (types.RecoveryInfo, bool) {
	for i := len(o.infos) - 1; i >= 0; i-- {
		if o.infos[i].producerID == p {
			return o.infos[i].info, true
		}
	}
	return nil, false
}

// lastPoint is the last resume point published for the producer.
func (o *fakeOutbox) lastPoint(p int) (time.Time, bool) {
	for i := len(o.points) - 1; i >= 0; i-- {
		if o.points[i].producerID == p {
			return o.points[i].point, true
		}
	}
	return time.Time{}, false
}

// pointsOf are the resume points published for the producer, in order.
func (o *fakeOutbox) pointsOf(p int) []time.Time {
	var out []time.Time
	for _, pp := range o.points {
		if pp.producerID == p {
			out = append(out, pp.point)
		}
	}
	return out
}

// logSink keeps the machine's log lines as "LEVEL message".
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *logSink) Enabled(context.Context, slog.Level) bool { return true }
func (s *logSink) Handle(_ context.Context, r slog.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, r.Level.String()+" "+r.Message)
	return nil
}
func (s *logSink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *logSink) WithGroup(string) slog.Handler      { return s }

func (s *logSink) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.lines)
	s.lines = nil
	return out
}

// feed is the machine with its clock, catalog and captured outputs.
type feed struct {
	t     *testing.T
	clock *fakeClock
	cat   *fakeCatalog
	out   *fakeOutbox
	logs  *logSink
	// start is the wall clock when the feed was made.
	start time.Time
	// monoCount is how many seconds monoSeconds has moved.
	monoCount int
	m         *machine
	// opened are the sessions open, for the alives in their queues.
	opened []int
	ids    int
	// seenLogs are the log lines taken so far by logCount.
	seenLogs []string
	// gens is the generation of the queue each session's deliveries are taken from, by
	// the session's number; a session with none is on the first. The helpers pass it, and
	// the ones that lose or replace a queue move it, as the transport does. A test that
	// means a delivery of a queue that is gone passes the old one by hand.
	gens map[int]uint64
}

// gen is the generation of the queue session n takes from.
func (f *feed) gen(n int) uint64 {
	if g := f.gens[n]; g != 0 {
		return g
	}
	return 1
}

// genOf is gen for a session's id.
func (f *feed) genOf(id uuid.UUID) uint64 { return f.gen(int(id[15])) }

// bind moves session n to the next queue, as a channel installed in place of the old one.
func (f *feed) bind(n int) uint64 {
	if f.gens == nil {
		f.gens = map[int]uint64{}
	}
	f.gens[n] = f.gen(n) + 1
	return f.gens[n]
}

// lost says session n's channel, the generation it takes from, was lost.
func (f *feed) lost(n int) { f.m.channelLost(sid(n), f.gen(n)) }

// reopened says the replacement of session n's lost channel is bound: the next generation.
func (f *feed) reopened(n int) { f.m.channelReopened(sid(n), f.bind(n)) }

// connectionDown says the connection is gone: every session's queue with it, and the
// channels the transport binds in their place are of the next generations.
func (f *feed) connectionDown() {
	f.m.connectionDown()
	for _, n := range f.opened {
		f.bind(n)
	}
}

// resetDoneOf says session n's reset numbered number ended: replaced, the channel of the
// next generation is bound in place of the one closed; not, the queue is the same.
func (f *feed) resetDoneOf(id uuid.UUID, number uint64, replaced bool) {
	ended := f.genOf(id)
	gen := ended
	if replaced {
		gen = f.bind(int(id[15]))
	}
	f.m.resetDone(id, number, replaced, ended, gen)
}

func defaultSettings() recoverySettings {
	node := testNodeID
	return recoverySettings{
		maxInactivity:           20 * time.Second,
		maxRecoveryTime:         360 * time.Minute,
		snapshotCompleteTimeout: 5 * time.Minute,
		staleLimit:              2 * time.Minute,
		staleWindow:             time.Minute,
		nodeID:                  &node,
	}
}

func newFeed(t *testing.T) *feed {
	t.Helper()
	return newFeedWith(t, defaultSettings(), statefulWindow)
}

func newFeedWith(t *testing.T, settings recoverySettings, window int) *feed {
	t.Helper()
	f := &feed{t: t, clock: newFakeClock(), cat: newFakeCatalog(window), out: newFakeOutbox(), logs: &logSink{}}
	f.start = f.clock.Now().wall
	f.m = newMachine(f.cat, settings, f.out, f.clock, log.New(slog.New(f.logs)), func() int {
		f.ids++
		return f.ids
	})
	return f
}

func (f *feed) now() time.Time { return f.clock.Now().wall }
func (f *feed) stamp() Stamp   { return f.clock.Now() }

// startFeed opens the feed and has the transport report its connection up.
func (f *feed) startFeed() {
	f.m.start()
	f.m.connectionUp()
}

// open opens session n, its reading of the clock taken now.
func (f *feed) open(n int, interest types.MessageInterest) {
	f.openAt(n, interest, f.stamp())
}

// openAt opens session n with the reading of the clock the caller took before
// binding the session's queue, and the producers' enabled states read now.
func (f *feed) openAt(n int, interest types.MessageInterest, at Stamp) {
	f.openRegistered(n, interest, at, f.cat.registration())
}

// openRegistered opens session n with the readings of the clock and of the producers' enabled
// states the caller took as the session registered, before it could take anything.
func (f *feed) openRegistered(n int, interest types.MessageInterest, at Stamp, registered map[int]enableReading) {
	f.opened = append(f.opened, n)
	f.m.sessionOpened(sid(n), interest, at, registered)
	// the first queue is bound, which the transport reports as it does a replacement
	f.m.channelReopened(sid(n), f.gen(n))
}

func (f *feed) close(n int) {
	f.opened = slices.DeleteFunc(f.opened, func(o int) bool { return o == n })
	f.m.sessionClosed(sid(n))
}

// alive is a subscribed alive generated now, as the alive channel sees it.
func (f *feed) alive(p int) { f.m.alive(p, f.now(), f.now(), f.stamp(), true) }

func (f *feed) unsubscribed(p int) { f.m.alive(p, f.now(), f.now(), f.stamp(), false) }

// live is a live message generated agedBy ago that session n took now.
func (f *feed) live(n, p int, agedBy time.Duration) {
	at := f.now().Add(-agedBy)
	f.m.processed(sid(n), f.gen(n), p, at, at, f.stamp(), 0)
}

// processed is a message generated at at, not stamped ahead of its producer, of
// the recovery requestID (0 for a live message).
func (f *feed) processed(n, p int, at time.Time, requestID int) {
	f.m.processed(sid(n), f.gen(n), p, at, at, f.stamp(), requestID)
}

func (f *feed) sessionAlive(n, p int) {
	f.m.sessionAlive(sid(n), f.gen(n), p, f.now(), f.now(), f.stamp(), true, false)
}

// snapshotComplete is a session taking the marker and, at once, settling through it (nothing
// of its own was waiting in its subscription's hand-over).
func (f *feed) snapshotComplete(n, p, requestID int) {
	f.snapshotCompleteReceived(n, p, requestID)
	f.markerSettled(n, p, requestID)
}

// snapshotCompleteReceived is only the receipt of the marker.
func (f *feed) snapshotCompleteReceived(n, p, requestID int) {
	f.m.snapshotComplete(sid(n), p, requestID, f.stamp())
}

// markerSettled is a session having settled through the marker of the request.
func (f *feed) markerSettled(n, p, requestID int) {
	f.m.markerSettled(sid(n), p, requestID)
}

func (f *feed) resume(p int) (time.Time, bool) {
	f.m.publishResumePoints()
	return f.out.lastPoint(p)
}

// snapshots are the producer's snapshot requests so far.
func (f *feed) snapshots(p int) []snapshotRequest {
	return slices.DeleteFunc(slices.Clone(f.out.calls), func(c snapshotRequest) bool { return c.producerID != p })
}

func (f *feed) lastSnapshot(p int) snapshotRequest {
	f.t.Helper()
	s := f.snapshots(p)
	if len(s) == 0 {
		f.t.Fatalf("no recovery of producer %d was asked for", p)
	}
	return s[len(s)-1]
}

func (f *feed) accept(c snapshotRequest) { f.m.answered(c.requestID, nil) }

func (f *feed) refuse(c snapshotRequest) { f.m.answered(c.requestID, errors.New("503")) }

// complete accepts the recovery and has these sessions see its snapshot_complete.
func (f *feed) complete(c snapshotRequest, sessions ...int) {
	f.accept(c)
	for _, n := range sessions {
		f.snapshotComplete(n, c.producerID, c.requestID)
	}
}

// bothUp brings both producers up by their first recovery, seen by these sessions.
func (f *feed) bothUp(sessions ...int) {
	f.alive(preProducer)
	f.alive(liveProducer)
	f.complete(f.lastSnapshot(preProducer), sessions...)
	f.complete(f.lastSnapshot(liveProducer), sessions...)
}

// upWith is one session of interest, started, with the producers' first
// recoveries complete.
func upWith(t *testing.T, interest types.MessageInterest) *feed {
	t.Helper()
	f := newFeed(t)
	f.open(1, interest)
	f.startFeed()
	f.bothUp(1)
	return f
}

// isDown reports whether the producer is down as the machine last told it:
// every producer starts down.
func (f *feed) isDown(p int) bool {
	down, told := f.out.down[p]
	return !told || down
}

func (f *feed) statusesOf(p int) []statusChange {
	return slices.DeleteFunc(slices.Clone(f.out.statuses), func(c statusChange) bool { return c.producerID != p })
}

// lastStatus is the producer's last status change; it fails the test when there is none.
func (f *feed) lastStatus(p int) statusChange {
	f.t.Helper()
	s := f.statusesOf(p)
	if len(s) == 0 {
		f.t.Fatalf("no status change of producer %d", p)
	}
	return s[len(s)-1]
}

func (f *feed) publicStatuses() []statusChange {
	return slices.DeleteFunc(slices.Clone(f.out.statuses), func(c statusChange) bool { return !c.public })
}

// causes are the causes of a producer's status changes, in order.
func causes(changes []statusChange) []statusCause {
	out := make([]statusCause, len(changes))
	for i, c := range changes {
		out[i] = c.cause
	}
	return out
}

// checkpoint is the session's checkpoint for the producer; not ok when it does
// not receive it.
func (f *feed) checkpoint(n, p int) (time.Time, bool) {
	s := f.m.session(sid(n))
	if s == nil {
		return time.Time{}, false
	}
	l := s.lane(p)
	if l == nil {
		return time.Time{}, false
	}
	return l.checkpoint, true
}

// inFlight is the request id of the producer's recovery in flight, 0 for none.
func (f *feed) inFlight(p int) int {
	if a := f.m.byID[p].active; a != nil {
		return a.requestID
	}
	return 0
}

// recoveryInfo is the last published outcome of the producer's request.
func (f *feed) recoveryInfo(p int) types.RecoveryInfo {
	f.t.Helper()
	info, ok := f.out.lastInfo(p)
	if !ok {
		f.t.Fatalf("no recovery info of producer %d", p)
	}
	return info
}

// ---- assertions

func expect[T comparable](t *testing.T, got, want T, what string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

func expectTime(t *testing.T, got, want time.Time, what string) {
	t.Helper()
	if !got.Equal(want) {
		t.Fatalf("%s: got %s, want %s", what, fmtTime(got), fmtTime(want))
	}
}

func fmtTime(at time.Time) string {
	if at.IsZero() {
		return "none (a full snapshot)"
	}
	return at.UTC().Format(time.RFC3339Nano)
}

func expectDown(t *testing.T, f *feed, p int, want bool, what string) {
	t.Helper()
	expect(t, f.isDown(p), want, what+": producer "+fmt.Sprint(p)+" down")
}

func expectCalls(t *testing.T, f *feed, p, want int, what string) {
	t.Helper()
	expect(t, len(f.snapshots(p)), want, what+": recoveries asked for")
}

func expectLine(t *testing.T, lines []string, want string) {
	t.Helper()
	if !slices.Contains(lines, want) {
		t.Fatalf("log lacks %q, has:\n%s", want, strings.Join(lines, "\n"))
	}
}
