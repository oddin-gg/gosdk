package recovery

import (
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/types"
)

// A fact is what the rest of the feed tells the recovery actor: something that
// happened, handled by the actor's goroutine in the order the queues give. The
// essential facts are never dropped, since losing one leaves the state wrong
// for good; the samples are many, each worth little, and a full queue drops one.

// fact is the marker of everything the actor's queues carry.
type fact interface{ isFact() }

// ---- essential facts

// factOpened is a session of the client registered, its queue not bound yet. at
// is the reading of the clock taken before the queue is bound, and registered the
// reading of the enabled state of each producer of its interest taken with it, before
// the session's consumer could drop a delivery of a disabled producer.
type factOpened struct {
	session    uuid.UUID
	interest   types.MessageInterest
	at         Stamp
	registered map[int]enableReading
	// events are the events a session of the specified-events interest is bound to.
	events map[types.URN]struct{}
}

// factClosed is a session of the client gone.
type factClosed struct{ session uuid.UUID }

// factStart is the feed opening: the sessions registered so far miss everything
// before now.
type factStart struct{}

// factAlives is the alives of one producer that arrived with no essential fact other
// than an alive posted between them: the machine is given what it needs of them. An
// alive that arrives after another essential fact is in a fact of its own, so no
// alive is handled before an essential fact posted before it.
type factAlives struct {
	producer int
	slot     aliveSlot
	// after is the number of essential facts that are not alives posted before this
	// fact; taken says the actor has taken it, so nothing joins it. Guarded by the
	// actor's essentialMu.
	after uint64
	taken bool
}

// factSnapshotComplete is a snapshot_complete a session took.
// factForeignMarker is a snapshot_complete a session took of a request this feed did not
// ask for: no completion, only a take that may end a replayed message's time.
type factForeignMarker struct {
	session uuid.UUID
	taken   Stamp
}

type factSnapshotComplete struct {
	session   uuid.UUID
	producer  int
	requestID int
	// taken is when the session took the marker: its replay ended then, whenever
	// the actor handles the fact.
	taken Stamp
}

// factMarkerSettled is a session having settled through the snapshot_complete of a request:
// every message it handed to its subscription before the marker is admitted to the
// subscription's buffer. The receipt of the marker is factSnapshotComplete.
type factMarkerSettled struct {
	session   uuid.UUID
	producer  int
	requestID int
}

// factSync is a caller waiting for the actor to reach it: every essential fact posted
// before it has been handled, and the ends of recoveries those told, when it is.
type factSync struct {
	done chan struct{}
}

// factDiscarded is a session dropping, for a producer the client has disabled, a message of
// a recovery, or its snapshot_complete: what the recovery sent did not reach the client.
type factDiscarded struct {
	session   uuid.UUID
	producer  int
	requestID int
}

// factChannelLost is a session's channel lost, and the queue it held with it. gen
// is the generation of that queue: the consumer's own count of the channels it
// bound, which each delivery carries.
type factChannelLost struct {
	session uuid.UUID
	gen     uint64
}

// factChannelReopened is a session's queue bound: after its first open, and after a
// loss. gen is the generation of the queue bound.
type factChannelReopened struct {
	session uuid.UUID
	gen     uint64
}

// factResetDone is the end of a reset of a session's channel: replaced says the
// channel was closed and a new one is bound, and not when there was no channel to
// close.
type factResetDone struct {
	session  uuid.UUID
	number   uint64
	replaced bool
	// ended is the generation of the queue the reset closed and gen that of the
	// queue bound now: one more when replaced, the same when it was not.
	ended, gen uint64
}

// factAnswered is a REST worker's answer to a request: err is nil when the API
// accepted it. at is when it arrived.
type factAnswered struct {
	at        Stamp
	requestID int
	err       error
}

// factRewind is the client setting the producer's recovery start after the feed
// opened; the zero time does nothing. Before the feed starts it is the seed. at is the
// reading of the clock the setter's goroutine took as it told the start, before the
// actor read anything for it.
type factRewind struct {
	producer int
	to       time.Time
	at       Stamp
}

// ---- commands

// recoverEventCommand is the client asking for one event's messages again; the
// actor answers on reply.
type recoverEventCommand struct {
	producerID int
	eventID    types.URN
	stateful   bool
	reply      chan recoverEventReply
}

// recoverEventReply is the answer to a recoverEventCommand: the handle of the
// event recovery, or why it was refused.
type recoverEventReply struct {
	handle *Handle
	err    error
}

// ---- samples

// factProcessed is a message of the client a session finished: handed over, and
// its delivery settled.
type factProcessed struct {
	session     uuid.UUID
	producer    int
	generatedAt time.Time
	taken       Stamp
	// gen is the generation of the queue the message was taken from.
	gen       uint64
	requestID int
}

// factSessionAlive is an alive a session of the client finished.
type factSessionAlive struct {
	session     uuid.UUID
	producer    int
	generatedAt time.Time
	taken       Stamp
	// gen is the generation of the queue the alive was taken from.
	gen        uint64
	subscribed bool
	// held says a message of the session handed to the client had not settled
	// when the alive was finished: the alive counts as heard, but it does not
	// move the session's checkpoint past that message.
	held bool
}

// ---- the clock

// factTick is the actor's own look at the clock.
type factTick struct{}

func (factOpened) isFact()           {}
func (factClosed) isFact()           {}
func (factForeignMarker) isFact()    {}
func (factStart) isFact()            {}
func (factAlives) isFact()           {}
func (factSnapshotComplete) isFact() {}
func (factMarkerSettled) isFact()    {}
func (factSync) isFact()             {}
func (factChannelLost) isFact()      {}
func (factDiscarded) isFact()        {}
func (factChannelReopened) isFact()  {}
func (factResetDone) isFact()        {}
func (factAnswered) isFact()         {}
func (factRewind) isFact()           {}
func (*recoverEventCommand) isFact() {}
func (factProcessed) isFact()        {}
func (factSessionAlive) isFact()     {}
func (factTick) isFact()             {}

// aliveSeen is an alive of a producer's alive channel, as the slot keeps it.
type aliveSeen struct {
	generatedAt time.Time
	received    Stamp
	subscribed  bool
	// epoch is the producer's enable epoch when the alive was received.
	epoch uint64
	// clockOnly says the session received it while the client had the producer disabled,
	// and dropped its delivery: it tells the producer's clock alone (machine.offsetSeen).
	clockOnly bool
}

// aliveSlot is the alives of a fact not taken yet: the alives of a producer come
// every few seconds, but a stalled actor must not hold them one by one. It
// keeps what the machine needs of them: the last subscribed one before the first
// unsubscribed one, where a gap starts; that first unsubscribed one, which opens
// the gap; and the latest. It keeps the clock each alive shows too, the last
// maxRecentOffsets of them: the producer's now a point is placed at reads every alive
// of the last minute (track.pointNow), and one stamped ahead must not stand alone
// there because the alives before it were joined to it. An alive that tells its clock
// alone (clockOnly) is among those clocks and nothing else: it takes no place among the
// alives the machine is given.
type aliveSlot struct {
	latest                       aliveSeen
	lastSubscribedBeforeFirstOff *aliveSeen
	firstUnsubscribed            *aliveSeen
	afterUnsubscribed            bool
	clocks                       []aliveSeen
	// counted says an alive that is not clockOnly joined it: latest is one.
	counted bool
}

// add joins an alive to the slot.
func (s *aliveSlot) add(alive aliveSeen) {
	s.clocks = append(s.clocks, alive)
	if len(s.clocks) > maxRecentOffsets {
		s.clocks = slices.Delete(s.clocks, 0, len(s.clocks)-maxRecentOffsets)
	}
	if alive.clockOnly {
		return
	}
	switch {
	case s.firstUnsubscribed != nil:
		s.afterUnsubscribed = true
	case alive.subscribed:
		s.lastSubscribedBeforeFirstOff = &alive
	default:
		s.firstUnsubscribed = &alive
	}
	s.latest = alive
	s.counted = true
}

// inOrder is what the machine is given, in the order the alives came: nothing when every
// alive of the slot tells its clock alone.
func (s *aliveSlot) inOrder() []aliveSeen {
	if !s.counted {
		return nil
	}
	if s.firstUnsubscribed == nil {
		return []aliveSeen{s.latest}
	}
	out := make([]aliveSeen, 0, 3)
	if s.lastSubscribedBeforeFirstOff != nil {
		out = append(out, *s.lastSubscribedBeforeFirstOff)
	}
	out = append(out, *s.firstUnsubscribed)
	if s.afterUnsubscribed {
		out = append(out, s.latest)
	}
	return out
}
