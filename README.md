Oddin.gg Golang SDK
-------------------

Go SDK for Oddin.gg's REST API and streaming odds feed.

### Installing

```shell
go get github.com/oddin-gg/gosdk
```

Requires Go 1.26+.

### Quickstart

```go
package main

import (
    "context"
    "log"
    "log/slog"
    "os"
    "os/signal"
    "syscall"
    "time"

    "github.com/oddin-gg/gosdk"
    "github.com/oddin-gg/gosdk/types"
)

func main() {
    cfg := gosdk.NewConfig(os.Getenv("TOKEN"), types.IntegrationEnvironment,
        gosdk.WithLogger(slog.Default()),
        gosdk.WithDefaultLocale(types.EnLocale),
    )

    bootCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
    defer cancel()

    client, err := gosdk.New(bootCtx, cfg)
    if err != nil {
        log.Fatalf("gosdk.New: %v", err)
    }
    defer func() {
        ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
        defer cancel()
        _ = client.Close(ctx)
    }()

    // Subscribe's ctx bounds SETUP only (lazy-connect dial, queue
    // topology) — bound it; it does not govern the subscription's
    // lifetime.
    subCtx, cancelSub := context.WithTimeout(context.Background(), 30*time.Second)
    sub, err := client.Subscribe(subCtx,
        gosdk.WithMessageInterest(types.AllMessageInterest),
    )
    cancelSub()
    if err != nil {
        log.Fatalf("subscribe: %v", err)
    }

    consumed := make(chan struct{})
    go func() {
        defer close(consumed)
        // types.SessionMessage is a tagged union — exactly one variant
        // field is non-nil per parsed message.
        for msg := range sub.Messages() {
            switch {
            case msg.OddsChange != nil:
                log.Printf("odds change: %d markets", len(msg.OddsChange.Markets()))
            case msg.BetSettlement != nil:
                log.Printf("bet settlement: %d markets", len(msg.BetSettlement.Markets()))
            }
        }
    }()

    sigCh := make(chan os.Signal, 1)
    signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
    <-sigCh

    // Shut down with client.Close: it freezes the resume point before it
    // closes the subscriptions. Do not close the subscriptions one by one
    // first (see Lifecycle). What the subscription admitted stays readable
    // after Close, so wait (bounded) for the consumer above to read it:
    // its Messages() channel closes once the buffer is empty.
    closeCtx, cancelClose := context.WithTimeout(context.Background(), 10*time.Second)
    _ = client.Close(closeCtx)
    cancelClose()
    select {
    case <-consumed:
    case <-time.After(10 * time.Second):
    }
}
```

### Configuration

`gosdk.NewConfig` takes the access token, an `Environment`, and any
number of functional options. Common options:

```go
gosdk.NewConfig(token, types.IntegrationEnvironment,
    gosdk.WithRegion(types.RegionDefault),
    gosdk.WithNodeID(1),
    gosdk.WithDefaultLocale(types.EnLocale),
    gosdk.WithPreloadLocales(types.EnLocale, types.RuLocale),
    gosdk.WithMaxInactivity(20*time.Second),
    gosdk.WithMaxRecoveryExecution(6*time.Hour),
    gosdk.WithStaleMessageLimit(2*time.Minute),
    gosdk.WithStaleMessageWindow(time.Minute),
    gosdk.WithShutdownTimeout(5*time.Second),
    gosdk.WithLogger(slog.Default()),
    gosdk.WithAPICallLogging(gosdk.APILogMetadata),
)
```

The full option list is in [config.go](config.go).

### Lifecycle

- `gosdk.New(ctx, cfg)` validates credentials with a bookmaker-details
  probe and sets up the API + cache + producer layer. **Does not** open
  AMQP.
- `client.Connect(ctx)` opens AMQP eagerly (optional).
- `client.Subscribe(ctx, opts...)` returns a `*Subscription`. First
  call lazy-connects if `Connect` wasn't called.
- `client.Close(ctx)` is idempotent. The supplied ctx caps how long the
  caller waits; the shutdown work itself is bounded by
  `WithShutdownTimeout` (default 5s). To keep the resume point safe, shut
  down with `client.Close(ctx)`: it freezes the point before it closes the
  subscriptions, and from then on the point only moves back, so it does not
  depend on the order the subscriptions close in. It aborts the
  subscriptions without draining them; what they admitted stays readable in
  `Messages()`, so keep reading until the channel closes (a bounded wait for
  your consumer goroutine after `Close`, as in the example above). What a
  subscription admitted and you did not read before the process ended is
  lost, and the point does not cover it. During `Close`, an event recovery
  still in flight when the feed closes (its API call in flight, accepted and
  waiting for its `snapshot_complete`, or waiting for a channel) ends Failed
  with an error matching `ErrAlreadyClosed`, and its REST request is
  cancelled; a marker and settlement already queued before the close are
  handled first and can still complete it, but only within the shutdown
  budget (two seconds after the last queued fact handled, at most until the
  `WithShutdownTimeout` deadline) — a settlement not reached in that budget
  ends Failed with `ErrAlreadyClosed`. A
  `RecoverEventOdds`/`RecoverEventStateful` call not yet accepted, or still
  queued when the recovery actor stops, returns a nil handle and an error
  matching `ErrAlreadyClosed`; a call the actor takes between the start of
  `Close` and its stop still gets a handle, and that recovery ends as one in
  flight. One already completed stays completed.
- Do not close the subscriptions one by one before `client.Close`. A
  subscription closed that way leaves the resume point's minimum, so one that
  is behind at its close (an open gap after a lost queue or a reset, a lagging
  checkpoint, a drain that timed out) can move `TimestampForRecovery` forward,
  and a restart from it skips what that subscription still missed. A
  subscription closed while the client runs also stops counting for the
  point, and the SDK no longer recovers for it. Closing one is for a
  subscription you no longer need while the client goes on; it is not a
  step of the shutdown. If you still want a drain of a subscription before
  exit (`sub.Close` returns once your consumer has read everything it
  admitted), the trade-off is that point: a point read after it can be ahead
  of what that subscription missed, and a point you took before it is no safe
  substitute either, because a gap that opens later (a queue lost while the
  drain runs) can still move the point back past it. Track your own
  processing checkpoint if you need that guarantee.

### Catalog API

Entity types are pure-data value structs — methods are pure field
reads, no errors. (Three exceptions remain interfaces:
`types.Producer`, whose accessors read the producer's LIVE state —
enabled/flagged-down/timestamps track the catalog as it changes;
`types.BookmakerDetail`; and `types.FixtureChange`, a legacy
immutable interface whose accessors return fixed values — despite the
"live manager-owned state" framing in older docs. Note `types.FixtureChange`
is a plain entity interface and is NOT the feed message payload; the
`fixture_change` feed message is `types.FixtureChangeMessage`.)

```go
match, err := client.Match(ctx, eventURN)
log.Println(match.Name(types.EnLocale))    // localized name
log.Println(match.Tournament.Name(types.EnLocale))
if match.HomeCompetitor != nil {
    log.Println(match.HomeCompetitor.Name(types.EnLocale))
}
log.Println(match.Status.Status)                // EventStatus
```

Catalog methods (singular and plural; locales are variadic — first
locale is primary, additional locales preload the cache):

```go
sport, _    := client.Sport(ctx, sportURN, types.EnLocale, types.RuLocale)
sports, _   := client.Sports(ctx, types.EnLocale)
match, _    := client.Match(ctx, eventURN)
player, _   := client.Player(ctx, playerURN)
desc, _     := client.MarketDescription(ctx, marketID, variant, types.EnLocale)
voids, _    := client.MarketVoidReasons(ctx)
heroes, _   := client.Heroes(ctx)        // Dota 2 hero catalog, cached, refreshed at most hourly
pudge, _    := client.Hero(ctx, "pudge") // by specifier key; nil when unknown
status, _   := client.Replay().Status(ctx)  // replay-engine state

// Cache invalidation (no ctx — pure state):
client.ClearMatch(eventURN)
client.ClearPlayer(playerURN)
client.ClearSport(sportURN)
client.ClearMarketVoidReasons()

// Polling fallback for lossy event channels:
status, ok := client.ProducerStatus(producerID)  // current state, even if event missed
state := client.ConnectionState()                 // Connected / Closed / etc.
```

### Per-message locale lookups

Markets and outcomes carry per-locale name maps populated for every
locale in `WithPreloadLocales(...)`. Reading a name back off a decoded
message is an O(1) map lookup and does no I/O:

```go
cfg := gosdk.NewConfig(token, env,
    gosdk.WithPreloadLocales(types.EnLocale, types.RuLocale))

for msg := range sub.Messages() {
    if msg.OddsChange != nil {
        for _, m := range msg.OddsChange.Markets() {
            log.Println(m.Name(types.EnLocale).ValueOr(""))  // O(1) cached
            log.Println(m.Name(types.RuLocale).ValueOr(""))  // O(1) cached
            // m.Name(types.DeLocale) → None (not preloaded)
        }
    }
}
```

Filling those maps is the part that costs: at message-construction time
the SDK looks the market up in the description cache — once per market
for English, twice per market for every other configured locale, since
the outcome lookup also asks for the English catalog label that the
home/away substitution keys on — then reads a name off the cached entry
for the market and for each outcome, and does I/O when the cache is cold
(an unseen market, variant or player). A consumer that takes its names
from the catalog API (`Client.MarketDescription`) can skip the work:

```go
cfg := gosdk.NewConfig(token, env,
    gosdk.WithMessageNameResolution(false))
// m.Name(locale) / o.Name(locale) → None for every locale.
// Ids, specifiers, odds, status and settlement results are unaffected.
```

Only **market and outcome** names are affected. Event, tournament, sport
and competitor names travel on the same message, come from their own
caches, and resolve either way.

Note that the catalog API is **not a drop-in replacement** for the message
names. The message names are *composed*: `{specifier}` placeholders in the
catalog template are filled from the market's specifiers, a home/away
specifier value and the home/away placeholder outcomes are replaced with
the event's localized competitor names, and player-props entities resolve
to player names. `Client.MarketDescription` returns the raw template with
none of that applied. Opt out only when you
need no market/outcome display names at all, or are prepared to compose
them yourself. The SDK logs one Info line at `Client.New` when the option
is off, so an unexpected `None` later has a findable cause.

### Match roster profiles

Every competitor carries its roster as `Competitor.PlayerIDs`. By default
the competitors of every match snapshot also resolve each player's
profile into `Competitor.Players`: one request per uncached player profile
and locale, on the message-delivery path, and one failed player request
fails the whole match build. The competitor's own profile is fetched
either way. A consumer that does not read `Players` there can skip the
work:

```go
cfg := gosdk.NewConfig(token, env,
    gosdk.WithMatchRosterProfiles(false))
// match.Competitors[i].Players is empty; PlayerIDs is set.
player, err := client.Player(ctx, playerURN) // cached, on demand
```

`Client.Competitor` always resolves the profiles;
`Client.CompetitorWithoutPlayerProfiles` never does. The SDK logs one Info
line at `Client.New` when the option is off.

### Match fixture

The match snapshot delivered with a feed message also carries the match's
fixture (`Match.Fixture`): one `/fixture` request per cold match, on the
message-delivery path. The first recovery after start touches thousands of
matches, so these requests add up next to the `/summary` ones. A consumer
that does not read `Match.Fixture` there can skip them:

```go
cfg := gosdk.NewConfig(token, env,
    gosdk.WithMatchFixture(false))
// The match of a feed message has the zero Match.Fixture.
m, err := client.Match(ctx, matchURN) // m.Fixture is resolved as before
```

`Client.Match`, `Client.LiveMatches`, `Client.MatchesFor`,
`Client.ListMatches` and `Replay.List` (every client getter) always resolve
the fixture. The SDK logs one Info line
at `Client.New` when the option is off.

### When the REST API is down

Building the event of a feed message may need the REST API (a match, its
tournament, competitors and fixture that are not cached yet). That happens on
the session goroutine, so a message never waits for the API longer than **2 s
in total**: the whole build, including market and outcome name resolution,
waits under that one timeout. When it runs out the message is delivered with
what the caches have, a nil event or nameless markets. The public entity reads
(`Client.Match`, ...) are not affected; they wait for the API and retry.

**The requests keep going.** A load a message started is shared with everyone
who needs the same entity and runs with the getters' retries and timeouts,
detached from the message that started it. A message stops waiting for it
after its own 2 s, or sooner (see below), but the load carries on and fills
the cache, so later messages and getters find the entity there. A load that
has already run longer than the message timeout is not waited for at all:
when one endpoint hangs while others answer, each message that needs it waits
at most one timeout counted from the start of that load, not one timeout of
its own.

**One breaker per endpoint.** The client keeps a breaker for each kind of
resource the message path loads: match summary, fixture, competitor profile,
player profile, tournament info, market descriptions, variant descriptions and
the static descriptions (sports, match status, void reasons). A breaker opens
for 10 seconds when the API gives no answer: a transport error, a timeout after
the request was sent, a response body that the transport cut off, a 429 (a
rate limit refuses to answer for the whole client), or a message that waited
its whole 2 s on that endpoint (the endpoint the message was waiting on, not
the others). An answer is about one resource, so only a missing answer closes
the endpoint: a response that arrived complete never opens it, whatever it says
(a 500, 502, 503 or 504, a `SERVICE_UNAVAILABLE` envelope, a body that cannot be
decoded, a response about another resource, a 404 for an event that is not in
the API yet, any other 4xx). Nor does a cancelled context or a closed client. A
healthy answer closes the breaker of its own endpoint at once; healthy answers
of other endpoints do not. Otherwise it closes after the 10 seconds, and the
next message that needs the endpoint starts the load that tells whether it is
back. Only the message path looks at the breakers; getters never do (their
answers still feed them).

The price of this rule is an outage that answers fast. When the API, or a
gateway in front of it, returns a complete 502 or 503 to every request, no
breaker opens. Each key that a message needs and that has not failed in the
last 10 seconds then starts its own load, and the load makes up to 3 attempts:
N new keys give about 3N requests to an API that is already failing, and each
such message waits for one round trip before it goes on without the data. An
outage that gives no answer at all (timeouts, refused connections) still opens
the breaker.

**One failing key is remembered, not the whole client.** When the request of
one key (one match, one player, ...) is answered with an error (any of the
answers listed above except a 404), a message does not ask for that key again
for 10 seconds, and a message that waits on the
load stops waiting at the first failed attempt instead of sitting through its
retries. The load goes on retrying in the background and fills the cache if it
succeeds; getters are never held back by it, and a successful load forgets the
key. The other keys of the client, and the other messages of that match, are
not affected.

**A 429 is retried after the time the API names.** A rate-limited request is
retried (for every call, since the API did not do what it was asked), at most 3
attempts in all, after the exponential backoff of half a second, growing by half each time up
to five seconds, with some jitter. The API sends `Retry-After` as the Unix time in seconds at which the
request may be repeated, and `0` when it is allowed. The SDK reads three forms:
a number up to one year (31 536 000) is seconds to wait; a larger number is a
Unix time in seconds and the wait is the time until it; an HTTP date is the time
until it. A time in the past, or `0`, adds no wait, and a value that is
negative, overflows or is not a number or a date is ignored: the backoff alone
decides. The wait is taken only when it is longer than the backoff, and never
when it is longer than the time the call has left, which is its context's
deadline or 15 minutes, whichever is earlier: the call then fails at once with
the 429 as the cause, as it does when the attempts run out. A client clock that
is wrong is bounded the same way: ahead, the time looks past and the backoff
decides; behind, the wait looks long and the call fails. Every 429 counts
against the endpoint's breaker as above, once per attempt; a long wait does not
change that: the breaker closes by itself after its 10 seconds, also while a call is still
waiting for a longer time. A recovery request (snapshot or event) waits for a
`Retry-After` like any call, but only as long as the recovery wants the answer:
when the recovery gives the request up (a lost channel or connection, its own
deadline, the close, the next request for the producer) the request's context is
cancelled, the wait ends and the request is not sent again.

While the breaker of an endpoint is open the message path asks the caches
only for what that endpoint serves. A message that is waiting on a load from
it when the breaker opens stops waiting at once. An event that is fully cached
is delivered with its event; any other event, and any market or outcome name
that is not cached, comes without (a player-props market whose player lookup
was skipped or timed out has no name, not the raw player id). Cached market
catalog rows are served, stale ones included.

**A stale catalog is served while it refreshes.** When the market catalog of
a locale has passed its 12 hour age, a message reads the old rows at once and
the refresh runs in the background (without it, or after a clear, a message
waits at most its 2 s for the first download). Renamed markets appear one
download later. Public reads keep waiting for the refresh.

**A healthy but slow API.** A cold event build is several sequential requests
(the summary, the tournament, each competitor, the fixture, and the market
catalog for every locale). With requests slower than roughly 250 ms the first
messages of a new match may therefore come without the event; the loads go
on, and the later messages of that match carry it with no extra wait. Add
`WithPreloadLocales(...)` so the market catalog is loaded up front and does not
take part in that build.

### Delivery guarantees

The SDK consumes with manual acknowledgement and acks a delivery when its
decoded message has been placed into the subscription's `Messages()`
buffer (`WithSubscriptionBuffer`, default 256). Broker prefetch
(`WithAMQPPrefetch`, default 1000) therefore bounds what a slow consumer
can hold unacked in process — not queue depth: a consumer that stops
reading leaves its exclusive queue accumulating on the broker for as long
as the subscription stays open, so close a subscription you cannot drain
rather than stalling it (it then stops counting for the resume point; see Lifecycle).
The queue of a subscription whose setup failed or
was cancelled after the declare is removed by the broker once it stayed
unused for 10 minutes (`x-expires`; a broker policy with a shorter
`expires` applies the lower value); a live subscription's queue has a
consumer and never expires. The boundary also means that if the process
dies, whatever sits **unread in that buffer is gone**: it was acked and
the queue is exclusive and auto-delete, so nothing is redelivered. Size
the buffer for how much you can afford to lose on a crash, and read
`Messages()` promptly.

Gaps are closed by recovery, not by the broker. When a consumer channel
is lost — with the whole AMQP connection or alone — its queue dies with
it and every message published until the SDK re-binds is lost from the
broker. At that moment the SDK flags every known producer that
subscription served down (`ConnectionDownProducerStatusReason`) and, once
the subscription has re-bound its queue, the next alive of the producer
starts a snapshot recovery that reaches back to what that subscription had
finished (its checkpoint: the newest live message or subscribed alive it
handed to the client and settled). Watch
`RecoveryEvents()` / `ProducerStatus()` for the down → up cycle.
A producer status is also published when only its `IsDelayed` flag flips (a
delay starting or ending), and a repeated down status with the same reason is
published too, so do not count statuses as up/down transitions: compare with
the previous status you saw.

### Recovery

```go
// A subscription that can receive the event must be open first, or the call
// is refused with ErrNoEventReceiver (Connect alone opens none).
sub, err := client.Subscribe(ctx, gosdk.WithSpecificEvents(eventURN))
if err != nil {
    return err
}
defer sub.Close(ctx)
go func() { for range sub.Messages() { /* handle */ } }()

handle, err := client.RecoverEventOdds(ctx, producerID, eventURN)
if err != nil {
    return err // recovery was not accepted (errors.Is(err, gosdk.ErrNoEventReceiver) when no subscription can receive the event); handle is nil
}
<-handle.Done()
res := handle.Result()
if res.Status == types.RecoveryStatusCompleted { ... }
```

The handle is reliable: `Done()` unblocks whether or not the completion is read
from `RecoveryEvents()`.

One recovery actor runs every producer's recovery state. The rules, per producer:

- **What a recovery asks for.** A subscription tracks, per producer, a
  checkpoint (see above) and the gaps it may be missing: a lost queue opens one
  from its checkpoint, a producer that stops sending (an alive that says the
  feed is unsubscribed, or no alive for `WithMaxInactivity`) opens one from the
  producer's last subscribed alive, or from its first alive while none was
  subscribed. A recovery starts from the oldest open gap,
  clamped to the producer's stateful recovery window (the SDK logs a WARN with
  what it could not ask for), and a gap stays open until a recovery that covers
  it completes. `Producer.TimestampForRecovery()` is that oldest point (or the
  oldest checkpoint when nothing is open): the time a client that restarts
  resumes from. While a gap that needs a full snapshot is outstanding for the producer
  (asked and not completed, or missed by a subscription that opened during it and
  has a gap of its own) it is the zero time, a full snapshot: nothing older is safe
  to resume from until one completes. A quiet subscription that merely opened during
  a full snapshot, with no gap and not late, keeps a timed point.
  After `Close` returns nil the point is safe to persist: `Close` reads the enabled
  state of the producers, drains what the recovery actor was already given, judges the
  late alives still held, and only then publishes the point. The drain keeps the running
  order with one exception: the samples of a subscription whose closure is among the
  queued facts are read before those facts, so the closure does not erase the late
  evidence they hold; the queued facts are then handled (within `WithShutdownTimeout`,
  the deadline moving on with each fact handled), each followed by a look at the lanes
  that have turned quiet, and the remaining samples (those of subscriptions not closed
  by a queued fact) are read after them, with the running handlers (`sampleAtClose`), in
  the order they were taken. Then a recovery still in flight is ended as a given-up one
  (sending nothing), the held late alives are judged (`settleAtClose`), and the point is
  published. A restart from it asks no recovery that starts later than the running
  client would have, and gets a full
  snapshot (the zero time) where the running client could still come to ask one for a
  subscription open at `Close`: a subscription that missed a full snapshot and is late or
  whose producer is disabled, one the safety net could still reset whose gap would ask
  one, or a full snapshot in flight with a late subscription. A needless zero costs one extra full snapshot. With
  facts left when the budget runs out the point is the zero time for a producer that had
  a full snapshot asked since the client started or whose first recovery is still to
  complete. Not covered: `SetProducerEnabled` calls and connection events after `Close`
  began (the lost queues `Close`'s own broker teardown causes among them), a process
  that is killed, and a `Close` that returns an error, whose point must not be persisted.
  Also not covered at `Close`: interleavings that need several things queued at once (a
  held late alive plus a recovery in flight, a closure queued behind a late sample, or a
  queue loss, rebind and replacement delivery all undrained at close): a held late alive
  judged after the in-flight recovery is given up; held late evidence of a subscription
  whose closure is queued, removed before the settled close judges it; and
  replacement-queue samples handled before the loss of the previous queue, when both are
  queued at close. A late delivery taken while a timed recovery is in flight and handled
  after the recovery completed keeps the recovery's start to repeat once, and so does the
  first delivery taken after a clamped completion if it is late, for a start after the
  subscription's checkpoint at the completion (an earlier one is behind what it already
  has): the resume point and the recovery that follows ask from no later than it, and the
  starts move on after that recovery (one made for another subscription leaves it in place).
  That start to repeat is kept apart from the bounded
  set of retained starts, so compaction cannot evict it; the start of a recovery that did
  not reach the subscription stays in that set, where compaction can evict a start still
  inside the window, and the retry can start later, within the edge margin.
  Not covered: an on-time alive reported while that late delivery still waits for its
  settlement drops the kept
  start. At `Close` a delivery whose age is unknown because the
  producer's clock offset is stale is counted late all the same (`lateUnknownAtClose`), but
  it does not keep the start of a recovery completed after its take: the published point
  can still be later than that start.
  The SDK acks a message when it enters the subscription's buffer
  (`WithSubscriptionBuffer`, default 256), and the point counts it from then on,
  read or not. After a `client.Close` whose consumers read what the subscriptions
  had admitted, resuming from the point misses nothing; subscriptions closed one
  by one before it can move the point forward past what one of them missed (see
  Lifecycle). When the process ends before the consumer has read the buffer, the
  messages still in a subscription's buffer are lost, up to the buffer's size
  per subscription, and the point does not cover them: they lie before it (see
  Delivery guarantees).
- **The producer's now a point is placed at.** A checkpoint, the point a completed
  recovery moves a checkpoint to, the start of a recovery and the resume point are never
  later than the producer's clock as every alive of the last minute shows it, a clock
  ahead of the SDK's counting as the SDK's. The alives of the SDK's own alive channel
  received while the client has the producer disabled count among them: its clock runs
  all the same, though they say nothing of its status. One alive stamped ahead moves none
  of them forward, also the first after an enable. The stateful recovery window a
  recovery's start is clamped to is placed by the earliest clock those alives show, so one
  alive stamped ahead does not move the clamp forward either: a gap inside the window is
  asked for from where it began, however near the window's start, also for a producer
  ahead of the SDK by about its window. A start before the window's start is asked for from
  one minute after it (a quarter of the window, for a window shorter than four minutes: 15
  seconds for a window of a minute), also when that lies after the SDK's clock, for a
  producer ahead of the SDK by about its window or more: an alive delayed on its way makes
  that clock read early by its delay, and the API refuses a start before its window. A gap
  older than the window loses up to that margin more at its edge, but never what another
  gap needs: a recovery that also covers a gap that began inside the window asks from no
  later than that gap's start, and a gap that asks again for what a subscription dropped
  while the producer was disabled, lost with its queue, or may have lost to a queue length
  limit while it was late, recoveries' messages among it, asks from no later than the
  earliest start of those recoveries still inside the window, and once one of them has left
  the window, from the window's start plus the margin (or that earliest start inside it, if
  earlier), as any start before the window is; that repeats what lies between that start
  and the margin.
  A start within such a delay of the window's start can be refused once: once a recovery
  has failed (any failure of the request counts, a 503 or a lost connection among them),
  its re-issues read the window's start on the latest clock those alives show, which an
  alive on time places where the API does, but no more than the margin later than the
  earliest clock, and ask from the margin after it. The clamp goes back to the earliest
  clock once a recovery completes, or the failures in a row end otherwise. A producer
  whose clock is steadily ahead of the SDK's gets its recoveries from the SDK's clock:
  they repeat up to that lead more than needed. A known limit: with mixed clocks, one alive
  of the last minute stamped at the SDK's time places the first request's window by the
  SDK's clock, before the window's start of a producer ahead by more than its window; the
  API refuses that request, and its re-issues, which read the window's start no more than
  the margin later than that alive places it, are refused too until that alive is more than
  a minute old; the next request asks from the margin after the window's start the
  producer's clock places. Nothing is lost. An alive stamped more
  than a day behind the SDK's clock and the producer's clock as its alives showed it, or
  with no positive timestamp, shows no clock: the SDK ignores it and logs a WARN (the
  first, then one in a thousand). Three such alives in a row, each stamped later than the
  one before by the time between their receipts (within five seconds), are the producer's
  clock from the third on: a producer whose clock is more than a day behind the SDK's, from
  the start or after a step of the SDK's clock, is not kept down for good. The SDK follows
  the clocks of 64 producers at most for this; a further one is judged by the SDK's clock
  alone. A producer's clock is
  trusted to run steadily, ahead of the SDK's or behind it: one that steps back or jumps
  forward is not handled, as the feed is trusted to stamp its messages. A subscription's
  lateness still reads the producer's clock as its last alive shows it. The safety net's
  window checks read the latest clock the alives of the last minute show, so an alive
  delayed on its way does not move the window's start back for them: the clamp errs by
  asking for more, the net by resetting less, and where the two readings disagree a reset
  is refused, not made. The net judges a recovery's start without
  that minute, as cautiously as it would without it, and keeps that minute clear past its
  own margin to the window's edge, since the recovery after a reset starts there once the
  window has passed the checkpoint.
- **The start the client sets.** `SetProducerRecoveryFromTimestamp` before `Connect`
  is the seed of a producer's first recovery, and the zero time clears it (no start of
  its own: a full snapshot, or the `WithInitialSnapshotTime` interval back). After `Connect` the zero time does nothing: what was set before it stays
  the seed. Until the producer has completed a first recovery its start is the seed,
  and a value the client sets after `Connect` replaces it, whether it is earlier or
  later (a value the seed already has does nothing; a lane whose queue was lost starts
  from the lost queue's checkpoint if that is earlier; a recovery already in flight
  keeps what it asked for, and one more is asked for from the new value). A full
  snapshot already asked and not completed is never cancelled by it: it is asked again
  until one completes, so a start set after `Connect` costs one more full snapshot at
  most and skips nothing a session still misses. A start
  ahead of the producer's clock is taken as the producer's now, read when a
  subscription takes it, and the producer's first alive lowers what a subscription
  took before its clock was known to it, so a start in the future is never kept as a
  checkpoint or a resume point. Once the
  producer has a point of its own, an earlier value only lowers where the next
  recovery starts and opens no request, the point it is at does nothing, and a later
  one is ignored, with a WARN.
- **A start older than the recovery window.** A nonzero start older than the
  producer's stateful recovery window is rejected with an error that matches
  `gosdk.ErrRecoveryStartTooOld`. The persisted `TimestampForRecovery()` is not
  clamped, so a restart after a downtime longer than the window always meets it.
  The fallbacks work only before `Connect`: after it a retry with the zero time
  returns nil and changes nothing, and the first recovery still uses the start set
  before.
  - A consumer that keeps its own state takes a start just inside the window: the
    producer's window (`Producer.StatefulRecoveryWindowInMinutes()`) back from now, plus
    the SDK's edge margin (one minute, at most a quarter of the window). It still covers
    a match that closed during the downtime.
  - The zero time suits a fresh start only. It clears the start, so the first recovery
    has no start of its own: with the default settings it recovers only the matches
    that are not closed or cancelled, and a match that closed during the downtime gets
    no result again. With `WithInitialSnapshotTime` set it asks that interval back from
    the producer's time when the subscription opens.

  ```go
  // before c.Connect
  err := c.SetProducerRecoveryFromTimestamp(ctx, id, saved)
  if errors.Is(err, gosdk.ErrRecoveryStartTooOld) {
      p, perr := c.Producer(ctx, id)
      if perr != nil { /* handle */ }
      window := time.Duration(p.StatefulRecoveryWindowInMinutes()) * time.Minute
      inside := time.Now().Add(-window + min(time.Minute, window/4)) // just inside the window
      err = c.SetProducerRecoveryFromTimestamp(ctx, id, inside)
  }
  ```

  See [examples/resume/](examples/resume/main.go).
- **A producer the client disables and enables again.** While the client has a
  producer disabled (`SetProducerEnabled(ctx, id, false)`), every subscription drops
  and acks its messages and alives, and nothing is asked for it. Each subscription
  that receives it remembers where it had got to when the client disabled it, its
  disabled start: its checkpoint, or the earlier point it was late from; a gap it has
  open keeps its own earlier start. The disabled start holds the resume point back, so
  a client that closes while the producer is disabled and starts again from
  `TimestampForRecovery()` recovers the period. Disabled before the SDK has an alive of
  the producer, the producer's clock is not known yet, and the SDK cannot place the
  disable on it: until that alive `TimestampForRecovery()` is the zero time, a full
  snapshot, whatever start the client set (with an initial snapshot interval, the start
  a cold start asks from, the interval back from the producer's time when the subscription opens, or the point itself
  where that is earlier, also for a producer the SDK learns later), also for a producer disabled before the feed
  opened and never enabled since. When the client enables the producer
  again, every subscription that receives it gets a gap from its disabled start (one
  opened while the producer was disabled, from where it opened), the producer is down
  for it (the status reason `OtherProducerStatusReason`, or the reason of a safety-net
  reset of any subscription or of the producer's own silence or unsubscribed alive, when
  one of those is open), and a recovery is asked for from the earliest start, as for any gap: at once
  when an alive came within `WithMaxInactivity`, else at the next alive, with the
  usual limits, backoff, deadline and window clamp, so a disable longer than the
  producer's stateful recovery window is asked for from the window's start plus its edge
  margin (one minute, at most a quarter of the window). The
  producer is up when that recovery completes. The same holds for a disable of any
  length, and for a disable and an enable between two looks of the SDK (it counts
  every change of the enabled state, and reads that count with the state before it
  handles each message, alive and completion of the producer, before each request,
  before it tells the producer up, before the safety net asks for the recoveries of a reset
  and before its last acceptance (where the gap of a disabled period holds the net back, or
  vetoes the reset, as any open gap does) and at least once a second,
  and each of those goes by that one reading): the SDK cannot tell that nothing was dropped, so it asks once. A
  recovery in flight when the producer is enabled again is as of its request, before
  the disable: once it completes, one more is asked for the disabled period. Toggling
  a producer often costs one recovery per enable, under the usual limits. Its silence
  counts from the enable: the alives it sent while disabled were dropped. So does a
  subscription's: one that has taken nothing since the enable is not late for the
  deliveries it dropped. Where a subscription was late from before the disable joins
  the gap of the disabled period, which starts no later than it: the one recovery covers
  both, and counts as the producer's recovery of what a late subscription's queue may
  have dropped, so a subscription late again after the enable has that recovery asked for
  no sooner than the usual interval after it. A start the
  client sets before the producer's first recovery completed, also one set before the SDK
  has seen a disable and an enable, never moves a subscription's gap past its disabled
  start, and one ahead of the producer's clock is capped at the producer's time when the
  client set it, not when the SDK handles it, also when the start is the first the SDK
  hears of the producer. A subscription opened while the producer is
  disabled has its disabled start where it opened. The SDK reads the enabled state of
  every producer of the catalog as a subscription registers (an entry whose scope the SDK
  does not know is left out), before it takes anything: one whose open the SDK handles
  after it has already read a disable and an enable since that registration gets a gap
  from where it opened all the same. A producer the SDK learns only after a subscription
  registered (one the catalog had not activated when the feed opened) is recovered for
  that subscription from no later than where it registered, unless both readings show it
  enabled with no change between them. Before the SDK has an alive of a producer, where a
  subscription registered and a start the client set are placed by the SDK's clock; the
  producer's first alive shows its clock, and they go back to the producer's time at that
  moment, so a producer whose clock runs behind the SDK's is asked for from no later than
  its own time then. So does a start the client set, for a producer disabled before that
  alive: it goes back to the producer's time at the disable, which that alive places. With a
  producer disabled before the feed opened every
  subscription has the seed as its disabled start. So a subscription that had taken nothing of the producer when it was disabled
  is recovered from the seed it had then (a full snapshot, when that was the seed), and a
  later start set meanwhile has no effect on it: more is repeated than needed, nothing is
  lost. A reading of the enabled state that fails is taken as a possible disable: each
  subscription remembers where it is then, as at a disable. When the next reading that
  does not fail shows a disable and an enable meanwhile, the recovery asks from there;
  when it shows no change, the remembered start is forgotten.
- **When it completes.** A recovery completes once every subscription that
  receives the producer has taken its `snapshot_complete`; a gap opened
  meanwhile asks for one more, and the producer comes up when none is open. What a disabled producer's subscription drops never reaches the client, a
  recovery's messages and its `snapshot_complete` included, so a recovery that
  arrived while the client had the producer disabled does not count as delivered:
  at once, when the subscription reports the drop, it is left with a gap that starts
  no later than the recovery did (and no later than any older start it still needed)
  and the recovery stops waiting for it, so however that recovery ends nothing has to
  remember the drop; a report handled after the recovery already ended without reaching
  the subscription leaves the same gap, unless a later recovery of the producer has
  reached the subscription since, which gave it the same state. Its checkpoint does not move, the producer is
  down for the gap once it is enabled, before anything is asked for again, and it is
  asked for again then (no failure, no backoff); it is up when that one completes. A subscription that already took the recovery's
  `snapshot_complete` has what it sent, and a duplicate dropped later changes nothing.
  An event recovery that arrived so ends for that subscription at once, and as
  failed when no subscription is left to wait for it. A recovery
  that completes brings a producer up as before, whatever the alive that asked for it
  said. A
  subscription of the `SystemAliveOnly` interest has no lane and is not waited
  for. A producer no subscription receives has nothing to recover: it comes up
  on a fresh alive.
- **When it fails.** An accepted recovery fails when no `snapshot_complete`
  arrives within `WithSnapshotCompleteDeadline` (default 5 minutes) of the last
  sign it is on its way (a snapshot message a subscription that awaits it
  finished, or a message queued ahead of it), or within `WithMaxRecoveryExecution`
  (default 6 h) of being asked for. A subscription whose client callback has
  been in one message for longer than `WithMaxInactivity` counts as having heard
  something, so the deadline does not fire on a stuck callback. A failed request
  (the API refuses it, or it times out) is asked for again after 5, 10 and 20
  seconds; after three re-issues the producer stays down with
  `OtherProducerStatusReason` and the request is repeated every 60 seconds until
  it succeeds or an alive arrives after the producer was silent, which starts the
  backoff again. A new request id is used for each, and a late
  `snapshot_complete` of an abandoned one is ignored.
- **Event recoveries** (`RecoverEventOdds`, `RecoverEventStateful`) run beside the
  producer's recovery. Each waits only for the subscriptions that can receive its
  event: those that receive the producer and are not bound to other events
  (`WithSpecificEvents` narrows a subscription to its events only when the interest is
  the specified-events one; a subscription of another interest that carries events
  receives the producer whole). It ends when every one of them has taken its
  `snapshot_complete` and settled through it (every replay message the subscription
  was handed before the marker is admitted to its `Messages()` buffer); it fails when
  the API refuses it before a marker is received, when the queue of one of those
  subscriptions that has not taken its `snapshot_complete` is lost (the
  connection or the channel), when it still awaits a marker and nothing
  of it is heard for `WithSnapshotCompleteDeadline` after the API accepted it or a
  session took its `snapshot_complete`, and when it outlives
  `WithMaxRecoveryExecution` (which also bounds the wait for settlement once every
  awaited subscription has taken its `snapshot_complete`). A session's
  `snapshot_complete` says the API took the
  request, whatever it answers later: once every awaited subscription has taken it
  and settled through it, the recovery completes even before the API answers, and a
  later API answer (acceptance or refusal) changes nothing. A
  subscription that cannot receive the event never completes, fails, defers or delays
  it, and what it takes of it counts for nothing. A subscription bound to one priority
  only (high or low) still counts as a receiver of every event of its producers, though
  an odds event recovery replays high-priority messages only (the open markets, as
  `odds_change`) and a stateful one low-priority only (settlements and cancels): a
  subscription bound to the other priority takes the `snapshot_complete`, which has no
  priority, but none of the replay. So a low-priority-only subscription alone can complete
  an odds event recovery with nothing delivered, and the lost queue of the one that gets
  no message fails a recovery the other received whole (the mirror case for a stateful
  one). Counting such a subscription only for the matching kind is not done; the
  specified-events interest is narrowed per event, since its events are known up front.
  The SDK matches a specified-events subscription on the event's canonical replay key:
  prefix `od`, a `competitor` as a `tournament`, the same number. Prefix and type are
  compared as text, while the number is compared as an integer (`types.URN.ID`), so
  `od:match:01` and `od:match:1` are the same key. The REST request sends the event URN
  as given, so use a tournament URN for a tournament recovery. The replay is published
  only under that key, so a specified-events subscription receives it only if it is bound
  literally to that key (prefix `od`, the requested type, `tournament` for a competitor
  request, the same number; e.g.
  `od:tournament:7`); a subscription bound under another prefix or type (e.g.
  `od:competitor:7` or `xx:tournament:7`) does not receive the replay and does not
  count as a receiver, and when no subscription can receive the event the call is refused with
  `ErrNoEventReceiver`, before any request is sent: no handle, nothing tracked, no
  pending slot taken (the refusal is counted with the other refused requests and
  logged, the first and then one in a thousand). While the feed is running, one whose
  last receiving subscription closes while it is in flight, or while it still waits for
  a channel (nothing is sent then), fails at that close. The reason is the drop (its
  messages were dropped because the producer was disabled) if a subscription dropped it
  and no closed one had taken its `snapshot_complete` and settled through it, else that
  no receiver is left; one that a receiving subscription had taken and settled through
  before completes at that close instead (or stays completed), even if the API has not
  answered yet and its handle was still pending. A subscription opened after the
  request went out is not added to it. A producer going down for any other reason (a
  processing delay, an alive interval, an unsubscribed alive) does not end it. One asked for while a subscription
  is waiting for its queue to be bound waits for it. At most 128 per producer are
  pending; an identical request while one is in flight is that one, unless no
  subscription awaits that one any more: then it is a new request. When the client
  closes, an event recovery still in flight (its API call in flight, accepted and
  waiting for its marker, or waiting for a channel) ends Failed with an error matching
  `ErrAlreadyClosed`, and a marker and settlement already queued before the close are
  handled first and can still complete it, but only within the shutdown budget (two
  seconds after the last queued fact handled, at most until the `WithShutdownTimeout`
  deadline); a settlement not reached in that budget ends Failed with
  `ErrAlreadyClosed`; one
  already completed stays completed.
- **The safety net.** A subscription whose live messages stay older than
  `WithStaleMessageLimit` (default 2 minutes, by the producer's clock, measured
  against the offset taken from its alives) for `WithStaleMessageWindow` (default
  1 minute) is too far behind: the broker's queue for it holds a backlog that
  only grows. The SDK first asks for a recovery of every producer the
  subscription receives that is enabled, from the subscription's checkpoint, and
  once the API has accepted them all it replaces the subscription's AMQP channel,
  which drops the queue and what it held. The recoveries are then asked for again,
  as after a lost queue, so nothing is missing afterwards; a recovery of those
  producers that is still in flight then was asked before the reset, cannot cover
  what the reset dropped, and is given up and asked for again in the same step. The producers the subscription receives
  are down with `ProcessingQueueDelayViolationProducerStatusReason` while this
  runs, and the subscription's `snapshot_complete`s that arrive meanwhile are
  ignored, since they come from the queue being replaced. A producer that was
  disabled through the reset and is enabled after it is down for the reset from the
  moment it is enabled until its recovery completes. A reset drops what the
  broker had delivered ahead of the client but not yet handed over, up to
  `WithAMQPPrefetch` messages (default 1000), and raw messages of a disabled producer
  still queued (with `WithExtendedDataReporting` they are delivered, though the
  producer's typed messages are not), which no recovery repeats; and what is still in the
  subscription's buffer is delivered all the same: the recovery repeats those, so a
  client may see a message twice rather than miss one, apart from the cases this
  paragraph names where a reset drops what no recovery repeats. A subscription is reset at most
  three times in ten minutes, with 1, 2 and 4 minutes between the resets; after
  that it is only logged as lagging (a WARN) until it catches up or the first reset
  ages out, and the processing delay below keeps its producers down for as long as
  it is late. The net starts only when every enabled producer the subscription
  receives can be asked for now: a producer that is silent, in backoff or waiting
  for its slow retry, with a recovery in flight, with a gap open (its own recovery,
  which starts at that older gap, goes first), or held back by another
  subscription without a queue, holds the net back for every subscription that
  receives it, whatever the others are doing. A reset drops the backlog of all of
  them, and a recovery that could only start later would start from a window that
  has moved on and repeat nothing of it. The net then waits, with no request,
  lagging or backoff, and acts on a later sample. A recovery the net asked for
  that ends before the reset is made, however it ends (the API refuses it or it
  times out, it is given up, completes, or a connection or channel is lost), a
  producer that is disabled in the meantime, one that is enabled in the meantime,
  and a `snapshot_complete` of the subscription's own for one of its recoveries (it
  has what the recovery sent) cancel the reset. The net then waits before it tries
  again, 1, 2 or 4 minutes by the number of resets it has made in the last ten
  minutes, as between resets, unless a lost connection or channel cancelled it: that
  is no failure of the net's. Only a refusal, a timeout, a producer that
  is disabled and the checks at the last acceptance count as the net's failures (the
  failure counter and one WARN with the reason); a recovery given up and the
  subscription's own `snapshot_complete` cancel with the backoff and no count. A
  disabled producer among those the net asked for is the reason that is reported,
  counted and warned, whichever of these ended the reset. It does not reset a
  subscription whose backlog reaches past the producer's stateful recovery window
  (its checkpoint of any enabled producer it receives is older than the start a
  recovery could have, or lies within eleven minutes of it: ten, at most half the
  window, since the window moves on before the recovery asked into the new queue, and
  the one minute after the window's start where that recovery starts, at most a quarter
  of the window): the
  recovery could not repeat what the reset would drop, so the subscription is
  logged as lagging (one WARN) and nothing is asked, until it catches up. The
  margin is a margin, not a proof. With a window of four minutes or less, those
  eleven minutes are three quarters of the window (half of it plus a quarter), so a
  subscription is reset only when its backlog of such a producer began within the
  last quarter of the window before the producer's clock (15 seconds for a window of
  a minute, 30 for two); an older one lags. So a subscription that is stale by such
  a producer's own messages, older than the default limit of two minutes, lags.
  The client's pending recovery timestamp
  does not count in that check, so one that stays does not keep the subscription
  lagging; but the recoveries the net asks for start at the earlier of it and the
  checkpoint, clamped to the window, and the last acceptance makes no reset when
  the start of one of them lies within those eleven minutes of the window's start,
  since what it replays before the checkpoint would be lost with the queue. That
  holds only for a recovery that started before the subscription's checkpoint when it
  was asked for, for the timestamp or another gap of the producer (a timestamp
  before the checkpoint counts wherever it lies against the recovery's start):
  one from the checkpoint covers what came after it, and what the subscription
  consumed while the API answered costs duplicates at most; one that started where
  the subscription was first found late is reset all the same, since what the queue's
  limit may have dropped from there is lost or delivered whether the queue is reset or
  not, and the recovery after the reset starts there, clamped to the window. The
  recoveries then finish on the queue as it is, and once they complete the
  timestamp is cleared; a recovery that fails or is given up keeps it, and the next
  try follows the retry path of a failed recovery. The next episode of the
  subscription is reset as usual, unless the lane's late start retains the start of a
  recovery whose replay may have been lost near the window's edge: the next episode's
  recovery then starts there or at the window's edge, and the last acceptance makes no
  reset, logging a WARN that its recovery starts so near the edge of the producer's
  recovery window (a retained replay start near the edge can delay a reset after the
  rewind that set it has cleared). The reset can proceed once the subscription's own
  late start has left the window, so the recovery's start is attributed to the late
  start and not to the retained one, if its checkpoint still permits a reset. It does
  not reset a subscription while
  another subscription that receives one of its enabled producers has lost its
  queue or has a reset under way: the recovery of that producer cannot be asked for
  until the other queue is back, and the window may move on meanwhile; the net
  waits and acts on a later sample, and a reset waiting for the API is cancelled if
  it happens then. A subscription that is behind past the window margin lags and
  is not reset. Nor is one whose checkpoint lies after the producer's clock (the
  clock stepped back): a recovery is capped at the producer's now and would skip
  what the reset drops in between; the net waits for the clock to pass it. A producer the net asked
  for that is disabled before the reset is made cancels it. The net also waits while
  an enabled producer's clock offset is not fresh. A producer disabled before the net
  asked, and enabled again before the transport closes the queue, is not covered by
  the window check; a reset already handed to the transport cannot be recalled when
  another subscription's queue is lost in that instant; and a broker that delays the
  reply to the old channel's close delays the reset's end, which belongs to the
  transport. The last
  acceptance checks again that every enabled producer could still be asked for and
  that none has a gap open that the net did not open; a gap opened meanwhile
  cancels the reset, and the producer's own recovery goes first. A subscription
  that starts opening after a reset was handed over holds the recovery that follows
  the reset until its queue is bound or it is gone. A producer the catalog activates
  while the feed runs has no lane until its first alive is handled: the net does not
  see it, and its first recovery, from the client's start, covers what a reset dropped
  of it. With `WithInitialSnapshotTime` set and no start from the client, that
  recovery starts that long before the producer was first learned, and what a reset
  dropped of it from before that is not repeated. The last acceptance also cancels the
  reset when a producer's clock offset has lapsed (no alive for two alive intervals)
  since the net asked. The net is off while the offset of the
  producer's clock is stale, and paused for a producer while a recovery of it is in
  flight or a gap is open, since a snapshot ahead of a live message makes it old on
  every subscription. Time with a stale offset is no stale time: a window that
  began before an alive refreshed it starts again. It acts on a backlog old enough to reach the limit: a broker
  queue length limit that drops the oldest messages first can keep the age under
  it, so size such a limit against `WithAMQPPrefetch` and the limit.
- **Processing delay.** Each subscription is judged on its own: a subscription
  that handles messages more than `WithMaxInactivity` after the producer
  generated them, or takes nothing for that long while alives flow, takes the
  producer down with `ProcessingQueueDelayViolationProducerStatusReason`. While it
  is late nothing is asked for: a snapshot would reach the queue behind the backlog,
  and could be cut from it with it. The SDK keeps where the subscription was first
  found late (what it had finished when it took the first late message or alive, or,
  for one that takes nothing, at the last thing it took of the producer), and whether
  the lateness is the queue's own. A message's wait is excused for the time the
  subscription spent on replayed messages in it: the snapshots of any recovery or event
  recovery that reach its queue, of any producer, its own requests or another client's on
  a shared feed, each counted from when the subscription took it to when it took the next
  thing, a second at most: one replayed message followed by a stall is no replay. The lateness is genuine when the rest of the wait is still longer than
  `WithMaxInactivity`, and so is a silence that the replayed messages do not explain.
  The producer's status is judged on every message as before and does not wait for
  that: the producer is down for the delay while the subscription works through a
  backlog, and up when it is on time, with no recovery, when the replays explained all of
  it. Once it is on time again after a genuine lateness it asks for a
  recovery from there, which repeats what a broker queue length limit may have
  dropped meanwhile, and the producer stays down, with the same reason, until that
  recovery completes; the status then says it is no longer delayed. That recovery is not
  repeated once it has completed: when the subscription falls behind again while it takes
  what the recovery sends, what the length limit drops of it stays missing. A subscription that
  is on time again while a recovery in flight covers its open gap keeps its late start
  until that recovery ends, and then asks. A full snapshot that completed is not repeated
  because a subscription was late: the subscription asks from where it was late, or from
  the snapshot's own time when it had nothing finished before it. State older than the
  late start that the queue's length limit dropped from the snapshot stays missing until
  the next full snapshot; in exchange the producer comes up once the recovery of the late
  start completes, rather than staying down for another full snapshot. A producer is asked
  for such a recovery at most once every three times `WithMaxInactivity` (60 seconds by
  default), whatever became of the last: a subscription that is on time again sooner
  keeps where it was late from, the producer stays down for the processing delay, and
  it asks when the time is up, a refused one included: the next waits for the same time;
  a gap of any other cause is asked for as usual and takes it with it; a recovery that
  goes out for another reason meanwhile covers it. Such a recovery goes to every
  subscription that receives the producer, so it also waits while any of them is still
  late or silent: a subscription on time again waits for the others, and one recovery
  then covers them all. A consumer that keeps falling behind therefore costs one recovery a minute
  and is never reported down as a failed recovery for it.
  A subscription is on time again only on the evidence of a message taken on its
  queue after it was last found late, within `WithMaxInactivity`, with the producer's
  clock offset fresh; a lapsed offset, an older measure or a snapshot message leaves
  it as it was, and the producer stays down for the delay meanwhile. A message
  taken from a queue that was lost or replaced is of no use for a new one. Only what each
  subscription took, in the order it took it, decides: a request, its answer, its
  snapshot_complete and its end play no part, so a request that delivered nothing
  excuses nothing, and a silence is genuine whether or not a request is awaited; but
  the first delivery taken after a clamped completion keeps that completion's start to
  repeat once if it is late (`jumpedBy`). An
  alive the subscription took while a message it handed to the client had not settled is
  judged once that message is reported, and keeps the producer down for the delay until
  then. Every possible start, genuine or not, and such an alive not judged yet lower the
  resume point, and a lost queue, a reset or a closing client starts its recovery, or its
  resume point, before them; a lost queue also before what its deliveries not reported yet
  could still prove; as the SDK closes, the samples of a subscription whose closure is among the
  queued facts are read before those facts, so the closure does not erase the late evidence they
  hold; the facts still queued (a subscription's closure among them) are then handled, and after
  them the remaining samples (those still queued and the one taken off the queue just as it
  closes) are read with the running handlers (`sampleAtClose`), in the order they were taken, for a
  late one that takes the point back. A point that has already fallen out of the producer's recovery window
  stays as it is: what lies before the window cannot be recovered by any request. The setter
  `SetProducerRecoveryFromTimestamp` does not accept such a point: it returns an error and sets
  nothing, so the caller decides, the zero time for a full snapshot, or a point inside the window
  and the loss of what lies before it. That is a limit of a point past the window, not a loss of
  messages inside it, but for the edge margin: a request clamped to the window's start skips the
  messages in the margin after it (one minute, at most a quarter of the window). A gap that began
  inside the window and asks again for a recovery that began before it, once that earlier start
  has left the window, is requested from the window's start plus the edge margin (or the earliest
  start still inside the window, if earlier), as any start before the window is, so what the
  window still holds of that earlier recovery past the margin is repeated.
  A genuine late start that the safety net's gap took in, when the net asks before a reset,
  keeps the producer down, is covered by the net's recovery if that completes, and is the
  subscription's late start again if the reset is not made and nothing covers it, asked for
  once it is on time. The net resets a subscription only if a recovery after the reset can
  repeat what the reset itself drops, from where the subscription had got to; a late start
  before that does not stop it. Another client's snapshot_complete, which this
  feed drops, still ends the time of the replayed message before it. Lateness is judged by the message's own
  timestamp against the producer's clock, which the feed is trusted to set, as
  everywhere else here: a message stamped long before it is published looks late and
  costs one recovery of the producer when the subscription is next on time, at most
  about one a minute. What the subscription had finished before the first
  late message is where the recovery starts. A consumer that stays late asks for
  nothing. A reset or a lost queue replaces the backlog, and the recovery that
  follows starts at that point, as does the one the safety net asks for first. The
  client's resume point goes back to it for as long as it is kept, which is until
  the recovery of it is asked for, or the queue is replaced. **The limit:** the broker's queue length limit (the
  `x-max-length` the broker is configured with, the SDK sets none) drops the oldest
  messages when it is reached, so a recovery whose replay is larger than that length
  plus `WithAMQPPrefetch` is itself cut at its head, and no recovery can refill
  that; size the limit for the replay a delay of a few `WithMaxInactivity` makes.
  A queue limit that keeps the age under `WithMaxInactivity` is not seen at all.
  **Known limits.** Each delivery carries the generation of the queue it was taken from,
  and each message, alive and snapshot_complete the stamp it was taken at, so the order in
  which the recovery actor handles them says nothing different from the order they were
  taken in: a delivery of a replacement queue counts as evidence of it whether it is
  handled before or after the fact that announces the replacement, one of a queue that is
  gone does not, and a snapshot_complete handled ahead of the messages taken before it
  still ends the time of the replayed message it followed. One ordering remains. The actor handles the messages already
  queued before each look at the clock, but a late message that has not reached its queue
  by then, or that waits behind an essential fact, behind more than one turn of a flood of
  messages (1000), or was dropped from a full queue, is handled after a recovery for a
  subscription that is on time again went out. That recovery is sent into a backlog, one
  at most a minute, and the subscription and the producer end in the normal state, up once
  the recoveries complete. The time spent on replayed messages is read from the
  subscription's own takes, and a few things make it count less, each costing one
  recovery at most, one a minute: a replayed message whose fact is dropped from the
  recovery actor's full queue, more than eight separate replays or more than eight alives
  and snapshot_completes heard of out of order inside one wait, more than four late alives
  waiting for the message before them to settle, a client slower than a second on each
  replayed message, and a drain after a replay that is longer than the limit plus the
  time the replay took. A few make it count more, which can hide a loss the queue limit
  caused: a queue that overflows while it holds replay traffic (the risk any exemption of
  a replay takes), and, up to a second for each replayed message, a client that stalls
  just after the subscription took one (takes run ahead of the client by what the
  subscription's buffer holds) and the time spent right after one on deliveries the SDK
  reports nothing of (a disabled producer's, an unparsable message).
- **The clock.** The actor looks at the clock once a second, so deadlines and
  backoffs are exact to about a second; a producer that sends no alive within
  `WithMaxInactivity` of the feed opening is reported down with
  `AliveIntervalViolationProducerStatusReason`. Durations run on the monotonic
  clock, so a step of the system clock fires no deadline and holds none back.

The event-recovery handle is reliable — `Done()` unblocks whether or not the
completion is read from `RecoveryEvents()` — and a finished handle can
be read through `EventRecoveryStatus` for five minutes.

#### Recovery and `Messages()`

A consumer that buffers live messages while a recovery runs needs to know when the
replay of the recovery has reached it. `Messages()` and `RecoveryEvents()` are two
channels, read independently, so the SDK orders what it publishes:

- A recovery completes (and `ProducerStatus()` and `RecoveryEvents()` report the
  producer up, or the completion of an event recovery) only after every subscription
  that awaited it has admitted every replay message of it into its `Messages()` buffer.
  While a consumer is behind (the buffer is full) the producer therefore comes up
  later than before. Admitted is not read: a replay message may still be queued in
  `Messages()` when the event is read.
- `WithRecoveryMarkers(true)` puts the end of each recovery into `Messages()` itself:
  one `SessionMessage` with `RecoveryMarker` set (producer, request id, snapshot or
  event recovery, completed or failed) after every replay message of the recovery the
  subscription was handed before the request's `snapshot_complete`, for every subscription
  that awaited it. A consumer that reads `Messages()` in order applies its buffered live
  messages when it reads the marker. The feed can send a `snapshot_complete` when the
  recovery's deadline passes, or when part of it failed, while replay of that request is
  still on its way or is missing, and the SDK cannot tell it from a full one: replay
  that arrives after it comes as ordinary messages, before or after the marker (the marker
  is queued when the whole recovery has ended, not at that session's `snapshot_complete`),
  so a consumer that flushes at a completed marker can see late replay over newer live
  data and should
  compare the replay's own timestamps and request ids with what it holds. A failed marker means the SDK stopped waiting for that recovery: replay
  messages of it that the broker still delivers afterwards are not dropped, they arrive
  as ordinary messages after the marker (carrying its request id where the message type
  has one), and the follow-up recovery has its own marker after its own replay. Off by
  default; nothing new is delivered then. The markers the SDK holds for a
  subscription that are not yet in `Messages()` are bounded (1024, on top of its buffer): past that the subscription ends with
  `ErrRecoveryMarkersOverflow`, its waiting markers are released, and an ordinary delivery
  the pump holds for want of room in `Messages()` is lost with them.
- `RecoveryEvents()` no longer drops what matters: the statuses of one producer are
  coalesced (the latest is delivered), the completion of an event recovery is delivered
  (at most 4096 wait for a channel nobody reads; past that the oldest is dropped with a
  throttled WARN and a gap in `Seq`, never silently), and `RecoveryEvent.Seq` rises by
  one with every event.

### Recovery behaviour changes

What a client that relied on the earlier behaviour will see differently:

- **A producer comes up after the replay is admitted.** Was: the recovery could
  complete, and the producer come up, while its last replay messages were still on
  their way into a subscription's buffer. Is: it completes after every subscription
  that awaited it has admitted them, so a consumer that is behind sees the producer
  come up later.
- **`RecoveryEvents()` is not lossy for statuses and completions.** Was: drop-oldest
  when 1024 events waited, which could drop a producer coming back up. Is: the
  statuses of a producer are coalesced and the completions kept (4096 at most while
  nobody reads; the oldest beyond that is dropped with a WARN and a gap in `Seq`);
  `Seq` numbers the events.
- **Completion needs every subscription.** Was: the first `snapshot_complete` of the
  request (one per scope for a live-only or prematch-only subscription) completed
  it, and a client's `SystemAliveOnly` subscription could complete it alone. Is:
  every subscription that receives the producer must have taken its
  `snapshot_complete`; a `SystemAliveOnly` subscription takes none. A slow
  subscription next to a fast one keeps the producer down longer, and a producer
  of both scopes with only a live-only subscription completes.
- **A subscription of `SystemAliveOnly` with extended data gets no `snapshot_complete`
  envelopes.** Was: with `WithExtendedDataReporting(true)` it was bound to the snapshot
  key and received the raw `snapshot_complete` envelopes. Is: it is not bound to it (it
  awaits no recovery), so none arrive.
- **A recovery starts when a subscription exists.** Was: the first alive after
  `Connect` asked for a recovery. Is: a producer no subscription receives comes up
  on a fresh alive with no recovery, and the first `Subscribe` that covers it takes
  it down (`OtherProducerStatusReason`) until its first recovery completes.
- **Lookback is the API window.** Was: `WithMaxRecoveryExecution` (6 h by default)
  bounded how far back a recovery reached. Is: a recovery starts from the oldest
  point a subscription may be missing, clamped to the producer's stateful recovery
  window, with a WARN when it must start later. After a long outage the replay can
  be as large as that window. `WithMaxRecoveryExecution` bounds the time of one
  request.
- **Failed recoveries back off.** Was: a failed request was asked for again at
  every alive, with no limit and no change of status. Is: 5, 10 and 20 seconds,
  three re-issues, then a retry every 60 seconds with the producer down
  (`OtherProducerStatusReason`).
- **An accepted event recovery can time out in silence.** Was: it waited for its
  `snapshot_complete` up to `WithMaxRecoveryExecution`. Is: it fails after
  `WithSnapshotCompleteDeadline` with nothing heard of it.
- **Event recoveries survive a down that loses no queue.** Was: any producer down
  failed every pending event recovery of the producer. Is: only the loss of a
  queue (the connection, a subscription's channel) does; a processing delay, an
  alive interval or an unsubscribed alive leaves them.
- **An event recovery asked for while a subscription awaits its channel waits for
  it.** Was: it was sent at once, and its replay could go to a queue that did not
  exist yet.
- **The resume point is published at the ack.** Was: `TimestampForRecovery()` was
  the last system alive's time, which skips what was queued but not yet handled.
  Is: the oldest point a subscription may still be missing, from the settled
  deliveries.
- **A subscription that stays far behind is reset.** Was: nothing bounded how far
  a subscription could fall behind; its queue grew on the broker until the
  broker dropped messages or the queue was lost. Is: see the safety net above
  (`WithStaleMessageLimit`, `WithStaleMessageWindow`). Up to `WithAMQPPrefetch`
  prefetched messages (1000 by default) are dropped with the queue at a reset, and
  the recovery repeats them.
- **Processing delay per subscription, and a recovery once it is over.** Was: one
  producer-wide maximum, so a slow subscription next to a fast one went unseen, and
  the producer came back with no recovery of what the broker's queue limit may have
  dropped. Is: each subscription is judged on its own, and once it is on time again
  the producer stays down until a recovery from where it was first late completes
  (see Processing delay above for the pace of such recoveries and the queue limit).
- **The loss of the SDK's own alive channel alone opens no gap.** Was: it counted
  as a loss for every producer, with a recovery. Is: a connection drop still loses
  every subscription's channel, and that is what recovers.
- **First status without a subscription.** Was: the first alive after `Connect`
  asked for a recovery and the producer came up when it completed. Is: a producer no
  subscription receives is reported up with `FirstRecoveryCompletedProducerStatusReason`
  on a fresh alive, with no recovery; the first `Subscribe` that covers it takes it
  down (`OtherProducerStatusReason`), and its real first recovery ends with
  `ReturnedFromInactivityProducerStatusReason`.
- **An event recovery waits only for the subscriptions that receive its event.** Was:
  it waited for every subscription that receives the producer, including one bound to
  other events (`WithSpecificEvents`), which is sent the `snapshot_complete` but not the
  replay: the handle could complete with nothing delivered, and such a subscription could
  fail, delay or defer a recovery it had no part in. Is: only the subscriptions that can
  receive the event are waited for, and with none the call is refused with
  `ErrNoEventReceiver` and nothing is sent (was: asked for, then failed at the API's
  acceptance).
- **`Producer.RecoveryInfo()` also tells a failure.** Was: set only when a request
  was accepted. Is: set when a request is accepted and when it fails (refused, or
  timed out), with `Successful() == false` for a failure. A request the close aborted
  tells nothing.
- **Statuses when a delay meets another state.** A delay that starts or ends on a
  producer that is already down changes only `IsDelayed` (a status with the same
  reason is published, as before). A recovery that completes while a subscription
  lags takes the producer to down for the delay at once, with no "up, delayed" status
  before it. A producer that sends only unsubscribed alives stays down as
  unsubscribed (`OtherProducerStatusReason`): it is alive, so it is not reported as
  silent (`AliveIntervalViolationProducerStatusReason`).
- **Admission of an event recovery.** A request is refused when the SDK's queue of
  event recovery requests (10 000) is full: the call fails at once, the request was not
  accepted, and it can be retried. A request the API answers without accepting and
  without an error fails the handle.
- **Log lines.** Was: a failing recovery API logged at ERROR with `producer_id` and
  `request_id` fields. Is: one WARN for the first failure of a streak and the next at
  DEBUG (the 60 s retry's first WARN too), and the producer and request ids are in
  the message text, not fields.
- **The tick is a second.** Was: ten seconds, with a 60 s warm-up before the
  alive-inactivity check. Is: a second, and the inactivity check counts from the
  opening of the feed.
- **A producer with no subscribed alive is asked again from its first alive.**
  Was: a producer that had sent no subscribed alive yet and said unsubscribed, or
  went silent, after a completed recovery was asked again from the alive that said
  so, or from the last alive, so what it had to send in between was never asked
  for. Is: the gap starts at its first alive, so some messages can come twice.

### Message bodies

A message body is limited to 8 MiB. From the next version on the SDK also accepts
gzip-encoded bodies: a delivery whose AMQP content encoding is `gzip` (compared
without regard to case, surrounding white space ignored) is decoded before
anything reads it, and everything downstream, including the raw message of the
envelopes, holds the decoded bytes. The body must be exactly one gzip member with
nothing after it, and its decoded size must be within the message size limit.
Any other content encoding leaves the body as it is. A gzip body that is damaged,
cut short, holds more than one member or trailing bytes, or decodes to more than
the limit is delivered as an unparsable message, like a malformed plain body. Both
sizes are checked: a body received over the limit is not decoded and its raw
message holds the first 64 KiB of the bytes as received; a body that decodes to
more than the limit has a raw message of the first 64 KiB of the decoded bytes
(as a plain body over the limit has); any other gzip failure keeps the bytes as
received. The log line of a gzip body that cannot be decoded holds the route, the size
received and the reason, nothing of the body; once a body is decoded its log
lines are those of a plain body (a bounded escaped preview of the decoded bytes,
plus the size received), and an error derived from a body is cut to a few
hundred bytes.

Two limits of the decoder: a gzip member whose header carries a file name or a
comment longer than 511 bytes (Go's gzip reader keeps them in a 512-byte buffer,
terminator included) is reported unparsable; the feed's writer sets neither
field. And the size limit is on bytes, not on the number of XML elements: a body
within the limit that holds a very large number of elements costs the memory of
decoding it, a plain body as much as a gzip one; the feed is trusted not to send
one.

An unparsable message within the limit keeps its whole raw message, so a body of
almost 8 MiB that cannot be parsed is retained whole, a gzip one included: the
feed is trusted not to send such bodies. A reader that stops reading while the
subscription buffer (256 messages by default) fills could hold about 2 GiB that
way, from a few MiB of gzip traffic on the wire.

The worst case in process is larger, since the broker's prefetch window comes on top:
deliveries are acked when they are admitted to the buffer, so the buffer and the unacked
window are different messages, and a subscription that is not read can hold up to
(`WithSubscriptionBuffer` + `WithAMQPPrefetch`) × 8 MiB of message bodies: with the
defaults (256 + 1000) × 8 MiB, about 9.8 GiB. This is per subscription: each
`Subscribe` has its own buffer and its own consumer with its own prefetch window, so a
client with several subscriptions that are not read can hold the sum, for example about
19.6 GiB with two. A delivery received over the limit is held
as received until it is handled, which the SDK does not bound; the broker's own message
size limit does. Size the buffer and the prefetch for the memory you have, and read
`Messages()`.

### Memory bound

The per-entity caches are size-capped LRUs with a 12 h TTL; none of the
caps is configurable. At most this many entries are held:

| Cache | Entries (cap) |
|---|---|
| matches, fixtures, competitors, tournaments (one cache each) | 5 000 per cache |
| match status | 5 000 |
| players (one entry per player and locale) | 10 000 |
| dynamic market variants | 5 000 |

An entry is dropped when the cap pushes it out, when it is read after its
TTL, and — so that an idle but growing cache does not sit at its cap with
entries nobody reads any more — by a small sweep on every insert that
removes up to four expired entries from the least recently used end. The
catalogs (sports, static market descriptions, void reasons, match-status
descriptions) are small and kept whole. Memory therefore grows with the
number of distinct entities seen within the last 12 hours, never beyond the
caps above.

### Observability

Three event channels plus polling counterparts (`ConnectionEvents()` and
`APIEvents()` are lossy; `RecoveryEvents()` keeps the latest status of each producer
and every event-recovery completion, see "Recovery and `Messages()`"):

```go
// One goroutine per channel: the channels stay open until client
// shutdown, so sequential `for range` loops would drain only the first
// one — the others overflow (the lossy ones drop their oldest events, with
// a rate-limited slog warning).
go func() {
    for ev := range client.ConnectionEvents() { ... } // Connected/Disconnected/Reconnecting/Closed
}()
go func() {
    for ev := range client.RecoveryEvents() { ... }   // ProducerStatus + EventRecovery (switch on ev.Kind)
}()
go func() {
    for ev := range client.APIEvents() { ... }        // HTTP request/response (opt-in)
}()

state := client.ConnectionState()                     // polling getter
```

### Replay subscriptions

`Subscribe(ctx, gosdk.WithReplay())` takes every message of the replay exchange.
`WithMessageInterest` and `WithSpecificEvents` have no effect on it (an unknown
message interest is still rejected): choose the events to replay through the replay
queue API, `client.Replay().AddEvent`.

### Examples

See [examples/](examples/) for working programs:

- [examples/basic/](examples/basic/main.go) — minimal subscribe + consume
- [examples/api_only/](examples/api_only/main.go) — catalog reads without AMQP
- [examples/recovery/](examples/recovery/main.go) — RecoveryHandle usage
- [examples/multi_locale/](examples/multi_locale/main.go) — locale fill-in
- [examples/resume/](examples/resume/main.go) — restore the resume point, with the too-old fallback
- [examples/replay/](examples/replay/main.go) — replay API
- [examples/graceful/](examples/graceful/main.go) — clean shutdown

### Migration from pre-v1.0.0

[MIGRATION.md](MIGRATION.md) covers the breaking changes from the
legacy `v0.0.x` SDK: configuration via functional options, the flat
`*Client` shape (no manager-of-managers), the `Subscription` lifecycle,
and the entity reshape from interfaces to value structs.

### Design

[NEXT.md](NEXT.md) is the source-of-truth design document covering
the architecture, caching strategy, lifecycle, recovery state machine,
and observability shape. Where the shipped implementation deliberately
diverged from an original design decision, the superseded passage is
marked as historical in place — the supersession notes, MIGRATION.md,
and the package godocs describe the behaviour that actually ships.

### Schema conformance

The XML models in `internal/feed/xml` and `internal/api/xml` are written
by hand. `internal/schemacheck` keeps them honest against the
[oddsfeedschema](https://github.com/oddin-gg/oddsfeedschema) XSDs, which
stay the single source of truth: the test downloads the schema from
GitHub at test time. It is pinned to one immutable version
(`defaultSchemaRef` in `internal/schemacheck/source_test.go`, a release
tag or commit), so a schema change upstream cannot turn this build red
on its own; a newer schema is taken by a deliberate bump of that
constant in the change that updates the models. `ODDSFEEDSCHEMA_REF`
overrides the version for one run (for example `main`, to try upcoming
schema work) and `ODDSFEEDSCHEMA_DIR` uses a local checkout.
Every attribute and element the schema declares must have a Go field and
every Go tag must exist in the schema. Known deviations live in a ledger
in the test with the reason for each; a new deviation, or a ledger entry
the code has outgrown, fails `go test ./...`. Without network the test
skips locally and fails in CI.
