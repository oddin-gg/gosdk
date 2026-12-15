package recovery

import (
	"errors"
	"flag"
	"fmt"
	"math/rand"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A randomized test of the machine's rules about a session that processes late, against a
// model of what really happens to each session's queue: a queue with a length limit that
// drops its head when full, live traffic, the replays of the recoveries the machine asks
// for, and the order in which the facts of what a session took reach the machine (its
// messages when they settle, in the order taken; its alives as it takes them; its markers
// ahead of the samples queued). Each run is a random sequence of deliveries on time, late
// and replayed, alives, markers, refusals, answers that never come, timeouts, lost queues,
// lost connections, the safety net's resets, producers disabled and enabled (for long, or
// disabled and enabled again between two ticks), ticks, and a shutdown at any step or a calm
// end; after every step the rules below are checked. A session drops what a disabled producer
// sends, and reports the drop of the machine's own recoveries as the session does: what it
// dropped of the live messages is owed, from the tick after the drop, as what a queue dropped.
//
// Run more seeds with -invariant.seeds=N (from -invariant.from), one seed with
// -invariant.seed=S; -invariant.verbose prints the whole step list of a failing run.

var (
	invariantSeeds   = flag.Int("invariant.seeds", 0, "randomized invariant runs beyond the fixed seeds")
	invariantFrom    = flag.Int64("invariant.from", 1000, "first seed of -invariant.seeds")
	invariantSeed    = flag.Int64("invariant.seed", 0, "run only this seed of the randomized invariant test")
	invariantVerbose = flag.Bool("invariant.verbose", false, "print the whole step list of a failing run")
	invariantSurvey  = flag.Bool("invariant.survey", false, "go on past a violation and list every rule each run breaks")
	invariantEager   = flag.Bool("invariant.eager", false, "with -invariant.seed: the run with the eager safety net")
	invariantClocks  = flag.Bool("invariant.clocks", false, "with -invariant.seed: the run with the producers' clocks off the SDK's")
	invariantShort   = flag.Bool("invariant.short", false, "with -invariant.seed: the run with a stateful window of a few minutes")
)

// fixedSeeds run in CI.
var fixedSeeds = func() []int64 {
	seeds := make([]int64, 0, 16)
	for seed := range int64(16) {
		seeds = append(seeds, seed+1)
	}
	return seeds
}()

// Each seed runs eight times: with the safety net as configured by default, and with an
// eager one (a stale limit of 40 s for a window of 20 s) that resets often, so that its
// preflight recoveries meet refusals, lost channels and late lanes; each with the producers'
// clocks the SDK's, and with each producer's clock off from the SDK's by a steady offset
// (worldOptions.clocks); and each with the producers' stateful recovery window of three days,
// which no gap outlives, and of a few minutes, which gaps outlive (worldOptions.shortWindow).
func TestInvariant_RandomRuns(t *testing.T) {
	switch {
	case *invariantSeed != 0:
		runSeed(t, *invariantSeed, worldOptions{eagerNet: *invariantEager, clocks: *invariantClocks, shortWindow: *invariantShort})
	default:
		for _, seed := range fixedSeeds {
			runSeedVariants(t, seed)
		}
		for i := range *invariantSeeds {
			runSeedVariants(t, *invariantFrom+int64(i))
		}
	}
}

func runSeedVariants(t *testing.T, seed int64) {
	t.Helper()
	for _, short := range []bool{false, true} {
		for _, clocks := range []bool{false, true} {
			runSeed(t, seed, worldOptions{clocks: clocks, shortWindow: short})
			runSeed(t, seed, worldOptions{eagerNet: true, clocks: clocks, shortWindow: short})
		}
	}
}

// Runs that broke a rule, named by what broke: the first five when the exemption of a late
// delivery went by the life of the requests the session awaited, the next when one replayed
// message could count without bound, the next when a delay gap could be asked for between
// two ticks into a lane quiet since the first, the next two when a reset not made dropped
// the late start its gap had taken in, and then gave it back as a gap to a lane late again,
// the next when another client's marker did not end the replayed message's time, and the
// last when the test counted a disabled producer's replay, which the machine never hears
// of, as excusing a lateness. Each must hold its rules now.
func TestInvariant_RegressionRuns(t *testing.T) {
	for _, c := range []struct {
		name string
		seed int64
		opts worldOptions
	}{
		{"a request that delivered nothing hid a quiet spell, and a dropped message was lost", 6, worldOptions{}},
		{"requests that ended with nothing of them taken piled up while a session stalled", 14, worldOptions{}},
		{"the end of a replay restarted the count of a quiet spell, and a dropped message was lost", 1052, worldOptions{}},
		{"a delivery ahead of a replay was excused by the request's life, and a dropped message was lost", 1101, worldOptions{}},
		{"a lane's delay gap was asked for twice after its last genuine lateness", 1030, worldOptions{}},
		{"one replayed message, then deliveries reported of nothing and a stall, excused a 50 s lateness", 3874, worldOptions{}},
		{"a waiting delay gap went out between two ticks into a lane that had just turned quiet", 6207, worldOptions{}},
		{"a refused preflight of the net dropped the genuine late start its gap had taken in", 1464, worldOptions{eagerNet: true}},
		{"a reset not made gave a lane late again its start back as a gap, which went out into the backlog", 60829, worldOptions{eagerNet: true}},
		{"another client's marker was dropped, and one replayed message excused a lateness its second did not", 201692, worldOptions{eagerNet: true}},
		{"a disabled producer's replay, which the session reports nothing of, was counted as excusing a lateness", 901157, worldOptions{}},
	} {
		t.Run(c.name, func(t *testing.T) { runWorld(t, c.seed, c.opts) })
	}
}

func runSeed(t *testing.T, seed int64, opts worldOptions) {
	t.Helper()
	name := fmt.Sprintf("seed %d", seed)
	if opts.eagerNet {
		name += " eager net"
	}
	if opts.clocks {
		name += " clocks"
	}
	if opts.shortWindow {
		name += " short window"
	}
	t.Run(name, func(t *testing.T) { runWorld(t, seed, opts) })
}

func runWorld(t *testing.T, seed int64, opts worldOptions) {
	t.Helper()
	w := newWorld(t, seed, opts)
	v := w.run()
	if *invariantSurvey {
		rules := make([]string, 0, len(w.broken))
		for r := range w.broken {
			rules = append(rules, r)
		}
		slices.Sort(rules)
		t.Logf("seed %d: %d messages owed, %d covered by a completed recovery, %d left out by one as outside the window",
			seed, w.owedSeen, w.owedCovered, w.owedOutsideWindow)
		if *invariantVerbose {
			t.Log(w.stepList())
		}
		for _, r := range rules {
			t.Logf("seed %d breaks %s first at %s", seed, r, w.broken[r])
		}
		return
	}
	if v != "" {
		t.Fatalf("seed %d: %s\n%s", seed, v, w.stepList())
	}
}

// worldOptions narrow a run, for the regression cases.
type worldOptions struct {
	steps int
	// eagerNet runs the safety net with a stale limit of 40 s for a window of 20 s.
	eagerNet bool
	// clocks runs each producer's clock off from the SDK's by a steady offset, up to 40 s
	// either way; its own random source draws them, so the other runs of a seed are what
	// they were without it.
	clocks bool
	// shortWindow runs the producers with a stateful recovery window of a few minutes (one,
	// two, three or five), drawn by a random source of its own, so that the silences of the
	// API, its refusals and the slow retries leave gaps older than the window: the clamp of a
	// recovery's start to the window, the edge margin and the retry from where a recovery the
	// session may hold asked are reached. In a clocks run one producer in three is ahead of the
	// SDK by about its window, where a start before the window is asked for from the margin
	// after the window's start, after the SDK's clock.
	shortWindow bool
}

// ---- the model

type itemKind int

const (
	kindLive itemKind = iota
	kindAlive
	kindReplay
	kindMarker
)

func (k itemKind) String() string { return [...]string{"L", "A", "R", "M"}[k] }

// qItem is what a queue holds: a live message or an alive generated when it was queued
// (the producer's clock is the SDK's), or a replayed message or marker of a request.
type qItem struct {
	seq      int
	kind     itemKind
	producer int
	gen      time.Time
	enq      time.Duration
	request  int
}

// span is a stretch of the monotonic clock: [from, to).
type span struct{ from, to time.Duration }

func overlap(a, b span) time.Duration {
	return max(0, min(a.to, b.to)-max(a.from, b.from))
}

// owedItem is a live message a queue dropped. It is due once the machine has had what
// the session took after it that tells of it: the first delivery of its producer behind it
// that the session took, handled with everything taken before it, or the loss of the queue.
type owedItem struct {
	s        *mSession
	producer int
	gen      time.Time
	enq      time.Duration
	seq      int
	// lostWithQueue: the queue went, and its loss tells of it.
	lostWithQueue bool
	// byDisable: the session dropped it because the client had the producer disabled; the
	// machine is told by the enable epoch, which the tick after the drop reads at the latest.
	byDisable bool
	// the first delivery of the producer behind it that the session took
	yTaken  bool
	yAt     time.Duration
	yPosted bool
	due     bool
	dueAt   int
}

type mSession struct {
	n     int
	queue []qItem
	bound bool
	// speed is how many deliveries it takes a second; -1 takes all.
	speed int
	// pump is a message taken and not settled yet: its fact is not posted.
	pump *postedFact
	// the ground truth of the replay traffic: the take of the last delivery, whether it was
	// a replayed message, the spans of replayed messages (take to next take), and the
	// stretches each replayed message was in the queue or in processing.
	lastTake       time.Duration
	lastTakeReplay bool
	lastReplayEnq  time.Duration
	spans          []span
	involved       []span
	openInvolved   map[int]time.Duration // seq of a replayed item in the queue: its enqueue
	// settledTake is the latest take of a message or an alive not held whose fact the
	// machine handled: everything taken before it has been handled.
	settledTake time.Duration
	markers     map[int]bool
	// takenN and settledN count the messages the session took and the ones its pump settled
	// (admitted to the subscription's buffer): a settlement through a marker waits for the
	// messages taken before it. unsettled are the markers whose receipt is told and whose
	// settlement is not, in the order taken; settled and dropped are the requests whose
	// settlement was told, and the ones the session dropped (a disabled producer).
	takenN, settledN int
	unsettled        []unsettledMarker
	settled          map[int]bool
	dropped          map[int]bool
	owed             []*owedItem
	limit            int
}

// unsettledMarker is a receipt told whose settlement waits for the messages taken before it.
type unsettledMarker struct {
	producer, request int
	need              int // the messages that must have settled first
}

type postedFact struct {
	s     *mSession
	item  qItem
	taken Stamp
	gen   uint64
	held  bool
}

type pendingAnswer struct {
	at       int
	id       int
	event    bool
	producer int
	fate     string // accept, refuse, silent, nomarker
	sessions []*mSession
}

type requestRecord struct {
	id          int
	producer    int
	after       time.Time
	requestedAt time.Time
	delayOnly   bool
	mono        time.Duration
	// low is the start of the API's stateful window as the request went out, by the
	// producer's clock; edgeRule says the oldest gap it covers began before it, so that it may
	// skip the edge margin after low too.
	low      time.Time
	edgeRule bool
}

type world struct {
	t     *testing.T
	seed  int64
	rnd   *rand.Rand
	f     *feed
	opts  worldOptions
	sess  []*mSession
	seq   int
	step  int
	steps []string
	cur   []string
	// samples are the facts posted and not handled yet, in the order posted.
	samples []postedFact
	answers []pendingAnswer
	// requests by id; eventsSeen is how many event requests were taken in.
	requests   map[int]*requestRecord
	eventsSeen int
	completed  map[int]bool
	// disabled is, by producer, whether it is disabled now, and since when it was last;
	// blink are the producers disabled this second and enabled again before its tick.
	disabled     map[int]bool
	disabledSpan map[int]span
	blink        map[int]bool
	connDownAt   int
	reopenAt     map[int]int
	resets       []resetTodo
	sabotaged    int
	refusals     int
	// lastDelayOnly is, by producer, when the last recovery of a delay gap alone went out.
	lastDelayOnly map[int]time.Duration
	// lastGenuine is when a delivery last waited longer than the limit with the replay in
	// its wait taken out, or with a producer disabled in its wait, by producer.
	lastGenuine map[laneKey]time.Duration
	calm        bool
	calmDelay   map[laneKey][]time.Duration
	violation   string
	prevLanes   map[laneKey]laneSnap
	logsSeen    int
	// endsSeen is how many of the outbox's request ends the settlement invariant has looked at.
	endsSeen int
	events   int
	// statusCount and statusAt are, by producer, how many status changes it had and when
	// the last was seen.
	statusCount map[int]int
	statusAt    map[int]time.Duration
	// stats counts the owed messages: dropped, due, covered.
	owedSeen, owedCovered int
	// broken is, in a survey, the first violation of each rule.
	broken map[string]string
	// skew is, by producer, how far its clock is ahead of the SDK's in a clocks run (behind
	// for a negative one), drawn from a random source of its own.
	skew map[int]time.Duration
	// window is the producers' stateful recovery window.
	window time.Duration
	// lostReplays are, by session, the recoveries whose replay, all of it or a part, went
	// with a lost queue or was sent while the session's queue was not bound, by request id:
	// the session misses what they sent from their start (rule 16).
	lostReplays map[*mSession]map[int]*requestRecord
	// owedOutsideWindow counts the owed messages a completed recovery left out because they
	// lay before the window, or in the edge margin after it for a gap older than the window.
	owedOutsideWindow int
}

type resetTodo struct {
	s      *mSession
	number uint64
}

type laneKey struct {
	s uuid.UUID
	p int
}

type laneSnap struct {
	lateSet  bool
	lateFrom time.Time
	genuine  bool
}

func newWorld(t *testing.T, seed int64, opts worldOptions) *world {
	w := &world{
		t: t, seed: seed, rnd: rand.New(rand.NewSource(seed)), opts: opts,
		requests: map[int]*requestRecord{}, completed: map[int]bool{},
		disabled: map[int]bool{}, disabledSpan: map[int]span{}, blink: map[int]bool{}, reopenAt: map[int]int{},
		lastDelayOnly: map[int]time.Duration{}, lastGenuine: map[laneKey]time.Duration{},
		calmDelay: map[laneKey][]time.Duration{}, prevLanes: map[laneKey]laneSnap{}, broken: map[string]string{},
		statusCount: map[int]int{}, statusAt: map[int]time.Duration{},
		skew: map[int]time.Duration{}, lostReplays: map[*mSession]map[int]*requestRecord{},
		window: statefulWindow * time.Minute,
	}
	if opts.clocks {
		clockRnd := rand.New(rand.NewSource(seed ^ 0x5eed))
		for _, p := range []int{pre, live} {
			w.skew[p] = time.Duration(clockRnd.Intn(81)-40) * time.Second
		}
	}
	if opts.shortWindow {
		// a random source of its own, so the other runs of a seed are what they were without it
		windowRnd := rand.New(rand.NewSource(seed ^ 0x3a11))
		w.window = time.Duration([]int{1, 2, 3, 5}[windowRnd.Intn(4)]) * time.Minute
		for _, p := range []int{pre, live} {
			if opts.clocks && windowRnd.Intn(3) == 0 {
				// ahead of the SDK by about the window: from the window less the margin to the
				// window and half a minute more
				margin := modelEdgeMargin(w.window)
				w.skew[p] = w.window - margin + time.Duration(windowRnd.Int63n(int64(margin+30*time.Second)))
			}
		}
	}
	if w.opts.steps == 0 {
		w.opts.steps = 900
	}
	settings := defaultSettings()
	if opts.eagerNet {
		settings.staleLimit, settings.staleWindow = 40*time.Second, 20*time.Second
	}
	w.f = newFeedWith(t, settings, int(w.window/time.Minute))
	w.f.out.onRequest = w.onRequest
	w.f.out.onReset = func(id uuid.UUID, number uint64) {
		for _, s := range w.sess {
			if sid(s.n) == id {
				w.resets = append(w.resets, resetTodo{s: s, number: number})
			}
		}
	}
	limit := 70 + w.rnd.Intn(150)
	for n := 1; n <= 2; n++ {
		w.sess = append(w.sess, &mSession{n: n, bound: true, speed: 50, markers: map[int]bool{}, settled: map[int]bool{}, dropped: map[int]bool{}, openInvolved: map[int]time.Duration{}, limit: limit})
		w.f.open(n, all)
	}
	w.f.startFeed()
	w.note("open sessions 1 and 2, queue limit %d", limit)
	return w
}

func (w *world) note(format string, args ...any) {
	w.cur = append(w.cur, fmt.Sprintf(format, args...))
}

func (w *world) stepList() string {
	lines := w.steps
	var b strings.Builder
	from := 0
	if !*invariantVerbose && len(lines) > 400 {
		from = len(lines) - 400
		fmt.Fprintf(&b, "(%d earlier steps left out; -invariant.verbose prints them)\n", from)
	}
	for _, l := range lines[from:] {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

func (w *world) mono() time.Duration { return w.f.m.mono() }

// fail records a violation of a rule, named by its number in the list of rules (see
// checkOwed and the checks after it).
func (w *world) fail(rule, format string, args ...any) {
	msg := fmt.Sprintf("step %d: rule %s: ", w.step, rule) + fmt.Sprintf(format, args...)
	if *invariantSurvey {
		if _, ok := w.broken[rule]; !ok {
			w.broken[rule] = msg
		}
		return
	}
	if w.violation == "" {
		w.violation = msg
	}
}

// run is one run: the random steps, then a shutdown at a random step or a calm end.
func (w *world) run() string {
	shutdownAt := -1
	if w.rnd.Intn(3) == 0 {
		shutdownAt = w.opts.steps/3 + w.rnd.Intn(w.opts.steps*2/3)
	}
	for w.step = 1; w.step <= w.opts.steps && w.violation == ""; w.step++ {
		if w.step == shutdownAt {
			// the facts of the last second are partly queued as the feed closes
			w.disruptions()
			w.transport()
			w.produce()
			w.api()
			for _, s := range w.sess {
				w.consume(s)
			}
			w.endBlinks()
			w.handleSamples(w.rnd.Intn(len(w.samples) + 1))
			w.shutdown()
			w.flush()
			return w.violation
		}
		w.second()
		w.flush()
	}
	if w.violation != "" {
		return w.violation
	}
	// the calm end: every consumer fast, the API answers, nothing breaks
	w.calm = true
	w.note("calm: consumers fast, the API answers, nothing breaks")
	for _, s := range w.sess {
		s.speed = -1
	}
	for p := range w.disabled {
		if w.disabled[p] {
			w.enable(p)
		}
	}
	end := w.step + 8*60
	for ; w.step <= end && w.violation == ""; w.step++ {
		w.second()
		w.flush()
	}
	if w.violation == "" {
		w.checkLiveness()
	}
	w.flush()
	return w.violation
}

func (w *world) flush() {
	if len(w.cur) > 0 {
		w.steps = append(w.steps, fmt.Sprintf("%4d: %s", w.step, strings.Join(w.cur, "; ")))
		w.cur = nil
	}
}

// second is one second of the world.
func (w *world) second() {
	w.disruptions()
	w.transport()
	w.produce()
	w.api()
	for _, s := range w.sess {
		w.consume(s)
	}
	w.endBlinks()
	w.takeInEvents()
	// the actor handles the samples queued before it looks at the clock, most of the time
	if w.rnd.Intn(8) == 0 && len(w.samples) > 0 {
		w.handleSamples(w.rnd.Intn(len(w.samples)))
	} else {
		w.handleSamples(len(w.samples))
	}
	w.f.clock.advance(time.Second - w.f.clock.mono%time.Second)
	w.call(func() { w.f.m.tick() })
	w.disabledDropsDue()
	w.checkAfterTick()
}

// endBlinks enables again the producers disabled this second and not enabled while the
// sessions took, before the tick: the machine sees the disable and the enable only by the
// enable epoch.
func (w *world) endBlinks() {
	for _, p := range []int{pre, live} {
		if w.blink[p] {
			delete(w.blink, p)
			w.enable(p)
		}
	}
}

// disabledDropsDue makes the live messages the sessions dropped for a disabled producer due:
// the tick has read the enable epoch.
func (w *world) disabledDropsDue() {
	for _, s := range w.sess {
		for _, o := range s.owed {
			if o.byDisable && !o.due {
				o.due, o.dueAt = true, w.step
			}
		}
	}
	w.checkOwed()
}

// call runs a fact through the machine and checks what must hold after every fact.
func (w *world) call(fn func()) {
	before := w.f.m.counters.failed
	timedOut := w.f.m.counters.timedOut
	refusals := w.refusals
	fn()
	// the actor publishes the resume points after every fact
	w.f.m.publishResumePoints()
	for _, p := range []int{pre, live} {
		if point, ok := w.f.out.lastPoint(p); ok && !w.f.m.closing {
			w.checkPoints(p, "the resume point", point)
		}
		if !w.f.m.byID[p].hasAlive {
			continue
		}
		for _, s := range w.f.m.sessions {
			if l := s.lane(p); l != nil {
				w.checkPoints(p, "the checkpoint of session "+s.id.String(), l.checkpoint)
			}
		}
	}
	w.seeCompletions()
	if d := w.f.m.counters.failed - before; d > (w.refusals-refusals)+(w.f.m.counters.timedOut-timedOut) {
		w.fail("9 no failures from lateness", "a recovery failed with no refusal and no timeout behind it")
	}
	w.checkLanes()
	w.checkOwed()
}

// checkEndedSettlements holds every recovery that ended as completed to the settlement rule,
// snapshot recoveries and event recoveries alike: it ends only once each session it awaited,
// and whose receipt was told, has settled through it. The ends are the outbox's, not the log's,
// so an event recovery is covered as well.
func (w *world) checkEndedSettlements() {
	for ; w.endsSeen < len(w.f.out.finishes); w.endsSeen++ {
		e := w.f.out.finishes[w.endsSeen]
		if !e.Completed {
			continue
		}
		for _, s := range w.sess {
			if !slices.Contains(e.Sessions, sid(s.n)) || slices.Contains(e.Dropped, sid(s.n)) {
				continue
			}
			if s.markers[e.RequestID] && !s.settled[e.RequestID] && !s.dropped[e.RequestID] {
				w.fail("17 settlement", "recovery %d (event: %v) ended completed with session %d's receipt told and its settlement not", e.RequestID, e.Event, s.n)
			}
		}
	}
}

var completedLine = regexp.MustCompile(`^INFO Recovery (\d+) of producer (\d+) completed`)

// seeCompletions reads the completions from the log: a completed recovery covers what the
// sessions that took its marker dropped, from its start to when it was asked for.
func (w *world) seeCompletions() {
	w.checkEndedSettlements()
	w.f.logs.mu.Lock()
	lines := slices.Clone(w.f.logs.lines[w.logsSeen:])
	w.logsSeen = len(w.f.logs.lines)
	w.f.logs.mu.Unlock()
	for _, line := range lines {
		m := completedLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		id, _ := strconv.Atoi(m[1])
		w.completed[id] = true
		r := w.requests[id]
		if r != nil {
			for _, s := range w.sess {
				if s.markers[id] && !s.settled[id] && !s.dropped[id] {
					w.fail("17 settlement", "recovery %d completed with session %d's receipt told and its settlement not", id, s.n)
				}
			}
		}
		if r == nil {
			continue
		}
		margin := modelEdgeMargin(w.window)
		for _, s := range w.sess {
			if !s.markers[id] {
				continue
			}
			s.owed = slices.DeleteFunc(s.owed, func(o *owedItem) bool {
				if o.producer != r.producer || o.gen.After(r.requestedAt) {
					return false
				}
				if !o.gen.Before(r.after) {
					w.owedCovered++
					return true
				}
				// before the recovery's start: lost to the window when it lay before the window's
				// start, or in the margin after it for a gap older than the window; any other one
				// stays owed, and rule 1 finds it once its lane's start has passed it
				if o.gen.Before(r.low) || (r.edgeRule && o.gen.Before(r.low.Add(margin))) {
					w.owedOutsideWindow++
					return true
				}
				return false
			})
			// what the session lost of the replays of the producer is reached, or rule 16 found
			// at this recovery's request that it starts past it
			for xid, x := range w.lostReplays[s] {
				if x.producer == r.producer {
					delete(w.lostReplays[s], xid)
				}
			}
		}
	}
}

// ---- what happens to the world

func (w *world) disruptions() {
	if w.calm {
		return
	}
	for _, s := range w.sess {
		if w.rnd.Intn(45) == 0 {
			speeds := []int{-1, 50, 4, 2, 1, 1, 0, 0}
			s.speed = speeds[w.rnd.Intn(len(speeds))]
			w.note("s%d speed %d", s.n, s.speed)
		}
		if s.bound && w.connDownAt == 0 && w.rnd.Intn(700) == 0 {
			w.loseQueue(s, "channel lost")
			s.bound = false
			w.call(func() { w.f.lost(s.n) })
			w.reopenAt[s.n] = w.step + 1 + w.rnd.Intn(5)
		}
	}
	if w.connDownAt == 0 && w.rnd.Intn(1200) == 0 {
		for _, s := range w.sess {
			w.loseQueue(s, "connection down")
		}
		w.call(func() { w.f.connectionDown() })
		w.connDownAt = w.step + 1 + w.rnd.Intn(4)
	}
	for _, p := range []int{pre, live} {
		switch {
		case w.rnd.Intn(1500) == 0 && !w.disabled[p]:
			w.disabled[p] = true
			w.disabledSpan[p] = span{from: w.mono(), to: time.Duration(1 << 62)}
			w.f.cat.disabled[p] = true
			w.note("disable %d", p)
		case w.disabled[p] && !w.blink[p] && w.rnd.Intn(60) == 0:
			w.enable(p)
		case !w.disabled[p] && w.rnd.Intn(300) == 0:
			// disabled for what the sessions take this second, and enabled again before the tick
			w.disabled[p], w.blink[p] = true, true
			w.disabledSpan[p] = span{from: w.mono(), to: time.Duration(1 << 62)}
			w.f.cat.setDisabled(p, true)
			w.note("disable %d until the tick", p)
		}
		if w.connDownAt == 0 && !w.disabled[p] && w.rnd.Intn(1500) == 0 {
			w.note("unsubscribed alive of %d", p)
			w.call(func() { w.aliveOf(p, false) })
		}
	}
	if w.connDownAt == 0 && w.rnd.Intn(150) == 0 {
		p := []int{pre, live}[w.rnd.Intn(2)]
		if id, err := w.f.m.recoverEvent(p, matchN(w.rnd.Intn(5)), false); err == nil {
			w.note("event recovery %d of %d", id, p)
		}
	}
	if w.connDownAt == 0 && w.rnd.Intn(200) == 0 {
		// another client's replay, routed to one session's queue too, with its marker
		s := w.sess[w.rnd.Intn(len(w.sess))]
		w.events++
		id := 900000 + w.events
		p := []int{pre, live}[w.rnd.Intn(2)]
		n := 1 + w.rnd.Intn(4)
		for range n {
			w.enqueue(s, qItem{kind: kindReplay, producer: p, gen: w.f.now().Add(-time.Hour), request: id})
		}
		w.enqueue(s, qItem{kind: kindMarker, producer: p, request: id})
		w.note("s%d: another client's replay %d of %d, %d messages", s.n, id, p, n)
	}
	if w.connDownAt == 0 && w.rnd.Intn(300) == 0 {
		// a client that asks for many events at once
		p := []int{pre, live}[w.rnd.Intn(2)]
		for range 30 {
			w.events++
			_, _ = w.f.m.recoverEvent(p, matchN(100+w.events), false)
		}
		w.note("30 event recoveries of %d", p)
	}
}

func (w *world) enable(p int) {
	w.disabled[p] = false
	sp := w.disabledSpan[p]
	sp.to = w.mono()
	w.disabledSpan[p] = sp
	w.f.cat.setDisabled(p, false)
	w.note("enable %d", p)
}

// disabledSince reports whether the producer was disabled at some time since at.
func (w *world) disabledSince(p int, at time.Duration) bool {
	sp, ok := w.disabledSpan[p]
	return ok && sp.to > at
}

// anyDisabledSince reports whether a producer was disabled at some time since at, or within
// maxReplaySpan before it: the session took deliveries then that it reports nothing of, and
// the machine cannot tell where the span of a replayed message before them ended, which it
// counts up to maxReplaySpan.
func (w *world) anyDisabledSince(at time.Duration) bool {
	return w.disabledSince(pre, at-maxReplaySpan) || w.disabledSince(live, at-maxReplaySpan)
}

// loseQueue empties the session's queue: what it held is lost with it.
func (w *world) loseQueue(s *mSession, why string) {
	lost := 0
	for _, it := range s.queue {
		if it.kind == kindLive && !w.disabledSince(it.producer, it.enq) {
			s.owed = append(s.owed, &owedItem{s: s, producer: it.producer, gen: it.gen, enq: it.enq, seq: it.seq, lostWithQueue: true, due: true, dueAt: w.step})
			lost++
		}
		if it.kind == kindReplay && !w.disabledSince(it.producer, it.enq) {
			w.loseReplay(s, it.request)
		}
		w.leaveQueue(s, it)
	}
	s.queue = nil
	w.note("s%d %s: %d live lost", s.n, why, lost)
}

func (w *world) transport() {
	if w.connDownAt != 0 && w.step >= w.connDownAt {
		w.connDownAt = 0
		w.note("connection up")
		w.call(func() { w.f.m.connectionUp() })
		for _, s := range w.sess {
			s.bound = true
			if _, lost := w.reopenAt[s.n]; lost {
				// its channel, lost before the connection went, is opened with the rest
				delete(w.reopenAt, s.n)
				w.call(func() { w.f.reopened(s.n) })
				continue
			}
			// the transport announces the queue bound in place of the one the connection
			// took (connectionDown moved the session to it), as it announces every one: the
			// next loss retires it, not the one before
			w.call(func() { w.f.m.channelReopened(sid(s.n), w.f.gen(s.n)) })
		}
	}
	for _, s := range w.sess {
		if at, ok := w.reopenAt[s.n]; ok && w.step >= at && w.connDownAt == 0 {
			delete(w.reopenAt, s.n)
			s.bound = true
			w.note("s%d channel reopened", s.n)
			w.call(func() { w.f.reopened(s.n) })
		}
	}
	resets := w.resets
	w.resets = nil
	for _, r := range resets {
		w.loseQueue(r.s, "reset")
		w.call(func() { w.f.resetDoneOf(sid(r.s.n), r.number, true) })
	}
}

func (w *world) enqueue(s *mSession, it qItem) {
	if !s.bound {
		return
	}
	w.seq++
	it.seq = w.seq
	it.enq = w.mono()
	if it.kind == kindReplay {
		s.openInvolved[it.seq] = it.enq
	}
	s.queue = append(s.queue, it)
	for len(s.queue) > s.limit {
		w.drop(s)
	}
}

// drop takes the head of a full queue.
func (w *world) drop(s *mSession) {
	head := s.queue[0]
	s.queue = s.queue[1:]
	now := w.mono()
	w.leaveQueue(s, head)
	if head.kind != kindLive {
		return
	}
	limit := w.f.m.settings.maxInactivity
	waited := now - head.enq
	residency := span{from: head.enq, to: now + 1}
	tainted := slices.ContainsFunc(s.involved, func(sp span) bool { return overlap(sp, residency) > 0 })
	for _, enq := range s.openInvolved {
		if enq <= now {
			tainted = true
		}
	}
	if s.lastTakeReplay && s.lastTake <= now {
		tainted = true
	}
	switch {
	case w.anyDisabledSince(head.enq):
	case waited <= limit+15*time.Second:
		// the premise of the rule: a queue that drops what waited less than the limit
		// and an alive's interval says nothing the machine could see
		w.note("s%d dropped L%d of %d after %s: under the premise, not checked", s.n, head.seq, head.producer, waited)
	case tainted:
		w.note("s%d dropped L%d of %d with replay traffic in its wait: not checked", s.n, head.seq, head.producer)
	default:
		w.note("s%d dropped L%d of %d (waited %s): owed", s.n, head.seq, head.producer, waited)
		w.owedSeen++
		s.owed = append(s.owed, &owedItem{s: s, producer: head.producer, gen: head.gen, enq: head.enq, seq: head.seq})
	}
}

// leaveQueue ends what a replayed item's stay in the queue counts for.
func (w *world) leaveQueue(s *mSession, it qItem) {
	if enq, ok := s.openInvolved[it.seq]; ok {
		delete(s.openInvolved, it.seq)
		s.involved = append(s.involved, span{from: enq, to: w.mono() + 1})
	}
}

func (w *world) produce() {
	if w.connDownAt != 0 {
		return
	}
	second := int(w.f.now().Sub(w.f.start) / time.Second)
	for _, p := range []int{pre, live} {
		now := w.producerClock(p)
		if second%10 == 0 {
			w.call(func() { w.aliveOf(p, true) })
			for _, s := range w.sess {
				w.enqueue(s, qItem{kind: kindAlive, producer: p, gen: now})
			}
		}
		if w.rnd.Intn(10) < 8 {
			for _, s := range w.sess {
				w.enqueue(s, qItem{kind: kindLive, producer: p, gen: now})
			}
		}
	}
}

// producerClock is the producer's clock now: the SDK's but in a clocks run.
func (w *world) producerClock(p int) time.Time { return w.f.now().Add(w.skew[p]) }

// aliveOf is an alive of the producer on the alive channel, stamped by its clock. One of a
// disabled producer tells its clock alone (rule 13).
func (w *world) aliveOf(p int, subscribed bool) {
	if w.disabled[p] {
		tr := w.f.m.byID[p]
		before := aliveState(tr)
		w.sendAlive(p, subscribed)
		if after := aliveState(tr); after != before {
			w.fail("13 a disabled producer's alive tells its clock alone", "an alive of disabled %d changed %+v to %+v", p, before, after)
		}
		if n := len(tr.recentOffsets); n == 0 || tr.recentOffsets[n-1].at != w.mono() {
			w.fail("13 a disabled producer's alive tells its clock alone", "an alive of disabled %d kept no offset", p)
		}
		return
	}
	w.sendAlive(p, subscribed)
}

// aliveSnap is what an alive of the producer that counts may change.
type aliveSnap struct {
	hasAlive, subscribed, inactive, down, gap bool
	lastAliveAt                               time.Duration
	offset                                    clockOffset
	safePoint                                 time.Time
}

func aliveState(tr *track) aliveSnap {
	return aliveSnap{
		hasAlive: tr.hasAlive, subscribed: tr.subscribed, inactive: tr.inactive, down: tr.down, gap: tr.gap != nil,
		lastAliveAt: tr.lastAliveAt, offset: tr.offset, safePoint: tr.safePoint,
	}
}

// sendAlive is the alive itself, as the machine is given it.
func (w *world) sendAlive(p int, subscribed bool) {
	if !w.opts.clocks {
		if subscribed {
			w.f.alive(p)
		} else {
			w.f.unsubscribed(p)
		}
		return
	}
	at := w.producerClock(p)
	w.f.m.alive(p, at, aliveMark(at, w.f.stamp()), w.f.stamp(), subscribed)
}

// checkPoints: no resume point published, no recovery asked for and, once the machine knows
// the producer's clock, no checkpoint lies after the producer's clock, nor after the SDK's
// for a producer whose clock is ahead of it.
func (w *world) checkPoints(p int, what string, point time.Time) {
	if point.IsZero() {
		return
	}
	if bound := earlierOf(w.producerClock(p), w.f.now()); point.After(bound) {
		w.fail("12 no point ahead", "%s of %d, %s, is after the producer's clock or the SDK's, %s", what, p, fmtTime(point), fmtTime(bound))
	}
}

// onRequest is the API's side of a recovery the machine asks for: its fate, and what the
// test checks of its pace.
func (w *world) onRequest(c snapshotRequest) {
	tr := w.f.m.byID[c.producerID]
	a := tr.active
	r := &requestRecord{id: c.requestID, producer: c.producerID, after: c.after, requestedAt: a.requestedAt, mono: w.mono()}
	r.delayOnly = tr.gap == nil && tr.rewind == nil
	anyLate := false
	var lateKeys []laneKey
	for _, s := range w.f.m.sessions {
		l := s.lane(c.producerID)
		if l == nil || l.gap == nil || l.gap.seq > a.covers {
			continue
		}
		if !l.gap.onlyLate {
			r.delayOnly = false
		} else {
			anyLate = true
			lateKeys = append(lateKeys, laneKey{s.id, c.producerID})
		}
	}
	r.delayOnly = r.delayOnly && anyLate
	if r.delayOnly {
		for _, s := range w.f.m.sessions {
			l := s.lane(c.producerID)
			if l == nil {
				continue
			}
			// late as the delay check would find it now, or keeping a late start: the recovery
			// goes to every session that receives the producer, a late one's backlog included,
			// whether that lane has a gap of its own or not
			mono, limit := w.mono(), w.f.m.settings.maxInactivity
			quiet := l.taken && mono-l.lastAt > limit && w.f.m.aliveRecent(tr, mono)
			if (l.hasAge && l.age > limit && w.f.m.offsetFresh(tr, mono)) || quiet || l.lateSet || len(l.held) > 0 {
				w.fail("8 pacing", "recovery %d of a delay gap alone went out while session %s is late (age %s, quiet %v, late start %v, held %d)",
					c.requestID, s.id, l.age, quiet, l.lateSet, len(l.held))
			}
		}
	}
	if r.delayOnly {
		every := delayRecoveryEvery * w.f.m.settings.maxInactivity
		if last, ok := w.lastDelayOnly[c.producerID]; ok && r.mono-last < every {
			w.fail("8 pacing", "delay recoveries of producer %d %s apart, less than %s", c.producerID, r.mono-last, every)
		}
		w.lastDelayOnly[c.producerID] = r.mono
		if w.calm {
			for _, k := range lateKeys {
				w.calmDelay[k] = append(w.calmDelay[k], r.mono)
			}
		}
	}
	w.requests[c.requestID] = r
	w.checkRequestStart(c, r, tr, a)
	var sessions []*mSession
	for _, s := range w.sess {
		if a.awaited[sid(s.n)] {
			sessions = append(sessions, s)
		}
	}
	w.note("request %d of %d from %s (delay only %v)", c.requestID, c.producerID, fmtTime(c.after), r.delayOnly)
	w.answers = append(w.answers, pendingAnswer{at: w.step + w.rnd.Intn(3), id: c.requestID, producer: c.producerID, fate: w.fate(), sessions: sessions})
}

// modelEdgeMargin is how far past the window's start a recovery of a gap older than the
// window may start: a minute, at most a quarter of the window.
func modelEdgeMargin(window time.Duration) time.Duration { return min(time.Minute, window/4) }

// checkRequestStart checks where a recovery starts against the API's stateful window as the
// producer's clock places it as the request goes out (the alives of the model are on time,
// so the machine's readings of that clock are exact):
//
//   - rule 12, no point ahead: the start lies after neither the producer's clock nor the SDK's,
//     but for a producer ahead of the SDK by about its window or more, whose start before the
//     window may lie up to the margin after the window's start, which is after the SDK's clock;
//   - rule 15, no start before the window: the API refuses one;
//   - rule 14, no skip inside the window: the start lies after neither the start of a gap it
//     covers that began inside the window, nor a start inside the window of a recovery that a
//     gap it covers asks for again (gap.asked); the edge margin applies to a gap that began
//     before the window alone;
//   - rule 16, no skip of a lost replay: the start lies after no start inside the window of a
//     recovery whose replay a session lost with its queue, or was sent while the session's
//     queue was not bound, that no completed recovery has reached the session since, and that
//     lies at or after the start of the session's gap the request covers: the machine must
//     have kept that start for the gap, whatever path lost the replay. One that started before
//     the gap repeated what the session had taken live then (the model's replays carry no
//     messages of their own: a session's live messages are what rule 1 counts).
func (w *world) checkRequestStart(c snapshotRequest, r *requestRecord, tr *track, a *active) {
	m := w.f.m
	// a completion that made the machine ask for this recovery, handled in the same fact, is
	// in the log already: what it reached counts
	w.seeCompletions()
	sdkNow, producerNow := w.f.now(), w.producerClock(c.producerID)
	r.low = producerNow.Add(-w.window)
	margin := modelEdgeMargin(w.window)
	oldest := m.oldestGap(tr)
	r.edgeRule = !oldest.IsZero() && oldest.Before(r.low)
	if c.after.IsZero() {
		return
	}
	what := "the recovery " + strconv.Itoa(c.requestID)
	if edge := r.low.Add(margin); edge.After(sdkNow) {
		// a producer ahead by about its window: capped at the SDK's clock, a start before the
		// window would stay before it
		if c.after.After(earlierOf(producerNow, edge)) {
			w.fail("12 no point ahead", "%s of %d, %s, is after the producer's clock and the margin after its window's start, %s", what, c.producerID, fmtTime(c.after), fmtTime(edge))
		}
	} else {
		w.checkPoints(c.producerID, what, c.after)
	}
	if c.after.Before(r.low) {
		w.fail("15 no start before the window", "%s of %d starts at %s, before the window's start %s", what, c.producerID, fmtTime(c.after), fmtTime(r.low))
	}
	inside := func(g *gap, whose string) {
		if g == nil || g.seq > a.covers {
			return
		}
		if !g.from.Before(r.low) && c.after.After(g.from) {
			w.fail("14 no skip inside the window", "%s of %d starts at %s, past the start %s of %s, inside the window from %s",
				what, c.producerID, fmtTime(c.after), fmtTime(g.from), whose, fmtTime(r.low))
		}
		for _, at := range g.asked {
			// one before the gap's own start asked for what the session had: no need of it
			if !at.Before(r.low) && !at.Before(g.from) && c.after.After(at) {
				w.fail("14 no skip inside the window", "%s of %d starts at %s, past %s, where a recovery %s asks for again started, inside the window from %s",
					what, c.producerID, fmtTime(c.after), fmtTime(at), whose, fmtTime(r.low))
			}
		}
	}
	inside(tr.gap, "the producer's gap")
	inside(tr.rewind, "the client's rewind")
	for _, s := range m.sessions {
		if l := s.lane(c.producerID); l != nil {
			inside(l.gap, "the gap of session "+s.id.String())
		}
	}
	for _, s := range w.sess {
		ms := m.session(sid(s.n))
		if !a.awaited[sid(s.n)] || ms == nil {
			continue
		}
		l := ms.lane(c.producerID)
		if l == nil || l.gap == nil || l.gap.seq > a.covers {
			continue
		}
		for _, x := range w.lostReplays[s] {
			// a replay that started before the lane's gap repeated what the session had taken
			// live before that gap began: no need of it
			if x.producer == c.producerID && !x.after.IsZero() && !x.after.Before(r.low) && !x.after.Before(l.gap.from) && c.after.After(x.after) {
				w.fail("16 no skip of a lost replay", "%s of %d starts at %s, past %s, where recovery %d started, whose replay session %d lost, inside the window from %s",
					what, c.producerID, fmtTime(c.after), fmtTime(x.after), x.id, s.n, fmtTime(r.low))
			}
		}
	}
}

// loseReplay notes that the session lost what the recovery sent, or a part of it.
func (w *world) loseReplay(s *mSession, id int) {
	x := w.requests[id]
	if x == nil {
		return
	}
	if w.lostReplays[s] == nil {
		w.lostReplays[s] = map[int]*requestRecord{}
	}
	w.lostReplays[s][id] = x
}

// takeInEvents gives the event recoveries the machine sent their fates.
func (w *world) takeInEvents() {
	for ; w.eventsSeen < len(w.f.out.events); w.eventsSeen++ {
		e := w.f.out.events[w.eventsSeen]
		ea := w.f.m.eventRecoveries[e.requestID]
		if ea == nil {
			continue
		}
		var sessions []*mSession
		for _, s := range w.sess {
			if ea.awaited[sid(s.n)] {
				sessions = append(sessions, s)
			}
		}
		w.answers = append(w.answers, pendingAnswer{at: w.step + w.rnd.Intn(3), id: e.requestID, event: true, producer: e.producerID, fate: w.fate(), sessions: sessions})
	}
}

func (w *world) fate() string {
	if w.calm {
		return "accept"
	}
	switch n := w.rnd.Intn(100); {
	case n < 4:
		return "refuse"
	case n < 6:
		return "silent"
	case n < 8:
		return "nomarker"
	default:
		return "accept"
	}
}

func (w *world) api() {
	var left []pendingAnswer
	for _, a := range w.answers {
		if a.at > w.step {
			left = append(left, a)
			continue
		}
		switch a.fate {
		case "refuse":
			w.sabotaged++
			w.note("refuse %d", a.id)
			w.call(func() {
				w.refusals++
				w.f.m.answered(a.id, errors.New("503"))
			})
		case "silent":
			w.sabotaged++
			w.note("no answer to %d", a.id)
		default:
			w.note("accept %d", a.id)
			w.call(func() { w.f.m.answered(a.id, nil) })
			n := w.rnd.Intn(5)
			for _, s := range a.sessions {
				if !s.bound && n > 0 && !w.disabled[a.producer] {
					// what it sends goes nowhere
					w.loseReplay(s, a.id)
				}
				for range n {
					w.enqueue(s, qItem{kind: kindReplay, producer: a.producer, gen: w.f.now().Add(-time.Hour), request: a.id})
				}
				if a.fate == "nomarker" {
					continue
				}
				w.enqueue(s, qItem{kind: kindMarker, producer: a.producer, request: a.id})
			}
			if a.fate == "nomarker" {
				w.sabotaged++
			}
		}
	}
	w.answers = left
}

// consume is the session taking from its queue for a second.
func (w *world) consume(s *mSession) {
	if !s.bound {
		return
	}
	n := s.speed
	if n < 0 {
		n = 200
	}
	var took []string
	for range n {
		if len(s.queue) == 0 {
			break
		}
		for _, p := range []int{pre, live} {
			if w.blink[p] && w.rnd.Intn(3) == 0 {
				// enabled again while the sessions take: what they take next of it reaches the
				// machine before the tick
				delete(w.blink, p)
				w.enable(p)
			}
		}
		it := s.queue[0]
		s.queue = s.queue[1:]
		w.f.clock.advance(time.Millisecond)
		w.take(s, it)
		took = append(took, fmt.Sprintf("%s%d/%d", it.kind, it.seq, it.producer))
	}
	if len(took) > 0 {
		w.note("s%d took %s", s.n, strings.Join(took, " "))
	}
	if s.pump != nil && s.speed != 0 && w.rnd.Intn(2) == 0 {
		w.settlePump(s)
	}
	w.settleMarkers(s)
}

// settleMarkers tells the machine the settlements that are due, in the order of the markers:
// the messages taken before a marker have settled (the pump admitted them), and the session's
// worker posts it, now or a second later. A stalled subscriber (speed 0) settles nothing.
// What is not told when the world ends is lost with the session, as a close before it.
func (w *world) settleMarkers(s *mSession) {
	for len(s.unsettled) > 0 && s.speed != 0 {
		u := s.unsettled[0]
		if s.settledN < u.need {
			return
		}
		if !w.calm && w.rnd.Intn(3) == 0 {
			return
		}
		s.unsettled = s.unsettled[1:]
		s.settled[u.request] = true
		w.note("s%d settled through the marker of %d", s.n, u.request)
		w.call(func() { w.f.m.markerSettled(sid(s.n), u.producer, u.request) })
	}
}

// take is the session taking a delivery: the ground truth of replay traffic, and the fact
// it posts.
func (w *world) take(s *mSession, it qItem) {
	stamp := w.f.stamp()
	now := stamp.mono
	w.leaveQueue(s, it)
	if s.lastTakeReplay {
		s.spans = append(s.spans, span{from: s.lastTake, to: now})
		s.involved = append(s.involved, span{from: s.lastReplayEnq, to: now})
	}
	s.lastTake, s.lastTakeReplay = now, it.kind == kindReplay
	s.lastReplayEnq = it.enq
	w.prune(s)
	// the first delivery of its producer behind an owed message
	if it.kind == kindLive || it.kind == kindAlive {
		for _, o := range s.owed {
			if o.producer == it.producer && !o.yTaken && it.seq > o.seq {
				o.yTaken, o.yAt = true, now
			}
		}
	}
	if w.disabled[it.producer] {
		// the session drops what a disabled producer sends: a live message is owed, and the drop
		// of a recovery of the machine's own is reported, its marker followed by the completion
		switch {
		case it.kind == kindLive:
			w.owedSeen++
			s.owed = append(s.owed, &owedItem{s: s, producer: it.producer, gen: it.gen, enq: it.enq, seq: it.seq, byDisable: true})
		case it.kind == kindReplay && it.request < 900000:
			s.dropped[it.request] = true
			w.call(func() { w.f.m.recoveryDiscarded(sid(s.n), it.producer, it.request) })
		case it.kind == kindMarker && it.request < 900000:
			s.dropped[it.request] = true
			w.call(func() { w.f.m.recoveryDiscarded(sid(s.n), it.producer, it.request) })
			w.call(func() { w.f.m.snapshotComplete(sid(s.n), it.producer, it.request, stamp) })
		}
		return
	}
	pf := postedFact{s: s, item: it, taken: stamp, gen: w.f.gen(s.n)}
	switch it.kind {
	case kindAlive:
		pf.held = s.pump != nil
		w.post(pf)
	case kindMarker:
		if it.request >= 900000 {
			// another client's: the actor posts its take as a sample
			pf.held = false
			w.post(pf)
			break
		}
		s.markers[it.request] = true
		w.call(func() { w.f.m.snapshotComplete(sid(s.n), it.producer, it.request, stamp) })
		// the settlement is a separate fact: it comes from the session's ordered worker
		// once the messages taken before the marker have been admitted (see settleMarkers)
		s.unsettled = append(s.unsettled, unsettledMarker{producer: it.producer, request: it.request, need: s.takenN})
	default:
		if s.pump != nil {
			w.settlePump(s)
		}
		s.takenN++
		s.pump = &pf
	}
}

func (w *world) settlePump(s *mSession) {
	pf := *s.pump
	s.pump = nil
	s.settledN++
	if pf.item.kind == kindReplay && w.rnd.Intn(50) == 0 {
		// the actor's queue was full: a replayed message's sample is dropped
		w.note("s%d sample of R%d dropped", s.n, pf.item.seq)
		return
	}
	w.post(pf)
}

func (w *world) post(pf postedFact) {
	for _, o := range pf.s.owed {
		if o.yTaken && o.yAt == pf.taken.mono {
			o.yPosted = true
		}
	}
	w.samples = append(w.samples, pf)
}

func (w *world) prune(s *mSession) {
	horizon := w.mono() - 30*time.Minute
	s.spans = slices.DeleteFunc(s.spans, func(sp span) bool { return sp.to < horizon })
	s.involved = slices.DeleteFunc(s.involved, func(sp span) bool { return sp.to < horizon })
}

// handleSamples has the actor handle the first n samples queued.
func (w *world) handleSamples(n int) {
	for range n {
		pf := w.samples[0]
		w.samples = w.samples[1:]
		w.handleSample(pf)
	}
}

func (w *world) handleSample(pf postedFact) {
	s := pf.s
	it := pf.item
	m := w.f.m
	tr := m.byID[it.producer]
	ms := m.session(sid(s.n))
	current := ms != nil && m.current(ms, pf.gen)
	fresh := m.offsetFresh(tr, m.mono())
	switch it.kind {
	case kindAlive:
		w.call(func() {
			m.sessionAlive(sid(s.n), pf.gen, it.producer, it.gen, m.markOf(it.producer, it.gen, pf.taken), pf.taken, true, pf.held)
		})
	case kindLive:
		w.call(func() {
			m.processed(sid(s.n), pf.gen, it.producer, it.gen, m.markOf(it.producer, it.gen, pf.taken), pf.taken, 0)
		})
	case kindReplay:
		w.call(func() {
			m.processed(sid(s.n), pf.gen, it.producer, it.gen, m.markOf(it.producer, it.gen, pf.taken), pf.taken, it.request)
		})
	case kindMarker:
		// another client's: only its take
		w.call(func() { foreignMarker(m, sid(s.n), pf.taken) })
	}
	if it.kind == kindLive || (it.kind == kindAlive && !pf.held) {
		s.settledTake = max(s.settledTake, pf.taken.mono)
	}
	if it.kind == kindReplay || it.kind == kindMarker || (it.kind == kindAlive && pf.held) || !current || !fresh {
		w.markDue(s)
		return
	}
	// the rule of evidence: late with no replay traffic in its wait; in a clocks run the age is
	// by the producer's clock, its offset from the SDK's measured on its alives
	limit := m.settings.maxInactivity
	age := pf.taken.wall.Sub(it.gen)
	if w.opts.clocks {
		age = tr.producerNow(pf.taken).Sub(it.gen)
	}
	wait := span{from: pf.taken.mono - age, to: pf.taken.mono}
	var replay time.Duration
	for _, sp := range s.spans {
		replay += overlap(sp, wait)
	}
	if age-replay > limit || (age > limit && w.anyDisabledSince(wait.from)) {
		// a disabled producer's replay in the wait is one the session reports nothing of:
		// the machine may judge the delivery genuine, and a recovery of its delay gap after it
		// is its due
		w.lastGenuine[laneKey{sid(s.n), it.producer}] = m.mono()
	}
	if age > limit && replay == 0 && !w.anyDisabledSince(wait.from) && m.catalog.enabled(it.producer) {
		l := ms.lane(it.producer)
		if l != nil && (!l.lateSet || !laneGenuine(l)) {
			w.fail("6 evidence", "s%d took %s%d of %d late by %s with no replay in its wait: no genuine late start (late start %v)",
				s.n, it.kind, it.seq, it.producer, age, l.lateSet)
		}
	}
	w.markDue(s)
}

// markDue makes owed messages due whose telling delivery has been handled, with
// everything taken before it.
func (w *world) markDue(s *mSession) {
	for _, o := range s.owed {
		if !o.due && o.yTaken && s.settledTake >= o.yAt {
			o.due, o.dueAt = true, w.step
		}
	}
}

// ---- what must hold

// checkOwed: every live message a queue dropped is covered by a completed recovery, or a
// start the machine keeps for its lane is at or before it, once it is due. A completed
// recovery leaves out what lay before the window's start as it was asked for, and, for a gap
// older than the window, what lay in the edge margin after it (seeCompletions): the API holds
// nothing of the first, and the second is the documented cost of such a gap.
func (w *world) checkOwed() {
	m := w.f.m
	for _, s := range w.sess {
		ms := m.session(sid(s.n))
		for _, o := range s.owed {
			if !o.due || (!o.byDisable && w.anyDisabledSince(o.enq)) {
				continue
			}
			l := ms.lane(o.producer)
			tr := m.byID[o.producer]
			switch {
			case !l.start().After(o.gen):
			case l.gap != nil && !l.gap.from.After(o.gen):
			case tr.gap != nil && !tr.gap.from.After(o.gen):
			case w.disabled[o.producer] && l.disabledSet && !l.disabledFrom.After(o.gen):
				// a disabled start covers only while the producer is disabled: its enable is a gap
			default:
				w.fail("1 owed or covered", "s%d lost L%d of %d (generated %s, due since step %d): no start of its lane is at or before it (start %s, late %v)",
					s.n, o.seq, o.producer, fmtTime(o.gen), o.dueAt, fmtTime(l.start()), l.lateSet)
			}
		}
	}
}

// checkLanes: starts only move earlier, a late start goes only into a gap or ends with a
// spell that was not genuine, genuine is sticky, and the state is bounded.
func (w *world) checkLanes() {
	m := w.f.m
	for _, s := range m.sessions {
		if n := sessionStateSize(s); n > 64 {
			w.fail("7 bounded", "session %s keeps %d entries", s.id, n)
		}
		for _, l := range s.lanes {
			k := laneKey{s.id, l.producer}
			prev, had := w.prevLanes[k]
			now := laneSnap{lateSet: l.lateSet, lateFrom: l.lateFrom, genuine: laneGenuine(l)}
			w.prevLanes[k] = now
			if !had || !prev.lateSet || m.closing {
				continue
			}
			intoGap := l.gap != nil && !l.gap.from.After(prev.lateFrom)
			// the late start went into a gap that recovers what lateness may have dropped from no
			// later than it (an enable takes a genuine one into the disabled period's gap): a lane
			// late again since has a new late start, of a new spell, which may lie later and is
			// genuine or not by that spell alone
			intoLateGap := intoGap && l.gap.fromLate && !l.gap.lateFrom.After(prev.lateFrom)
			switch {
			case now.lateSet && now.lateFrom.After(prev.lateFrom) && !intoLateGap:
				w.fail("4 starts only earlier", "lane %d of %s: the late start moved later, %s to %s", l.producer, s.id, fmtTime(prev.lateFrom), fmtTime(now.lateFrom))
			case !now.lateSet && !intoGap && prev.genuine:
				w.fail("4 starts only earlier", "lane %d of %s: a genuine late start from %s went into no gap", l.producer, s.id, fmtTime(prev.lateFrom))
			case now.lateSet && prev.genuine && !now.genuine && !intoLateGap:
				w.fail("5 genuine sticky", "lane %d of %s: genuine cleared with the start kept", l.producer, s.id)
			}
		}
	}
}

// checkAfterTick: a producer that is up has no lane with a late start or a gap. Not one
// disabled since its status last changed: the machine tells no status of a disabled
// producer, and one enabled again keeps the status it had until its recovery completes.
func (w *world) checkAfterTick() {
	m := w.f.m
	for _, p := range []int{pre, live} {
		if n := len(w.f.statusesOf(p)); n != w.statusCount[p] {
			w.statusCount[p], w.statusAt[p] = n, w.mono()
		}
		if w.f.isDown(p) || !m.catalog.enabled(p) || w.disabledSince(p, w.statusAt[p]) {
			continue
		}
		for _, s := range m.sessions {
			if l := s.lane(p); l != nil && (l.lateSet || (l.gap != nil && !l.gap.pendingReset)) {
				w.fail("3 up means nothing owed", "producer %d is up with session %s's lane late from %v or a gap %v", p, s.id, l.lateSet, l.gap != nil)
			}
		}
	}
}

// checkLiveness, at the calm end: every producer up, nothing kept, and no more than one
// recovery of a lane's delay gap after the lane's last genuine lateness.
func (w *world) checkLiveness() {
	m := w.f.m
	for _, p := range []int{pre, live} {
		if w.f.isDown(p) {
			w.fail("10 liveness", "liveness: producer %d is still down after the calm end (%s)", p, w.f.lastStatus(p).cause)
		}
		for _, s := range m.sessions {
			if l := s.lane(p); l != nil && (l.lateSet || l.gap != nil) {
				w.fail("10 liveness", "liveness: session %s's lane of %d keeps a late start %v or a gap %v", s.id, p, l.lateSet, l.gap != nil)
			}
		}
		for _, s := range w.sess {
			k := laneKey{sid(s.n), p}
			after := 0
			for _, at := range w.calmDelay[k] {
				if at > w.lastGenuine[k] {
					after++
				}
			}
			if after > 1 {
				w.fail("11 no loop", "loop: %d recoveries of delay gaps of session %d's lane of %d in the calm end after its last genuine lateness", after, s.n, p)
			}
		}
	}
}

// shutdown closes the feed with the samples still queued: the resume point published is at
// or before every message lost that the machine was told of.
func (w *world) shutdown() {
	w.note("shutdown with %d samples queued", len(w.samples))
	m := w.f.m
	m.beginClosing()
	// as the actor closes: the samples it holds, and the sessions' closures among the last
	// essential facts
	// a third of the shutdowns queue every closure, a third none (every session survives to its
	// samples), a third a random part of them
	closing := make([]closingFact, 0, len(w.sess))
	variant := w.rnd.Intn(3)
	for _, s := range w.sess {
		if variant == 1 || variant == 2 && w.rnd.Intn(2) == 0 {
			continue
		}
		closing = append(closing, closingFact{sid(s.n), func() { m.sessionClosed(sid(s.n)) }})
	}
	closeWithSamplesQueued(m, w.queuedFacts(), closing)
	w.samples = nil
	m.close()
	m.publishResumePoints()
	for _, s := range w.sess {
		for _, o := range s.owed {
			// one due before is rule 1's; this is about what the samples queued tell, and about
			// what the sessions dropped for a disabled producer, whatever the machine had read
			if !o.byDisable && (w.anyDisabledSince(o.enq) || o.due || !o.yPosted) {
				continue
			}
			point, ok := w.f.out.lastPoint(o.producer)
			// a start before the producer's recovery window is asked from the window's start and a
			// margin (pointInWindow, as a request clamps it): a loss between the two is skipped by
			// the running machine as well, and the point is no later than that
			limit := o.gen
			if tr := w.f.m.byID[o.producer]; tr != nil {
				if low, found := w.f.m.windowLow(tr); found {
					limit = laterOf(limit, low.Add(edgeMargin(tr)))
				}
			}
			if ok && point.After(limit) {
				w.fail("2 resume point", "shutdown: the resume point of %d, %s, is past L%d lost by session %d (generated %s)",
					o.producer, fmtTime(point), o.seq, s.n, fmtTime(o.gen))
			}
		}
	}
}

// queuedFacts are the samples the actor holds as it closes, as facts.
func (w *world) queuedFacts() []fact {
	var out []fact
	for _, pf := range w.samples {
		switch pf.item.kind {
		case kindAlive:
			out = append(out, factSessionAlive{session: sid(pf.s.n), producer: pf.item.producer, generatedAt: pf.item.gen, taken: pf.taken, gen: pf.gen, subscribed: true, held: pf.held})
		case kindLive:
			out = append(out, factProcessed{session: sid(pf.s.n), producer: pf.item.producer, generatedAt: pf.item.gen, taken: pf.taken, gen: pf.gen})
		case kindReplay:
			out = append(out, factProcessed{session: sid(pf.s.n), producer: pf.item.producer, generatedAt: pf.item.gen, taken: pf.taken, gen: pf.gen, requestID: pf.item.request})
		case kindMarker:
			out = append(out, factForeignMarker{session: sid(pf.s.n), taken: pf.taken})
		}
	}
	return out
}
