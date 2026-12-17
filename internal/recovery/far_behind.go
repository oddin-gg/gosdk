package recovery

import (
	"sync"
	"time"
)

// An alive stamped more than farBehind behind the SDK's clock is no clock sample
// (clockSample): a bad value, as one at the epoch is. But judged by the SDK's clock alone,
// an SDK whose clock is more than a day ahead of a producer's, from the start or after a step
// of it, would refuse every alive of the producer, and the producer would never come up. So
// the alive channel judges such a stamp against the producer's clock too, as its alives showed
// it, and takes a run of them that moves on with the time for that clock.

const (
	// farRun is how many alives of a producer in a row, each more than farBehind behind the
	// SDK's clock and the producer's, make a clock all the same: the last of them is one.
	farRun = 3
	// farRunJitter is how far the time between the stamps of two alives of a run may differ
	// from the time between their receipts: the jitter of two deliveries.
	farRunJitter = 5 * time.Second
	// farClocksKept is the most producers the alive channel follows at once, so that a flood
	// of producer ids does not fill the heap; a producer beyond them is judged by
	// clockSample alone.
	farClocksKept = 64
)

// farClocks is what the alive channel knows of each producer's clock (farClock), for at most
// farClocksKept producers. The zero value is ready; safe for concurrent use.
type farClocks struct {
	mu     sync.Mutex
	clocks map[int]farClock
}

// farClock is a producer's clock as the alive channel knows it: the offset of the last alive
// taken for its clock, when there is one; and the last alive more than farBehind behind both,
// with how many alives in a row ended with it that moved on with the time.
type farClock struct {
	offset    clockOffset
	hasOffset bool
	// recent is the offsets of the alives taken for the clock in the last offsetWindow, with
	// their receipts: what a sample's take reads (offsetBefore).
	recent []measuredOffset

	runAt   time.Time
	runMono time.Duration
	run     int
}

// clock reports whether an alive of the producer generated at generatedAt and received at
// received shows the producer's clock: a clockSample; or a stamp more than farBehind behind
// the SDK's clock that is no more than that behind the producer's clock as the last alive
// taken showed it, moved by any step of the SDK's clock since (clockOffset.producerNow); or
// the farRun-th of alives in a row more than farBehind behind both, each stamped later than
// the one before by the time between their receipts, within farRunJitter. A bad value stays
// put or jumps; a clock moves on with the time. So a producer whose clock is more than a day
// behind the SDK's from the start is not refused for good: from the third alive of the run on
// its alives are a time. A far stamp on its own, or a few that do not move on with the time,
// are refused. A clock that runs more than a day behind the SDK's is taken as the producer's.
func (c *farClocks) clock(producerID int, generatedAt time.Time, received Stamp) bool {
	if !validStamp(generatedAt) {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	known, ok := c.clocks[producerID]
	if !ok && len(c.clocks) >= farClocksKept {
		return clockSample(generatedAt, received)
	}
	if c.clocks == nil {
		c.clocks = make(map[int]farClock)
	}
	if clockSample(generatedAt, received) ||
		(known.hasOffset && known.offset.producerNow(received).Sub(generatedAt) <= farBehind) {
		c.clocks[producerID] = farClock{offset: measureOffset(generatedAt, received), hasOffset: true,
			recent: recentOffsets(known.recent, measureOffset(generatedAt, received), received.mono)}
		return true
	}
	run := 1
	if known.run > 0 && generatedAt.After(known.runAt) {
		drift := generatedAt.Sub(known.runAt) - (received.mono - known.runMono)
		if drift >= -farRunJitter && drift <= farRunJitter {
			run = known.run + 1
		}
	}
	if run >= farRun {
		c.clocks[producerID] = farClock{offset: measureOffset(generatedAt, received), hasOffset: true,
			recent: recentOffsets(nil, measureOffset(generatedAt, received), received.mono)}
		return true
	}
	known.runAt, known.runMono, known.run = generatedAt, received.mono, run
	c.clocks[producerID] = known
	return false
}

// offsetBefore is the offset of the producer's last alive taken for its clock that was received
// at or before the reading, within offsetWindow of it: what the alive channel knew of the
// producer's clock when a session took a sample. A later alive, a delayed one, cannot change it.
// Not known when there was none.
func (c *farClocks) offsetBefore(producerID int, reading Stamp) (clockOffset, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	recent := c.clocks[producerID].recent
	for i := len(recent) - 1; i >= 0; i-- {
		if o := recent[i]; o.at <= reading.mono && reading.mono-o.at <= offsetWindow {
			return o.offset, true
		}
	}
	return clockOffset{}, false
}
