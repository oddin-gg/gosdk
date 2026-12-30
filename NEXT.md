# gosdk rewrite — design plan (target: v1.0.0)

Design plan for the gosdk rewrite. Lives on the `next` branch. The current module is at `v0.0.x` pseudo-versions, so breaking changes are still in-charter under semver. Output of this rewrite is a real `v1.0.0` release on the existing import path (`github.com/oddin-gg/gosdk`) — no `/v2` directory, no `v2` branch. Pre-Phase-6 tags are internal alphas (`v1.0.0-alpha.N`); first consumer-facing beta (`v1.0.0-beta.1`) cuts at the end of Phase 6 once the public `Client` is wired up. See §13 for full tag cadence.

This document is the source of truth for the rewrite. Update it as decisions change.

## 0.0 Why this rewrite — the original SDK was structurally unsound

The trigger for the rewrite is not "we want a nicer API". It's that the
legacy `v0.0.x` SDK accumulated enough load-bearing defects, with **zero
test coverage to catch any of them**, that landing fixes in place became
slower and riskier than starting over. The defect catalogue, captured
across consumer incidents and the v2.x review pass:

- **Configuration is broken.** `OddsFeedConfiguration.SetX()` is a
  value-receiver setter chain; some compilers silently drop intermediate
  state across chained calls. There is no way to set locale, `slog`
  logger, recovery cap, or HTTP timeout — the surface simply doesn't
  expose them.
- **Lifecycle deadlocks.** `Close()` races in-flight `Subscribe()`;
  `wg.Add(1)` after `wg.Wait()` panics with `WaitGroup misuse`. Hit in
  production. The legacy code carries no guard against this — admission
  and shutdown share no critical section.
- **Recovery races.** The recovery state machine runs on whichever
  goroutine called `OnRecoveryComplete`. Producer-down + concurrent
  `RecoverEvent*` calls hit data races on shared maps. `go test -race`
  has never been run against this code path.
- **Auto-ack AMQP, no backpressure.** The legacy consumer uses
  `noAck=true`. The broker considers every delivery acked instantly,
  so `prefetch` is meaningless — a stalled subscriber buffers unbounded
  in process memory until OOM. We have observed this in slow consumers.
- **Localization silently broken.** `Match.Name(locale)` returns
  whichever locale was cached *last*. There is no per-locale cache, no
  fill-in, no concurrency-safe per-locale fields. Consumers asking for
  `RuLocale` get `EnLocale` data after a different goroutine warmed the
  same key — and never know.
- **Hidden synchronous HTTP on accessor methods.** `match.Tournament()`
  silently performs an HTTP round-trip via `context.Background()` if the
  field is not loaded. Callers cannot impose timeouts; cancellation
  cannot reach the call. This has been a recurring source of latency
  surprises on the message hot path.
- **Retry loop leaks HTTP bodies.** The legacy API client retries
  without `resp.Body.Close()` on the failed attempt. Long-running
  consumers leak file descriptors until the OS limit fires.
- **Manager-of-managers indirection blocks mocking.** Every test of a
  consumer flow has to fake 2–3 layers of interface to reach the one
  HTTP call. Consumers don't write SDK-level tests for this reason —
  they paper over with end-to-end integration tests against staging.
- **`DefaulRegion` typo'd.** Yes, really. Exported, used by both
  consumers, can't be renamed without a breaking change.

The combined effect: **most of these bugs would be caught by a single
unit test or a `go test -race` run**. None exist. The legacy SDK has:

- `0` test files
- `0` lines of test code
- `0` CI gates (no race detector, no vet, no staticcheck)
- `0` coverage measurement

This is not a rewrite to *modernize*. It's a rewrite because the legacy
SDK is undefended against an entire class of bugs that the test pyramid
exists to catch, and we have evidence that those bugs reach production.
The rewrite ships with the test infrastructure as a first-class
deliverable — see §14 for coverage gates per package, §17 for the
phased rollout that requires CI-green at the end of every phase.

## 0. Resolved key decisions

(Documented up front because the reviewer flagged ambiguity in earlier drafts.)

1. **Lazy AMQP open.** `gosdk.New(ctx, cfg)` does API + cache + producer setup only — no AMQP. AMQP opens on the first `Subscribe(...)` call, or eagerly via the explicit `client.Connect(ctx)`. API-only usage works with a misconfigured or down message broker.
2. **Entity/message accessors do NOT do I/O.** Methods like `match.Name(locale)` and `market.Name(locale)` (read off `oddsChange.Markets()`) return `Optional[string]` from in-memory data. Missing locale → `None`. Callers prefetch with `client.Match(ctx, urn, locales...)` or rely on `WithPreloadLocales(...)`. No hidden synchronous HTTP from accessor methods.
3. **Event channels are buffered + lossy with logged drop.** All three (`ConnectionEvents`, `RecoveryEvents`, `APIEvents`) drop oldest on overflow and emit a `slog.Warn`. Polling getters (`client.ConnectionState()`, `client.ProducerStatus(id)`) expose current state for consumers that miss events. RecoveryEvents has the largest buffer (1024) since recovery completion notifications matter more.
4. **Versioning is `v0.0.x → v1.0.0` on the existing import path.** No `/v2` import path, no `v2` branch — Go requires a `/v2+` path suffix for `v2+` tags once a `go.mod` is present, so the first stable release is `v1.0.0` (not `v2.0.0`). "v2" is only the internal name for the rewrite; released tags are `v1.x`. Beta tags during the rewrite, then a clean `v1.0.0`.
5. **Recovery completions are not lossy.** `RecoveryEvents` (the channel) is lossy for liveness — but per-request completion is reliable. Each `RecoverEvent*` call returns a `*RecoveryHandle` with `Done()`/`Result()`/`Status()`. The SDK also exposes `client.EventRecoveryStatus(requestID)` for callers that only kept the request ID. A consumer that misses the channel event can still query the outcome.
6. **No deprecated surface at v1.0.0.** Every `// Deprecated:` field, method, type alias, and the `DefaulRegion` typo-alias must be removed before the stable `v1.0.0` tag. The Phase 6 cleanup pass enumerates and purges them; consumers receive the breaking changes in `MIGRATION.md` (e.g., `RefID()` removals on every entity, `SportEventRefID` dropped from `FixtureChange`, `EventRefID` dropped from feed messages, `DefaulRegion` removed). v1.0.0 ships with zero deprecated symbols — the rewrite is the breaking-change window.

7. **AMQP backpressure: manual-ack internally, block not drop.** The SDK consumes with `noAck=false` (manual ack) and acks each delivery only **after** its decoded message has been admitted to the subscription buffer. This makes broker-side `prefetch` actually mean something — unacked deliveries cap at the prefetch window, and a stalled consumer applies real backpressure to RabbitMQ. Auto-ack (the current SDK's behavior) is the wrong choice for this rewrite: with auto-ack the broker sees no unacked messages and `prefetch` is meaningless, leading to silent unbounded memory growth on slow consumers. Manual ack is purely internal; users never see an `Ack`/`Nack` API. Configurable prefetch via `WithAMQPPrefetch(n)`. Documented contract: subscribers MUST drain `Subscription.Messages()`; if they stall, RabbitMQ stops delivering after the prefetch window fills. (Event channels in §0.3 are still lossy — different concern, different policy.)

---

## 1. Goals

1. **Feature parity with Java SDK and .NET SDK.** Any capability either reference SDK exposes must exist in the Go rewrite. External clients should be able to choose any of the three and get the same product.
2. **Fix the bugs.** Lifecycle deadlocks, recovery races, configuration setters that silently lose mutations, retry loops that leak HTTP bodies — all gone.
3. **Reduce surface complexity.** Consumers complain about the manager-of-managers shape. Flatten to a single `Client` with direct methods. Eliminate interface pollution.
4. **Strong caching.** Public cache invalidation, proper concurrency, multi-locale support, per-call locale override.
5. **Test coverage.** Currently zero tests. Target: meaningful coverage on every package, deterministic tests on the recovery state machine and lifecycle.
6. **Modern Go used pragmatically.** Module directive `go 1.26.0` (consumer repos kollector / ots have been authorised to move to 1.26 alongside the v2.x SDK cutover). Use `log/slog`, generic type aliases, `iter.Seq`, `sync.WaitGroup.Go`, and the now-stable `testing/synctest` where they actually simplify the design — not as goals in themselves.
7. **Pragmatic migration.** Breaking changes are permitted, with a clear migration guide. Bootstrap code (~30 lines) is the easy diff; the message-consumption loop and producer/recovery semantics need real review per consumer (see §13).

## 2. Non-goals

- Removing functionality that .NET/Java expose (e.g., Replay, multi-session, all `MessageInterest` values). Keep all of it even though current Go consumers don't use it.
- Changing the wire protocol. AMQP routing keys, XML message envelopes, REST API endpoints stay identical to current — this is purely a Go SDK rewrite.
- Backward source compatibility with v0.0.x. We get one breaking change; we use it.
- A separate `/v2` module or `v2` branch. Same import path, beta tags during rewrite, `v1.0.0` at cutover.
- Holding the module directive at Go 1.24 indefinitely. The consumer floor moved to 1.26 once kollector / ots were cleared to bump; the directive now sits at `go 1.26.0` and is allowed to use 1.25 / 1.26 stdlib idioms (`sync.WaitGroup.Go`, stable `testing/synctest`, etc.).
- Sealing `types.Message` (or any other public interface) with unexported methods. Internal consumers already mock these interfaces in their tests; aggressive sealing would break that workflow without payoff.
  - **Documented exception: `types.BetStop`.** `BetStop` carries no payload distinct from `RequestMessage + EventMessage` — every other `Request*Message` interface (`OddsChange.Markets()`, `BetCancel.StartTime()`, `FixtureChangeMessage.ChangeType()`, …) has a distinguishing exported method, but BetStop genuinely has nothing extra. Without a marker, `case types.BetStop:` in the session's type-switch would also match every other `RequestMessage+EventMessage` shape and silently steal their dispatch. The chosen pattern: `types.BetStopMarker` is a public empty struct whose unexported `isBetStop()` method satisfies the `BetStop` interface seal. Concrete impls — including consumer mocks — embed the marker via composition (`type myMock struct { types.BetStopMarker; ... }`); a one-line add. This is the minimum intrusion that preserves both type-switch dispatch correctness and consumer-mockability. Do NOT extend this pattern to other interfaces; they already have natural exported discriminators.

## 3. Architectural principles

1. **Context everywhere.** Every method that does I/O or could block takes `ctx context.Context`. Cancellation is the only shutdown mechanism.
2. **One goroutine per concern.** Each long-lived task (AMQP consumer, recovery state machine per producer, reconnect loop, message router) owns its state and runs on a single goroutine. Communication is via channels, not shared memory.
3. **Idempotent lifecycle, faithful waiting.** Every `Close` method is safe to call repeatedly. The pattern: shutdown side effects run exactly once (`sync.Once` guards the trigger), but every caller of `Close(ctx)` waits on its own deadline for completion and gets the real terminal result — not a stale `nil`. See §8 Close.
4. **No bare channel sends.** Every `ch <- v` is wrapped in a `select`. Two patterns are allowed: blocking-with-cancellation (`select { case ch <- v: case <-ctx.Done(): return }` — used on the message path) and try-or-drop (`select { case ch <- v: default: /* log + drop */ }` — used on the lossy event channels in §0.3). A bare `ch <- v` is never acceptable.
5. **Errors wrap.** Every `fmt.Errorf` uses `%w`. Sentinel errors are exported. Callers get `errors.Is`/`errors.As`.
6. **Slim public surface.** A package-public function or type must justify its existence. Default to internal.
7. **No silent locale loss.** Locale is a first-class parameter on every query method, with the configured default as fallback.
8. **Test-first on critical paths.** Lifecycle, recovery state machine, cache, and HTTP retry are not merged without tests.

## 4. Public API surface

The new top-level package is still `github.com/oddin-gg/gosdk`. The `types/` subpackage retains all current entity types (Match, Tournament, Competitor, Player, OddsChange, BetSettlement, BookmakerDetail, Producer, ProducerScope, MessageInterest, URN, Locale, Environment, Region, …). Field shapes and method signatures on these types stay source-compatible where possible — both consumers (kollector-esport, ots-odds-bridge) import them widely.

Top-level package replaces the manager-of-managers shape with a flat `Client`:

```go
package gosdk

// Construction — does API + cache + producer setup; does NOT open AMQP.
func NewConfig(token string, env types.Environment, opts ...Option) Config
func New(ctx context.Context, cfg Config) (*Client, error)

// Lifecycle
func (*Client) Connect(ctx context.Context) error  // explicit AMQP open; optional — Subscribe will lazy-connect
func (*Client) Close(ctx context.Context) error    // idempotent; safe to call repeatedly

// Subscribe replaces SessionBuilder + Build(). First call opens the AMQP connection if Connect wasn't called.
// Subscription supports graceful drain via Close(ctx) and abrupt termination via client.Close / terminal error — see §8 Subscriptions. The Subscribe ctx bounds setup only.
func (*Client) Subscribe(ctx context.Context, opts ...SubscribeOption) (*Subscription, error)

// Subscription — returned from Subscribe. All methods safe for concurrent use.
// (*Subscription).Messages() <-chan types.SessionMessage // envelope: tagged-union {OddsChange|BetStop|BetSettlement|BetCancel|FixtureChange|Rollback*} + UnparsableMessage + RawFeedMessage; closed after drain
// (*Subscription).Close(ctx context.Context) error       // graceful drain; ctx bounds the caller's wait, the drain runs on the WithShutdownTimeout budget; safe to call repeatedly
// (*Subscription).Done() <-chan struct{}                 // closed when subscription terminates (any reason)
// (*Subscription).Err() error                            // nil on graceful close; non-nil on client.Close-abort / terminal error
// See §3 "Subscribe / Subscription" below for the consuming example.

// Bookmaker / connection state
func (*Client) BookmakerDetails(ctx context.Context) (types.BookmakerDetail, error)
func (*Client) ConnectionState() ConnectionState         // current state, polling-friendly
func (*Client) ConnectionEvents() <-chan ConnectionEvent // state-change events; lossy on overflow
func (*Client) APIEvents() <-chan APIEvent               // raw HTTP request/response events (opt-in via WithAPICallLogging)

// Producers
func (*Client) Producers(ctx context.Context) ([]types.Producer, error)
func (*Client) ActiveProducers(ctx context.Context) ([]types.Producer, error)
func (*Client) ProducersInScope(ctx context.Context, scope types.ProducerScope) ([]types.Producer, error)
func (*Client) Producer(ctx context.Context, id int) (types.Producer, error)
func (*Client) SetProducerEnabled(ctx context.Context, id int, enabled bool) error
func (*Client) SetProducerRecoveryFromTimestamp(ctx context.Context, id int, t time.Time) error  // NEW (parity)

// Recovery — every initiate call returns a handle for reliable per-request completion.
func (*Client) RecoverEventOdds(ctx context.Context, producerID int, eventID types.URN) (*RecoveryHandle, error)
func (*Client) RecoverEventStateful(ctx context.Context, producerID int, eventID types.URN) (*RecoveryHandle, error)
func (*Client) RecoveryEvents() <-chan RecoveryEvent           // ProducerStatus + EventRecoveryComplete stream; lossy on overflow
func (*Client) ProducerStatus(producerID int) (types.ProducerStatus, bool)  // current snapshot, polling-friendly; false = no status yet
func (*Client) EventRecoveryStatus(requestID int) (types.RecoveryResult, bool) // by request ID; second result false when unknown / GC'd

// RecoveryHandle exposes per-request semantics. Tracked internally until completion + a grace period.
// (*RecoveryHandle).RequestID() int
// (*RecoveryHandle).Done() <-chan struct{}        // closes on any terminal state
// (*RecoveryHandle).Result() RecoveryResult           // blocks until Done; returns terminal status
// (*RecoveryHandle).Status() RecoveryRequestStatus     // non-blocking snapshot

// Sports info
func (*Client) Sports(ctx context.Context, locales ...types.Locale) ([]types.Sport, error)
func (*Client) Sport(ctx context.Context, id types.URN, locales ...types.Locale) (types.Sport, error)
func (*Client) ActiveTournaments(ctx context.Context, locales ...types.Locale) ([]types.Tournament, error)
// ActiveTournamentsForSport mirrors Java's getActiveTournaments(sportName, locale)
// and .NET's GetActiveTournaments(name) — name lookup runs against every supplied
// locale's catalog (not just default). See MIGRATION §29.5.
func (*Client) ActiveTournamentsForSport(ctx context.Context, sportName string, locales ...types.Locale) ([]types.Tournament, error)
func (*Client) AvailableTournaments(ctx context.Context, sportID types.URN, locales ...types.Locale) ([]types.Tournament, error)
// Tournament resolves a single tournament by URN; sportID inferred from the
// tournament-info cache (matches the documented "client.Tournament(ctx, urn)
// for each urn in sport.TournamentIDs" migration shape). See MIGRATION §29.6.
func (*Client) Tournament(ctx context.Context, id types.URN, locales ...types.Locale) (types.Tournament, error)
func (*Client) Match(ctx context.Context, id types.URN, locales ...types.Locale) (types.Match, error)
func (*Client) MatchesFor(ctx context.Context, t time.Time, locales ...types.Locale) ([]types.Match, error)
func (*Client) LiveMatches(ctx context.Context, locales ...types.Locale) ([]types.Match, error)
func (*Client) ListMatches(ctx context.Context, start, limit int, locales ...types.Locale) ([]types.Match, error)
func (*Client) Competitor(ctx context.Context, id types.URN, locales ...types.Locale) (types.Competitor, error)
func (*Client) CompetitorWithoutPlayerProfiles(ctx context.Context, id types.URN, locales ...types.Locale) (types.Competitor, error)
func (*Client) Player(ctx context.Context, id types.URN, locales ...types.Locale) (types.Player, error)
func (*Client) FixtureChanges(ctx context.Context, after time.Time, locales ...types.Locale) ([]types.FixtureChange, error)

// Cache invalidation (NEW — parity with .NET/Java).
// `variant types.Optional[string]` (v2.29 reshape from the original
// *string plan): None selects the base description with no variant;
// Some("") is normalised to None rather than rejected.
func (*Client) ClearMatch(id types.URN)
func (*Client) ClearTournament(id types.URN)
func (*Client) ClearCompetitor(id types.URN)
func (*Client) ClearPlayer(id types.URN)
func (*Client) ClearFixture(id types.URN)
func (*Client) ClearMatchStatus(id types.URN)
func (*Client) ClearSport(id types.URN)
func (*Client) ClearMarketDescription(marketID int, variant types.Optional[string])
func (*Client) ClearMarketVoidReasons()
func (*Client) ReloadMarketVoidReasons(ctx context.Context) ([]types.MarketVoidReason, error)

// Market descriptions. `variant types.Optional[string]` preserves the
// none-vs-set distinction the wire protocol cares about (v2.29 reshape).
func (*Client) MarketDescriptions(ctx context.Context, locales ...types.Locale) ([]types.MarketDescription, error)
func (*Client) MarketDescription(ctx context.Context, id int, variant types.Optional[string], locales ...types.Locale) (*types.MarketDescription, error)
func (*Client) MarketVoidReasons(ctx context.Context) ([]types.MarketVoidReason, error)

// Dota 2 hero catalog (GET /descriptions/heroes): one global list, no locale.
// Cached, refreshed at most hourly; a failed or empty refresh keeps the old list.
func (*Client) Heroes(ctx context.Context) ([]types.Hero, error)
// Lookup by the key a market specifier carries (hero=pudge); nil, nil when unknown.
func (*Client) Hero(ctx context.Context, key string) (*types.Hero, error)

// Replay (kept verbatim — surface drives the underlying API the same way as Java/.NET)
func (*Client) Replay() *Replay

type Replay struct{ /* methods below */ }
func (*Replay) List(ctx context.Context) ([]types.Match, error)   // Phase 6 reshape: Match values (SportEvent interface retired)
func (*Replay) EventIDs(ctx context.Context) ([]types.URN, error) // queued URNs without per-entry Match resolution
func (*Replay) AddEvent(ctx context.Context, eventID types.URN) error
func (*Replay) RemoveEvent(ctx context.Context, eventID types.URN) error
func (*Replay) Start(ctx context.Context, opts ...ReplayOption) error
func (*Replay) Stop(ctx context.Context) error
func (*Replay) Clear(ctx context.Context) error
func (*Replay) StopAndClear(ctx context.Context) error  // NEW (parity with .NET)
func (*Replay) Status(ctx context.Context) (string, error)  // NEW (parity with .NET)
```

### Configuration via functional options

Replaces the broken value-receiver setter chain:

```go
cfg := gosdk.NewConfig(token, types.TestEnvironment,
    gosdk.WithNodeID(1),
    gosdk.WithDefaultLocale(types.EnLocale),
    gosdk.WithPreloadLocales(types.EnLocale, types.RuLocale),
    gosdk.WithRegion(types.RegionDefault),
    gosdk.WithAPIHost("..."),
    gosdk.WithMQHost("..."),
    gosdk.WithMessagingPort(5672),
    gosdk.WithExchangeName("oddinfeed"),
    gosdk.WithSportIDPrefix("od:sport:"),
    gosdk.WithMaxInactivity(20*time.Second),
    gosdk.WithMaxRecoveryExecution(6*time.Hour),
    gosdk.WithInitialSnapshotTime(30*time.Minute),  // NEW (parity)
    gosdk.WithHTTPClientTimeout(30*time.Second),    // NEW (parity)
    gosdk.WithExceptionStrategy(gosdk.StrategyCatch), // NEW (parity)
    gosdk.WithLogger(slog.Default()),               // NEW (parity)
    gosdk.WithExtendedDataReporting(true),
    gosdk.WithAPICallLogging(gosdk.APILogResponses), // NEW: opt-in API call observability
    gosdk.WithShutdownTimeout(5*time.Second),       // NEW: graceful-shutdown cap
    gosdk.WithMatchFixture(false),                  // NEW: no /fixture request per cold match on the message path; Match.Fixture is zero there, Client.Match still resolves it
)
```

`Config` is an immutable value externally. Internally, `NewConfig` constructs a private draft, applies each `Option func(*Config)` to the draft, and returns the finalized value by copy. After return, the `Config` value cannot be mutated — `Option` closures don't escape `NewConfig`. No setter-chain pitfalls; no shared mutable state.

### Subscribe / Subscription

#### Normal subscription — option resolution

```go
// Option resolution (see MIGRATION §28.1):
//   - No options                  → AllMessageInterest (every message).
//   - WithSpecificEvents alone    → SpecifiedMatchesOnly (per-event
//     AMQP routing keys).
//   - WithMessageInterest(All)    → "subscribe to all, filter
//     manually" — passing WithSpecificEvents alongside it does NOT
//     narrow routing (caller filters by event ID in their consumer).
sub, err := client.Subscribe(ctx,
    gosdk.WithSpecificEvents(eventA, eventB), // event-specific routing
)
```

#### Replay subscription — separate flow

Replay subscriptions consume the entire replay exchange (all routing
keys); event selection is done via the replay queue API, NOT via
`WithSpecificEvents`. Combining the two has no narrowing effect — the
session ignores specific-event routing on the replay path
([client.go's `planSubscribe`](client.go) maps replay to
`AllMessageInterest` before the routing keys are derived and the session is opened).

```go
// 1) Queue the events to replay via the replay-queue API.
if err := client.Replay().AddEvent(ctx, eventA); err != nil { return err }
if err := client.Replay().AddEvent(ctx, eventB); err != nil { return err }

// 2) Open a replay subscription. WithReplay marks the session as
//    replay-mode (uses the replay exchange + the dummy recovery
//    manager). No WithSpecificEvents / WithMessageInterest needed.
sub, err := client.Subscribe(ctx, gosdk.WithReplay())
if err != nil { return err }

// 3) Start playback when ready.
if err := client.Replay().Start(ctx); err != nil { return err }
```

#### Consuming messages

```go
for env := range sub.Messages() {
    switch {
    case env.OddsChange != nil:            // ...
    case env.BetStop != nil:               // ...
    case env.BetSettlement != nil:         // ...
    case env.BetCancel != nil:             // ...
    case env.FixtureChange != nil:         // ...
    case env.RollbackBetSettlement != nil: // ...
    case env.RollbackBetCancel != nil:     // ...
    case env.UnparsableMessage != nil:     // SDK couldn't decode the body
    }
    if env.RawFeedMessage != nil { ... } // when WithExtendedDataReporting(true)
}
// Extended-data expansion — with WithExtendedDataReporting(true), ONE
// decodable AMQP delivery becomes TWO envelopes on Messages(), in order:
//   1. an envelope with ONLY RawFeedMessage set (every variant field nil),
//   2. the envelope carrying the parsed variant or UnparsableMessage
//      (RawFeedMessage nil).
// The fields are mutually exclusive across the pair — no envelope carries
// both. Deliveries the session drops (alive traffic, disabled/out-of-scope
// producer, admitted snapshot_complete) emit only envelope 1; deliveries
// whose body fails XML decode emit only an UnparsableMessage envelope (raw
// is built for decodable bodies only). Consumers counting or correlating
// deliveries must not count RawFeedMessage envelopes as separate
// deliveries. With reporting off: AT MOST one envelope per delivery —
// intentionally dropped deliveries (message-interest filtering, replay
// isolation) emit zero (see types.SessionMessage).
// The ctx passed to Subscribe bounds SETUP only (lazy-connect dial, queue
// declaration) — cancelling it later does NOT close a live subscription.
// The subscription lives until sub.Close(ctx), client.Close(ctx), or a
// terminal error.
err = sub.Err()  // sticky, set on terminal failure
```

`Subscription.Messages()` returns `<-chan types.SessionMessage`. The
envelope is a tagged union (v2.25): exactly one of the embedded
`EventMessage` variants OR `UnparsableMessage` is non-nil per
delivery. The variants are:

- `OddsChange`, `BetStop`, `BetSettlement`, `BetCancel`,
  `FixtureChange`, `RollbackBetSettlement`, `RollbackBetCancel` —
  the parsed feed-message types.
- `UnparsableMessage` — populated when the SDK couldn't decode the
  body; consumers can still observe a malformed delivery.
- `RawFeedMessage` — populated only when
  `WithExtendedDataReporting(true)` is set; carries the raw XML and
  routing-key metadata for trace/diagnostics.

The session-vs-global split disappears — recovery and connection events surface on `client.RecoveryEvents()` and `client.ConnectionEvents()`, message data on the subscription.

### Connection events (NEW — parity gap)

```go
type ConnectionEvent struct {
    Kind     ConnectionEventKind  // Connected, Disconnected, Reconnecting, Closed
    Err      error                // populated on Disconnected
    At       time.Time
}

for ev := range client.ConnectionEvents() { ... }
```

Closes the gap vs Java's `onConnectionDown` and .NET's `ConnectionException` / `Disconnected` / `Closed`.

### `types/` — entities are value structs (plan superseded)

> **Superseded during implementation.** The original plan here kept the
> entity interfaces (`Match`, `Tournament`, `Competitor`, `Player`,
> `Sport`, `Fixture`, `Scoreboard`, `MatchStatus`, `MarketDescription`,
> `MarketVoidReason`, `OutcomeDescription`, `Specifier`, …) with their
> v0.x method signatures as the source-compatibility line. The shipped
> v1.0.0 instead reshapes ALL of these into eagerly-populated **value
> structs** (fields, not accessor methods; optionals as
> `types.Optional[T]`) — see MIGRATION §10 for the rationale
> (hidden-I/O elimination, immutability, hot-path cost) and the full
> accessor→field mapping. Message types (`OddsChange`, `BetStop`,
> `BetSettlement`, `BetCancel`, the rollbacks, `FixtureChange`,
> `UnparsableMessage`, `ProducerStatus`, `EventRecoveryMessage`)
> remain interfaces. Locale-parameterised reads survive as map/`Name(locale)`
> lookups populated at construction for the preloaded locales.

## 5. Internal architecture

Layered, with no upward dependencies:

```
+----------------------------------------------------------------+
|                    gosdk (public Client)                       |
|       Subscribe / Recovery events / catalog methods            |
+----------------------------------------------------------------+
|       internal/feed                internal/recovery           |
|     (AMQP consumer +              (one recovery actor          |
|      ChannelConsumer)               state machine)             |
+----------------------------------------------------------------+
|  internal/cache       internal/api         internal/factory    |
|  (LRU + map caches    (HTTP client +       (XML→types builders |
|   + cache/lru shim)    api/xml decoders)    for messages /     |
|                                             markets / replay)  |
+----------------------------------------------------------------+
|  internal/producer  internal/sport  internal/market            |
|  internal/replay    internal/whoami internal/utils             |
|  internal/log       internal/feed/xml (feed-side decoders)     |
+----------------------------------------------------------------+
|                  types (public entity types)                   |
+----------------------------------------------------------------+
```

The XML decoders are split per layer (HTTP responses live under
`internal/api/xml`; AMQP feed envelopes under `internal/feed/xml`).
The original NEXT plan had a single `internal/xml` — splitting kept
the API and feed wire formats from leaking into each other and let
each side own its golden-file fixtures (`internal/feed/xml/testdata`).

Every layer is testable in isolation:
- `internal/api/xml`, `internal/feed/xml` — pure decode; `feed/xml` has direct decode tests, `api/xml` is exercised through the api/cache/factory suites (direct golden-file tests remain open work).
- `internal/api` — `httptest.Server`-backed tests for every endpoint.
- `internal/cache` (+ `internal/cache/lru`) — concurrency tests, TTL tests, single-flight dedup tests.
- `internal/recovery` — deterministic state-machine tests driven by fake tickers/handshakes (no mock-clock framework; see §14 Tools).
- `internal/feed` — in-process tests for the dial loop, channel consumer, and process-delivery path; goroutine-leak guards via structural done-channel joins (`goleak` was never added — see §14 Tools).
- `internal/factory` — table-driven tests against captured XML samples for message + market builders.
- `internal/producer`, `internal/replay`, `internal/sport`, `internal/whoami` — per-manager unit tests with mocked api/cache deps.
- `gosdk` — integration tests stitching it all together.

## 6. Caching

Two cache flavors as decided:

### Per-event LRU caches (with TTL and shared flights)

For: `MatchCache`, `CompetitorCache`, `FixtureCache`, `TournamentCache`, `PlayersCache`.

```go
package cache

import (
    lru "github.com/hashicorp/golang-lru/v2/expirable"
)

type Loader[K comparable, V any] func(ctx context.Context, key K, locales []types.Locale) (V, error)

type EventCache[K comparable, V any] struct {
    lru    *lru.LRU[K, V]
    sf     Flights // shared flights; each records when it started
    loader Loader[K, V]
}

func (c *EventCache[K, V]) Get(ctx context.Context, key K, locales []types.Locale) (V, error)
func (c *EventCache[K, V]) Clear(key K)
func (c *EventCache[K, V]) Purge()
```

- `Get` returns the cached entry if all requested locales are present; otherwise calls `loader` (deduplicated as one flight per key) and merges fetched locales into the entry.
- `Clear` is the public invalidation hook (`client.ClearMatch(urn)` etc.).
- `Purge` is invoked on shutdown.
- Every cache value is a struct with explicit per-locale fields (see §7). All field access is mutex-protected within the entry — no partial-locking like the current code.
- Default capacity per cache: configurable, sensible defaults (e.g., 5000 matches, 50000 competitors). Default TTL: 12h to match current behavior.

### Message path: one timeout, shared flights, a breaker per endpoint

Two callers ask the API for the same entity: a public getter, which waits for
the answer and retries, and the feed message path, which builds the event of
every message on the session goroutine. A getter that waits for a failing API
delays only itself; the message path doing the same delays every message behind
it. The path therefore marks its context (`internal/apipolicy`) and bounds only
what it **waits** for; it does not change any request.

- **One timeout per message.** `BuildMessage` and `BuildUnparsableMessage` run
  under one 2 s context (`apipolicy.MessageTimeout`, a field of the factory so
  tests can shorten it) that every wait of the build shares: event parts,
  icons, market and outcome names, player names. A build that ends because its
  own timer fired, while the session is alive, trips the breakers of the
  endpoints its waits ended on (`apipolicy.NoteTimedOut`, recorded by
  `Flight.Await`); if no wait of a loader ended by the deadline there is no
  endpoint to blame and nothing is tripped.
- **Flights are shared and carry no mark.** Every load is a flight: one per key,
  run in its own goroutine under the owning cache's lifetime (so `Close` stops
  it), with the getters' retries and timeouts and the outer `lru.LoadTimeout`.
  A message that stops waiting leaves the flight running; it fills the cache for
  later messages and getters. A getter that joins a flight a message started
  gets the same answer it would get from its own.
  Every store of a flight is a commit of one lifetime owner (`lru.Lifetime`,
  shared by all caches of the client): `Close` cancels the flights and returns
  only after the commits that were running, and a flight that ends later stores
  nothing, so no flight stores into a cache once `Close` has returned.
- **One breaker per endpoint** (`internal/api/breaker.go`). The endpoints are
  the resource kinds of `apipolicy.Endpoint` (match summary, fixture, competitor
  profile, player profile, tournament info, market descriptions, variant
  descriptions, static descriptions, other); the client derives the endpoint of
  a request from its path, and each loader names the endpoint it asks. A breaker
  opens for 10 s, and again for another 10 s on every failed attempt that is
  the absence of an answer: a transport error or a timeout after sending, a
  429 (a rate limit refuses to answer for the whole client), a body that the
  transport cut off (a read error that is not the caller's own cancellation),
  and a message that waited its whole timeout on the endpoint (`Trip`). **An
  answer is about one resource; only a missing answer closes the endpoint.** A
  response that arrived complete never opens it, whatever it says: a 500, 502,
  503 or 504, a `SERVICE_UNAVAILABLE` envelope (on a 2xx or an error status), a
  body that cannot be decoded (`api.ErrBadResponse`), a response about another
  resource, a 404, any other 4xx. Those are failures of the key, which the
  loaders remember (below). A cancelled context, `ErrClosed` and local errors do
  not open it either. Request mutations (recovery, replay) do not feed it with
  their bodies. A healthy answer closes only the breaker of its own
  endpoint. There is no half-open probe: when the time ends, the next flight is
  the probe. Getters never read it.
  The cost of the rule is a full outage that answers fast (every request gets a
  complete 502 or 503): no breaker opens, so each key a message needs that is
  not remembered as failed starts a flight of up to `defaultMaxAttempts` (3)
  attempts. N new keys give about 3N requests, and each such message waits one
  round trip (its first failed attempt) before it goes on without the data. The
  per-key memory keeps a key from being asked again for 10 s. Opening the
  breaker when several distinct keys of one endpoint fail inside one window
  would cap this; it is not done here.
- **A failing key is remembered per key.** When a flight ends with an answer of
  the API that is a failure of the key (`api.IsKeyFailure`: a server error,
  an unreadable or misdirected body, a rejection other than not-found), the
  flight group remembers the key for 10 s (at most 4096 keys, oldest dropped);
  a message-path caller for it gets `ErrSkipped` without starting or joining a
  flight. A success of the key forgets it. Getters ignore the memory. The
  flights of a key that a message started also tell their waiters at the first
  failed attempt of the request (`apipolicy.WithAttemptFailed`, called by the
  client for each failed attempt that is going to be retried): a message waiter
  is released with `ErrSkipped` at once and the flight retries on for the cache.
- **Cache only while it is open.** A message gets what the caches hold (stale
  catalog rows included) and nothing else: an event that is not fully cached is
  nil, missing names are absent, and the build-failure WARN is throttled per
  kind.

The rule every loader that **coalesces calls onto a flight** follows, through
`lru.LoadCoalesced`, `lru.EventCache` and `LocalizedStaticDataCache` (not by
calling the flight group directly):

1. After the cache fast path, `lru.SkippedByGate(ctx, group, key, endpoint)`: a
   caller with the message mark returns `apipolicy.ErrSkipped` while the
   endpoint's breaker is open or the key failed moments ago, without starting or
   joining a flight.
2. Otherwise register on the flight (`lru.Flights`, which records each flight's
   start) and wait with `Flight.Await(ctx, endpoint)`. It ends with the flight,
   with the caller's own context, with `ErrSkipped` once the endpoint's breaker
   opens or the flight's first attempt has failed, and, for a caller with the
   mark, with `lru.ErrFlightTooOld` once the flight has run for the message
   timeout, however late the caller joined (the flight-age rule is what covers
   a key that has no failed attempt to report: a request that hangs). A wait
   that ends because the message's own time ran out records its endpoint.
3. A context without the mark (getters, flights, preloads, ticker refreshes)
   ignores the breaker and the flight age. The flight itself runs under the
   cache's lifetime, never under the caller's context, so the mark does not reach
   its requests.

`Clear` forgets the flight of one key (`Flights.Forget`); tombstones and the
purge generation discard what an older flight loaded. A message that finds a
catalog entry complete but past its age serves it and starts the refresh in the
background (`lru.StartCoalesced`); getters keep the blocking refresh with the
stale fallback. The market catalog backoff `refreshFailedAt` (30 s) holds for
messages too: a locale inside it is not counted as expired (`expiredLocales`),
so a failing refresh is not retried per message either.

What a client notices is documented in the README ("When the REST API is down"):
a healthy API slower than about 250 ms per request may deliver the first messages
of a new match without the event, and `WithPreloadLocales` keeps the market
catalog out of that build.

### Static-catalog caches (map + RWMutex)

For: base `MarketDescriptionCache` (everything the bulk catalog returns — see the correction under "Variant / dynamic market descriptions" below), `MarketVoidReasonsCache`, `MatchStatusDescriptionCache`, `SportsCache`.

Each catalog cache implements this pattern directly (per-locale maps under an
RWMutex, loaded lazily per locale). An earlier shared `StaticCache[K, V]`
generic sketched here was built but never wired in, and was removed as dead
code — its loader ran under the entry mutex (uncancellable waiters), it
returned internal maps by reference, and its loaded flag was permanent, the
exact staleness class the shipped caches fixed with the expiring catalog
marks below.

- Loaded per locale on first access; subsequent reads hit the map under RLock.
- **The loaded-per-locale mark expires** (`defaultCatalogTTL`, 12h), so the catalog is re-fetched at most once per window. It was originally permanent for the process lifetime, which meant each catalog was downloaded exactly once and anything **added or renamed upstream** stayed invisible to a long-running consumer until it restarted — a new market, a new sport, or a new tournament for an existing sport. `SportCache` applies the same window to its per-sport tournament lists (`LocalizedSport.tournamentsLoadedAt`), and refreshing those **replaces** the tournament set rather than merging it, so a tournament removed upstream also disappears.
- Making a once-per-process load **recurring** brings two concurrency obligations that a load-once flag hides, and both apply to any future cache converted this way:
  - **Coalesce the refresh.** Every caller that finds the data stale at the same instant would otherwise issue its own fetch — a thundering herd on each expiry, rather than the single first-load race a permanent flag allowed. All refresh paths go through `lru.LoadCoalesced` with a generation-prefixed key.
  - **Make the commit monotonic.** Replacement plus expiry opens a lost-update window that neither opens alone: concurrent post-expiry refreshes can complete out of order (different locales are different flight keys, so coalescing alone does not serialize them), and an earlier-started fetch finishing last would reinstall its older snapshot and stamp it fresh — serving data already known to be superseded for a full window. A snapshot no newer than the committed one is rejected, and the freshness stamp only ever advances. Same discipline as the producer cursors.
- `LocalizedStaticDataCache` is deliberately outside this scheme: it already refreshes every loaded locale from a 24h background ticker (`timerTick`), which solves the same staleness problem by a different mechanism, including an atomic per-locale replace that drops ids absent from the fresh response.
- The catalog refresh is a **replace, not an accumulate**: each bulk load reconciles per locale — entities the complete response no longer carries lose that locale, and entries with no usable data left are dropped (`reconcileBulk` / `reconcileCatalog`). An empty-but-successful response carries no removal authority (indistinguishable from a broken one), and stores are additionally ordered by a per-locale monotonic fetch cursor so a stale pre-clear flight finishing after a newer one cannot overwrite fresh rows or resurrect reconciled-away entries.
- **No `sync.Once`.** Failed loads (network error, 5xx) reset `loaded=false` so the next access retries. `sync.Once` is a footgun here — a transient failure would otherwise poison the cache forever.
- `Clear` resets the entry for that locale, forcing a refresh on next access.
- No size limit — these catalogs are small (hundreds of entries).

### Variant / dynamic market descriptions (LRU, not static)

**CORRECTED — this section as originally written was the source of a production defect.** It claimed that *any* description carrying a variant is outside the static catalog, and the implementation followed by routing on "does the key have a variant string". That is false: a large minority of the bulk catalog carries a **static** variant. The live test-env catalog is 229 rows, of which **47 carry a variant and all 47 are static** (`way:*`, `best_of:*`, `best_of_games:*`, `best_of_rounds:*`, `gnr:*`, `mr:*`, `st:*`); it contains **zero** `od:dynamic_outcomes:` rows. Putting those 47 in a 12h-TTL LRU made them unrecoverable once they expired, because the by-id refill path short-circuits on the already-loaded locale flag — consumers dropped every odds change carrying such a market ~12h after each restart.

The split is by **provenance**, not by key shape:

- **Bulk catalog** (`/descriptions/{locale}/markets`) — plain rows *and* static variants. Permanent map, no eviction, restorable only by another bulk load.
- **Per-variant endpoint** (`/descriptions/{locale}/markets/{id}/variants/{variant}`) — the `od:dynamic_outcomes:` family only. This is the genuine unbounded long tail (one entry per `(marketID, variant, locale)` tuple, `variant` encoding things like `mapnr=1`, `setnr=3`), and it is the only family safe in a bounded LRU: its by-id miss re-fetches that single key and is not gated on the loaded-locale flag. Bounded LRU + singleflight, same shape as the per-event caches. Default capacity: 5000 entries.

The loaded-locale mark itself also expires (`marketCatalogTTL`, 12h). It was permanent for the process lifetime, so the bulk catalog was downloaded exactly once and markets added or renamed upstream never appeared until restart.

### Cache invalidation triggers

- **Public methods** on `Client`: `ClearMatch`, `ClearTournament`, `ClearCompetitor`, `ClearPlayer`, `ClearMarketDescription`, `ClearMarketVoidReasons`. Parity with .NET/Java.
- **Auto-invalidation** on `FixtureChange` feed message: clears the affected match cache entry. Existing behavior, kept.
- **TTL eviction**: per-cache TTL (`lru.TTL`, no background goroutine): an expired entry is never returned, is evicted when read, and every insert also sheds up to four expired entries from the least recently used end, so entries nobody reads again do not sit at the size cap.
- **LRU eviction**: per-cache size cap.

## 7. Localization

### Configuration

```go
gosdk.WithDefaultLocale(types.EnLocale)
gosdk.WithPreloadLocales(types.EnLocale, types.RuLocale, types.DeLocale)
```

`WithPreloadLocales` controls which locales the SDK fetches eagerly when warming static catalogs (sports, market descriptions). Per-event entities are still fetched lazily per locale on first request.

### Locale enum expansion

Current Go enum: `EnLocale`, `RuLocale`, `ZhLocale` (3 values).

New enum matches .NET/Java's 12: `en`, `br`, `de`, `es`, `fi`, `fr`, `pl`, `pt`, `ru`, `th`, `vi`, `zh`. The constant names follow current `XxLocale` convention (e.g., `BrLocale`, `DeLocale`, …). The `Locale` type itself stays a string alias so values can be added without recompiling consumers.

### Per-call locale plumbing

Every public query method takes `locales ...types.Locale` (variadic, defaults to configured default if empty):

```go
match, err := client.Match(ctx, urn)                              // default locale
match, err := client.Match(ctx, urn, types.RuLocale)          // explicit
match, err := client.Match(ctx, urn, types.EnLocale, types.RuLocale)  // multi
```

Inside the cache, `Get` is called with the requested locale slice. If any requested locale is missing from the entry, the loader fetches *only the missing locales* (one API call per missing locale, deduplicated across concurrent callers via singleflight).

### Entity / message accessors are pure data — no hidden I/O

This is the resolution to a fundamental tension: `match.Name(locale)` cannot accept a `ctx`, but it must not perform synchronous I/O without one. We resolve it by making accessors pure-data:

- `client.Match(ctx, urn, locales...)` — performs I/O (fetches missing locales), returns a `Match` whose internal cache is populated for the requested locales.
- `match.Name(locale)` — returns the cached value as `Optional[string]`. Returns `None` if the locale wasn't requested at fetch time.
- Same pattern for `Tournament`, `Competitor`, `Player`, `Sport`, etc.

**v2.x reshape** — every locale-keyed string accessor returns `Optional[string]`. This unifies the previous `string` (silent "" on miss) and `*string` (nil on miss) idioms into one. Use `.ValueOr("")` for the always-string ergonomics, `.Get()` to detect "not loaded" explicitly. Migration code that needs strict-error semantics:

```go
name, ok := match.Name(types.RuLocale).Get()
if !ok { return fmt.Errorf("missing locale ru for match %s", match.ID) }
```

For feed messages (`OddsChange`, `BetSettlement`, …) the same rule applies: messages contain market descriptions for every locale in `WithPreloadLocales(...)`. **At message-decode time, the SDK eagerly enriches each market on the message with the corresponding market description from the cache for every preloaded locale.** This makes `market.Name(locale)` an in-memory lookup with no possibility of blocking or I/O. Reading a market in an un-preloaded locale returns `None`; the consumer must call `client.MarketDescription(ctx, id, variant, locale)` first to prime the cache (and only future messages will pick up that locale — already-decoded messages don't retroactively enrich).

```go
// Sample usage with explicit prefetch:
match, err := client.Match(ctx, urn, types.EnLocale, types.RuLocale)
ru := match.Name(types.RuLocale).ValueOr("")  // cached → instant
de, ok := match.Name(types.DeLocale).Get()    // ok == false (not preloaded)

// Sample feed-message usage:
cfg := gosdk.NewConfig(token, env, gosdk.WithPreloadLocales(types.EnLocale, types.RuLocale))
// ... in message loop ...
markets := oddsChange.Markets()              // OddsChange.Markets() — no locale param (matches existing protocols)
name := markets[0].Name(types.RuLocale).ValueOr("") // locale lives on the per-market accessor; cached at startup → instant; never blocks
```

This differs from .NET's "sync fetch on demand" but is the right Go idiom: synchronous I/O without `ctx` from a hot message-processing goroutine is a deadlock waiting to happen. Migration cost: callers that want non-default locales must enumerate them up front. Documented in `MIGRATION.md`.

## 8. Lifecycle & cancellation

### Construction

`gosdk.New(ctx, cfg)` — API/cache/producer setup only. **Does NOT touch AMQP.** API-only usage (e.g., a CLI that reads market descriptions) succeeds even when the message broker is unreachable.

1. Validate config.
2. Construct logger from config.
3. Construct HTTP API client.
4. Fetch BookmakerDetails (one call, blocking).
5. Construct producer manager. *(Superseded during implementation:
   the producer CATALOG fetch happens on the connect path —
   `producerManager.Open` inside Connect/first Subscribe — not at
   construction; an API-only client that never connects performs no
   producers fetch.)*
6. Construct caches; warm static catalogs for every locale in `WithPreloadLocales(...)`.
7. ~~Spawn recovery state-machine goroutine per active producer in
   **dormant mode** … Actors arm themselves on the first AMQP-related
   event.~~ **Superseded:** no dormant-actor lifecycle exists.
   Construction stores an UNOPENED `recovery.Manager` placeholder (so
   the atomic handle is never nil) but starts NO goroutines and NO
   actor; the manager is OPENED on the connect path only (see §11), which
   builds the one recovery actor over the active-producer catalog (a
   later producer gets its track on its first fact). The design GOAL this
   step encoded still holds: API-only clients stay completely quiet —
   achieved by not creating recovery machinery at all until Connect.
   A producer's alive inactivity counts from the opening of the feed.
8. Return `*Client` ready for API/cache calls.

If any step fails, partial state is torn down and an error is returned.

### Connecting to the message broker

Two paths:

- **Explicit:** `client.Connect(ctx)` opens AMQP, registers `NotifyClose`, spawns the reconnect goroutine. Useful when you want fail-fast at boot.
- **Lazy:** the first `client.Subscribe(...)` call opens AMQP if not already connected. The most common path for a typical feed consumer.

Connect is **NOT** `sync.Once`. A failed first `Connect(ctx)` (e.g., broker unreachable, transient DNS error) must not poison subsequent attempts. Implementation: a small state machine guarded by a mutex, with three states (`notConnected`, `connecting`, `connected`) and `singleflight` deduplication for concurrent callers:

- Concurrent `Connect`/`Subscribe` calls during `connecting` all wait on the same in-flight attempt and observe the same outcome.
- On success, state moves to `connected`; further calls are no-ops returning `nil`.
- On failure, state returns to `notConnected`; the next call retries from scratch.
- Once `connected`, the reconnect goroutine handles transient drops; `Connect`/`Subscribe` never re-enter the connect state machine.

### Close

**Shutdown starts once; waiting is per-call.** This separates two concerns the older "wrapped in `sync.Once`" design conflated: who triggers cleanup vs. who waits for it. The trap with `sync.Once` is that a first caller with a tight deadline returns `ctx.Err()` while a second caller returns `nil` immediately — making it look like cleanup completed when it didn't.

Implementation:

```
type Client struct {
    closeOnce sync.Once
    closed    chan struct{}   // closed by the shutdown goroutine when cleanup is done
    closeErr  error           // written by runShutdown BEFORE close(closed); read by callers AFTER <-closed
    // ...
}

func (c *Client) Close(ctx context.Context) error {
    c.closeOnce.Do(func() {
        go c.runShutdown()  // exactly one shutdown sequence ever runs
    })

    // Fast path: if shutdown already completed, return its result immediately,
    // even if ctx is already cancelled. Completed shutdown always wins over ctx.Err().
    select {
    case <-c.closed:
        return c.closeErr  // safe: close(closed) provides the happens-before edge
    default:
    }

    // Otherwise wait for whichever happens first. If the runtime picks the
    // ctx.Done() branch in a race where both are ready, re-check c.closed
    // before returning ctx.Err() — completed shutdown still wins.
    select {
    case <-c.closed:
        return c.closeErr
    case <-ctx.Done():
        select {
        case <-c.closed:
            return c.closeErr
        default:
            return ctx.Err()
        }
    }
}
```

What `runShutdown()` does:
1. Cancel internal context (cancels all subscriptions, recovery actors, reconnect goroutine).
2. Wait for all internal goroutines to exit via a `sync.WaitGroup` —
   independent of any CALLER's ctx, but bounded by the shutdown WORK
   budget (`WithShutdownTimeout`, see "Shutdown work budget" below;
   this sentence originally said "no external deadline", which
   described caller-independence but contradicted the budget section —
   the budget is the authority).
3. Close AMQP channels and connection.
4. Purge caches.
5. Write any cleanup error into `closeErr` (plain field write).
6. `close(c.closed)` — this acts as the synchronization barrier: every `Close(ctx)` caller that observes `<-c.closed` is guaranteed to see the final value of `closeErr` per Go's memory model. No atomic or mutex needed because `closeErr` is written exactly once before the channel close, and read only after.

Properties:
- Exactly one shutdown sequence ever runs (idempotent in the strong sense).
- A `Close(ctx)` caller with a tight deadline returns `ctx.Err()` — but the shutdown is still progressing in the background.
- A subsequent `Close(ctx)` with a live or longer-deadline context waits on the same `closed` channel and returns the real terminal result, not a fake `nil`. If shutdown has already completed by the time `Close(ctx)` is invoked, even an already-cancelled context returns the recorded terminal result — the fast-path check at the top of `Close(ctx)` makes "completed shutdown always wins" the rule. If shutdown is still in progress and `ctx` is already cancelled, the call returns `ctx.Err()` immediately (no point waiting on a deadline that's already past).
- Once `closed` is closed, further `Close(ctx)` calls return immediately with the recorded `closeErr` (commonly `nil`).
- `Subscription.Close(ctx)` follows the same pattern: shutdown starts on first call, every call waits on its own ctx for completion.

#### Shutdown work budget

`runShutdown` runs in its own goroutine spawned by `Close`; the caller's `ctx` (passed to `Close`) bounds the caller's *wait*, not the shutdown work itself. The work is rooted on `context.Background()` because the goroutine outlives any caller — but the shutdown still needs an upper bound so a stuck broker can't keep the Client alive forever. That bound is **shared across session-close and broker-close** so the cap applies to total work (not per-step), and it is configurable via `WithShutdownTimeout(d)` (default 5s). The same value also applies to:

- The two partial-init rollback paths inside `Connect` (recovery-open or alive-session-open failure rolls back the AMQP connection, capped at the same budget).
- `Subscription.runShutdown` — session-close + pump-drain wait share the same ceiling.

This consolidates what was previously three independent 5-second `time.Second` literals into one shared, user-overridable knob.

### Subscriptions

`client.Subscribe(ctx, opts...)`:
- Creates an AMQP queue + consumer, spawns a goroutine that fans out messages to the subscription's channel.
- The caller's `ctx` bounds SETUP only (lazy-connect dial, channel/queue topology). The subscription's own lifetime context derives from the client's internal context with the caller's cancellation severed (`context.WithoutCancel`) — cancelling the Subscribe ctx after Subscribe returns does NOT terminate the subscription. Deliberate: a caller wrapping Subscribe in `context.WithTimeout` for setup fail-fast must not have that timeout silently kill the live subscription moments later. Termination is explicit: `sub.Close(ctx)`, `client.Close(ctx)`, or a terminal error.
- All channel sends use `select` with the derived lifetime ctx.
- Subscription exposes `Sub.Done() <-chan struct{}` and `Sub.Err() error` modeled on `context.Context`. `Done()` closes when the subscription terminates for any reason (graceful close, client.Close-abort, terminal error); `Err()` returns the cause (`nil` for graceful close, non-nil for error termination). Composes well with consumers' own select loops.

**Two distinct termination paths — different semantics, on purpose:**

| Path | API | Behavior |
|---|---|---|
| **Graceful** | `Subscription.Close(ctx)` | Stops accepting new deliveries; waits for the in-flight delivery to complete its decode + admit-to-buffer + ack cycle; drains the in-process buffered channel until consumers have read all admitted messages or the `WithShutdownTimeout` budget expires; then closes `Messages()` channel and `Done()`. `Err()` returns nil. Use this when you want a clean shutdown with no in-flight loss. The supplied `ctx` bounds only the CALLER'S WAIT — if it expires first, `Close` returns `ctx.Err()` while the drain continues in the background (call `Close` again with a fresh ctx to rejoin it); the caller's cancellation deliberately does not abort the drain, because buffered messages were already ACKed on admission and exist nowhere else. Only the budget expiring discards the remaining buffer, with `Err()` returning the deadline error. |
| **Abrupt** | `client.Close(ctx)` called OR terminal error (the Subscribe `ctx` does NOT terminate a live subscription — it bounds setup only) | Subscription terminates immediately. The currently-in-flight delivery (if any) is `Nack(requeue=false)` rather than acked — see §AMQP backpressure failure handling below. Buffered messages already admitted to `Messages()` channel remain readable until the consumer stops reading or the channel is closed. `Err()` returns the abort cause or terminal error. Use this for emergency shutdown. |

**Note:** abrupt termination may drop the single message currently being processed (between AMQP delivery and channel admission). Buffered messages already in the `Messages()` channel are still visible to readers until the channel closes. Consumers that need zero-loss shutdown should call `Subscription.Close(ctx)` with a generous deadline before calling `client.Close(ctx)`.

**`MIGRATION.md` MUST call this out plainly:** `client.Close(ctx)` is **abrupt** for active subscriptions — it cancels the internal context, which terminates every subscription via the abrupt path (Nack on the in-flight delivery, no drain). Consumers that want graceful drain MUST call `sub.Close(ctx)` on each subscription **before** calling `client.Close(ctx)`. The recommended shutdown idiom:

```go
// Graceful shutdown: drain subscriptions first, then close the client.
// Fresh bounded ctx PER lifecycle call (doc.go guidance) — a drain that
// consumes its budget must not start client shutdown with an expired
// deadline.
drainCtx, cancelDrain := context.WithTimeout(context.Background(), 30*time.Second)
_ = sub.Close(drainCtx)
cancelDrain()
closeCtx, cancelClose := context.WithTimeout(context.Background(), 10*time.Second)
_ = client.Close(closeCtx)
cancelClose()
```

This is the single most common migration footgun for consumers used to the old `feed.Close()` shape — the migration guide must show this idiom prominently.

### AMQP backpressure & ack policy

**Manual ack (internal).** The SDK calls `channel.Consume(..., noAck=false, ...)` and acks each delivery itself, **after** its decoded message has been admitted to the subscription's configured public buffer (`WithSubscriptionBuffer`) — the ack closure travels with the message through the pipeline (consumer → session → subscription pump) and fires at the pump's successful `Messages()`-buffer send, or at the session when it terminally consumes/drops the delivery itself (alive handling, out-of-scope producer filtering). Nothing between broker and public buffer is ever acked early: the intermediate hops are UNBUFFERED, and a delivery abandoned mid-pipeline by an abrupt shutdown simply stays unacked. Note what "unacked" buys here: the queue is exclusive and auto-delete, so it is deleted with the channel and an unacked delivery is NOT redelivered to a replacement subscription — it is simply not acked-and-lost-from-view; the gap is closed by recovery, not by the broker. Users never see an `Ack`/`Nack` API — manual ack is implementation detail.

Why this matters: AMQP's `prefetch` setting bounds **unacked** deliveries. With the current SDK's auto-ack (`noAck=true`), the broker considers every delivery acked the instant it leaves the broker, so `prefetch` is meaningless and there is no broker-visible backpressure. The new SDK's internal manual-ack makes `prefetch` actually function — unacked-from-broker count is bounded by it, and a stalled consumer applies true broker-level backpressure.

**Message flow with the corrected ack model:**

1. RabbitMQ delivers up to `prefetch` (default 1000) **unacked** messages to the SDK.
2. SDK consumer goroutine reads from the AMQP delivery channel, decodes the message, and pairs it with an ack closure for its delivery.
3. The envelope flows through the unbuffered consumer→session and session→pump hops; the session builds the public message.
4. The subscription pump sends the built message into the subscription's configured public buffer (`Messages()`); once that send succeeds, the ack closure fires `delivery.Ack(false)`. The slot becomes available for the next prefetch. (Messages the SDK terminally consumes itself — alive/snapshot bookkeeping, disabled/out-of-scope producers — are acked at that drop point instead.)
5. If the subscription buffer is full (consumer stalled), step 4 blocks and the pump emits the slow-consumer warning once per detection window. The delivery — and everything queued behind it — is not acked. After `prefetch` deliveries pile up unacked, the broker stops sending more to this consumer.

This means a slow or stalled consumer applies backpressure all the way to the broker, bounded by `prefetch`. No in-SDK dropping. If the consumer remains stalled long-term, the broker side may queue messages or close the connection per its own configuration — but the SDK has done its part.

**Failure handling:**

- **Decode failure** → the delivery is admitted as an `Unparsable` message. Under `ExceptionStrategy` `Catch` it reaches the consumer like any message and is acked on public-buffer admission (we'd never decode it correctly on retry). Under `Throw` the subscription terminates and the delivery stays unacked — the session never handled it.
- **Gzip body** → a delivery whose AMQP content encoding is `gzip` (case-insensitive, white space trimmed) is decoded in `processDelivery` before the XML decoder, the raw message and replay see it, so they all work on the decoded bytes. Exactly one gzip member with nothing after it, decoded size within the 8 MiB message size limit (at most that many plus one byte are ever inflated); any other content encoding leaves the body untouched. A body that breaks these rules takes the decode-failure path above (same event, ack and log level), with a log reason that never holds the body; both sizes are checked: received over the limit is not decoded and keeps the first 64 KiB of the bytes as received; decoded over the limit keeps the first 64 KiB of the decoded bytes (what a plain body over the limit retains); any other failure keeps the bytes as received. The log line of a gzip body that cannot be decoded holds the route, the size received and the reason, nothing of the body; once decoded, its log lines are those of a plain body (bounded escaped preview of the decoded bytes, plus the size received), and an error derived from a body is cut to a few hundred bytes. Limits: a gzip header name or comment over 511 bytes (the standard library reads it into a 512-byte buffer) is refused as unparsable; the 8 MiB limit is on bytes, not on the number of XML elements, so a body within it with a very large number of elements costs the memory of decoding it, plain or gzip - the feed is trusted not to send one.
- **Graceful subscription close** (`Subscription.Close(ctx)`) → finish the in-flight decode + admit cycle for the current delivery; stop accepting new deliveries; drain the pipeline and the in-process buffer to consumers (up to the supplied `ctx` deadline) — acks fire as each drained message reaches the public buffer. No `Nack`. See §Subscriptions for full graceful-close semantics.
- **Abrupt cancellation** (caller `ctx` cancelled, `client.Close(ctx)`, terminal error) → the delivery in the consumer's hand is `Nack(requeue=false)`; deliveries parked deeper in the pipeline are simply never acked. Neither is redelivered anywhere: the exclusive auto-delete queue is deleted with the channel, so an unacked delivery is lost from the broker along with the queue — "unacked" only means it was never acked-then-lost-from-view. We don't requeue, because the SDK's own recovery mechanism (snapshot/event recovery) is the authoritative gap-filler; double-delivery from broker requeue would be noise. Already-buffered messages on `Messages()` remain readable (they were acked on admission), and recovery covers the gap the deleted queue left.
- **Connection or channel drops** → the exclusive auto-delete queue is deleted with its channel — with the whole connection, or alone on a channel-level exception — so unacked deliveries AND everything published until the consumer re-binds are lost from the broker; nothing is redelivered. At the moment of loss — detected by a per-channel watcher on `NotifyClose`/`NotifyCancel`, so a consumer parked behind a slow reader reports no later than any other — the consumer tells the recovery manager (`OnFeedChannelLost`, with the lost session's id). The machine opens a gap in that session's lane from its **checkpoint** (what the session finished, so what its queue still held is covered too), takes the session's producers down with `ConnectionDown`, and gives up a recovery that waited for this session's `snapshot_complete`. Nothing is asked for those producers until the consumer has re-declared and re-bound its queue (`OnFeedChannelRestored`): a replay published before the queue exists routes nowhere, and its `snapshot_complete` with it. The next alive of the producer then starts a recovery from the oldest open gap. A fact that reaches the actor before the loss notice cannot move the gap's start past the loss: a checkpoint moves only with what the session finished, and the notice is an essential fact that is handled before any sample posted after it. The SDK's own alive channel is no session of the actor's: losing it alone opens no gap, and a connection drop reaches every session's channel. The alive-based inactivity check alone would miss any connection drop shorter than `MaxInactivity`, and would never notice a single channel's loss while alives keep flowing on another. Consumer-visible message-id dedup is not a goal.

**Configurable knobs:**

- `WithAMQPPrefetch(n int)` — broker-side prefetch. Default 1000, accepted range 0..65535 (AMQP carries the count as uint16).
- `WithSubscriptionBuffer(n int)` — internal channel buffer. Default 256, max 2^20.
- `WithStaleMessageLimit(d)` / `WithStaleMessageWindow(d)` — the safety net's thresholds: a subscription whose live messages stay older than the limit (default 2 min, > 10 s, ≤ 24 h) for the window (default 1 min, ≥ 1 s, ≤ 24 h) has its AMQP channel replaced once the recoveries asked for first, one for every enabled producer it receives, are accepted. The net starts only when every one of those producers can be asked for now: one that is silent, in backoff, mid-recovery, has a gap open or is held back by another subscription's missing queue holds it back, and a recovery of the net's that ends before the reset cancels it. Only a refusal, a timeout, a disabled producer and the checks at the last acceptance count as failures of the net's (counter and one warning with the reason); a recovery given up, the subscription's own `snapshot_complete` and a lost queue or connection cancel without counting, the loss without the backoff too. A disabled producer among those asked is the reason reported, with the count, on every path that cancels with the backoff. A reset drops up to `WithAMQPPrefetch` prefetched messages, which the recovery repeats. A subscription whose backlog (its checkpoint of an enabled producer) reaches past the producer's stateful recovery window, or within eleven minutes of its edge (ten, at most half the window, plus the one minute after the window's start where the recovery after the reset starts, at most a quarter of the window; with a window of four minutes or less that is three quarters of the window, and a backlog of such a producer is reset only when it began within the last quarter of the window before the producer's clock, 15 seconds for a window of a minute), is not reset (the recovery could not repeat what the reset would drop) but logged as lagging. The client's pending recovery timestamp is not part of that check; but the last acceptance makes no reset when the start of a recovery the net asked for (the earlier of that timestamp and the checkpoint, clamped) lies within those eleven minutes of the window's start, and the recoveries finish on the existing queue.
- A session drops every delivery of a producer the client has disabled and acks it, so a recovery's messages and its `snapshot_complete` that arrive then never reach the client. The session tells the recovery actor, once per request for the messages (the ones that carry a request id; a live message says nothing) and always for the `snapshot_complete`, which is followed by the completion as usual; the recovery then does not count as delivered to that session, and this is acted on when the machine handles the report, not when the recovery ends: the session's lane gets, at once, a gap that starts at the earliest of where the recovery started (a full snapshot, the zero time, is the earliest), where the producer's own gap started if the recovery covered it, and where the session's own gap started, merged with the one it had (the reset's mark and where a loss began are kept, a pending reset's mark is cleared), with a number later than anything the recovery covers; the session is taken out of the recovery, which no longer waits for its `snapshot_complete` (its own marker, a duplicate or a lost channel then change nothing for it, a reset of its own that asked for the recovery is cancelled, and when it was the last one awaited the recovery ends as when the last one closes, counting no failure); the checkpoint does not move; an enabled producer is put down for the gap (a producer disabled at the report is put down once it is enabled: at its next alive, before any request of it, or at the first tick, so it is never asked for again while it says it is up) and asked for again once it can be (no failure, no backoff), up when that one completes; with several sessions only those that dropped it keep a gap. A report handled after the recovery already ended without reaching the session (its channel lost, its deadline, a refusal) leaves the same gap: the recovery keeps, after it ends, where a session that dropped it asks again from and which sessions it had not reached, until a later recovery of the producer reaches that session (its `snapshot_complete`), which gave it the same state as of a later time; a report after that changes nothing. A recovery or event recovery that a session was taken out of is remembered however it ends, so what it still has on its way puts off the deadline of the one asked after it. The producer's own gap, when the dropped recovery covered it, is a loss of the session's lane from then on: a start the client sets for a producer that has not recovered yet never moves the gap past it. An event recovery ends for that session at once: the sessions still awaited go on, and with none left it ends as failed. A report counts only from a session still open that has not yet supplied its `snapshot_complete` for that request, also while the session's reset is under way: its gap then goes back to where the dropped recovery began, and the reset's gap merges with it. The recovery actor queues a report only for a request of that producer it still remembers, in flight or ended, and only one per session and request (a request that was never asked for, is forgotten or is another producer's is dropped at admission); the session remembers the last eight request ids it reported per producer. A producer that is down when its gap ends while the client has it disabled (a session closed, a request refused, or a completion the machine handles after the client disabled it) is left as it is then. The producer manager counts each change of a producer's enabled state (its enable epoch); an alive carries the epoch the session read in one reading with the enabled check that let it through, and the tick's bring-up of a producer with nothing missing counts only an alive of the producer's current epoch, so a disabling nobody in the machine saw still voids the alives before it. A recovery that completes brings the producer up as before, whatever the alive that asked for it said. A tick of the recovery actor first handles the essential facts already queued when it fired, and only those, so a deadline is not judged before a report of dropped messages that was waiting; a close signalled meanwhile stops that drain, and the tick is then not handled.
- **The disabled period is recovered.** The machine reads a producer's enabled state and enable epoch in one reading (`seeEnabling`, `producerCatalog.enableState`) before each message or session alive of the producer it handles moves a checkpoint, at each completion, before a start the client sets (`rewind`, whose `reseed` moves the gap and the checkpoint of a lane that has not recovered yet, capped at the producer's now as the setter's goroutine read the clock when the client set it, `factRewind.at`, not as the actor handles it: a client may disable the producer right after that reading, and what the producer sent after the client set the start the client cannot have had, a start up to a minute ahead included; a start that is the first fact about a producer learns its track at that reading, `learn`, so its lanes take the start capped there), before each request, before the producer is told up (`markUp`), at an alive of the alive channel (`aliveOfEpoch`, before `downForWhatIsMissing`, so the producer is told down once, for the cause the gaps give it), at the safety net's trigger (`trigger`, for every producer the session receives, so the gap of a disabled period holds the net back through the open-gap check) and at its last acceptance (`lastAcceptance`, so that gap vetoes the reset through the open-gap check), at a session's open and at each tick, and acts on a change since the last reading; the first reading, and every reading before the start, only sets where the count starts. `seeEnabling` returns the state that reading found (false for one that fails), and the decision of its caller goes by it, never by a second read of `catalog.enabled`, which could find the producer enabled with the gaps of that enable not opened yet: the tick takes the disabled branch on it (no silence judged on the alives before a disable), `maybeRequest` asks for nothing on a reading that found the producer disabled, and `markUp` tells the producer up only when its reading found it enabled and, the epoch reconciled, no gap keeps it down; a completion whose bring-up opened the gaps of a disabled period asks for them at once. After the start, every good reading that finds the producer disabled gives each lane with no disabled start its `lane.start()` as one (`rememberMissingDisabledStarts`): the first reading after the start of a producer disabled before it, and the first after a lane opened while it is disabled, both before a start the client sets can reseed the lane. A reading that fails after the start (`unknownEpoch`), also before the first good one, is a possible disable: each lane remembers its start as at a disable before whatever read it moves the lane (`track.epochUnread`), and the next good reading decides: a change since the last good one keeps the earlier start for the gap of the enable; no change forgets it (`forgetUnreadStarts`), unless that reading found the producer disabled, whose disabled starts stay. A change to disabled remembers each lane's disabled start (`lane.disabledFrom`): `lane.start()` (the checkpoint, or the earlier late start), the earlier one after a disable already remembered. It lowers the resume point while it is set (`resumePoint`). A change, or a reading that finds the producer disabled (the first after the start among them, `connectionUp`'s in the start's own fact, for a producer disabled before it), after the start and before the producer's first alive, is a disable the SDK cannot place on the producer's clock yet (`disabledBeforeFirstAlive`, `track.disabledUnclocked`), and so is a lane `learnedLate` places at the registration: until that alive the published resume point is the zero time, a full snapshot, whatever start the client set (`publishResumePoints`), or, with an initial snapshot interval, the start a cold start asks from, the interval counted back from the clock's reading at the feed's start (`track.coldStart`, set by `start` for the producers it has and by `addTrack` for one the machine learns later, also from a disabled alive alone; or the point itself where that is earlier), since a restart reads the zero time as a cold start that asks only the interval back from its own now; both also for a producer disabled before the feed opened and never enabled since, as a producer whose clock runs behind the SDK's stamps what it sent after the disable before the SDK's time of it, by however far behind it runs; a start a few seconds before the SDK's time of the disable lies after what a producer a minute behind sent once disabled, and a restart from it skipped that. The disable keeps a reading of the SDK's clock no later than it (`track.disabledAt`: the clock read before the last good reading, `track.readAt`, or at the start), and each alive until the first recovery is asked for takes what the lanes hold after the producer's now at that reading back to it (`clockDisable`), never raising anything, so the recovery of the disabled period and the resume point published after that alive are no later than the producer's time at the disable. A change to enabled, also a disable and an enable between two readings, remembers them too, then gives each lane a gap from its disabled start, or from its start then for a lane opened while the producer was disabled (`enabledAgain`): joined with the lane's open gap, which keeps the earlier start and takes a new number, so a recovery in flight (asked before the disable, as of its request) does not cover it; `lane.lose` keeps it from a start the client sets later. A genuine late start the lane kept through the disable joins that gap (`gap.fromLate`, `gap.lateFrom`), with the starts of the recoveries it reaches back past (`lane.lateAsked` into `gap.asked`, so the recovery asks from no later than the earliest still inside the window) and its repeat (`lane.repeat` into `gap.repeat`), and leaves the lane, so the one recovery covers both, from the earlier start, and counts as the producer's recovery of what lateness may have dropped (`request` sets `track.delayNotBefore`); a lane late again after the enable takes a new late start, whose recovery waits for that interval. A lane that had taken nothing when the producer was disabled therefore asks from the seed it had then (a full snapshot, when that was the seed), and a later start the client sets while the producer is disabled has no effect on it: over-recovery, intended, never a loss. The producer goes down for the gaps (`gapCause`: `causeEnabledAgain`, "disabled and enabled again", public reason Other, unless the producer's own gap or a reset's gap in any session's lane is open, which keep their causes, in that order), and the recovery is asked for through `maybeRequest`, so the backoff, the deadlines and the window clamp apply. A producer no session receives is left alone. A session's open (`factOpened`) carries the reading of the state and epoch of each producer of the catalog in its interest, also of one not active when the feed opened, taken as it registered, before its consumer starts (`actorCatalog.enableReadings`, from `AvailableProducersCached`, which leaves out an entry whose scope the SDK does not know and lists the others); a producer with no reading there (one the catalog did not have then) is judged by the machine's reading at the open alone, with no change owed since the registration; the session keeps its registration's clock and readings (`session.openedAt`, `session.registered`) for a producer the machine learns later (`addTrack`, which reads the producer's state once after the clock its lanes start at): its lane there (`learnedLate`) starts no later than where the session registered, unless both the registration's reading and the machine's show the producer enabled with the same epoch, and has its start as its disabled start when the producer reads disabled or its reading fails; a point a lane takes by the SDK's clock before the producer's first alive (the registration in `learnedLate`, the cap in `reseed`, the start of a lane `addTrack` gives) keeps the earliest such reading and the latest point placed so (`placedUnclocked`), and each alive until the first recovery is asked for takes what the lane holds in between back to the producer's clock at that reading (`clockLanes`), never raising anything; the lane made at the open is judged against the machine's reading then (`missedToggle`): an epoch moved since the registration (or a registration reading that failed) with the producer enabled gives the lane a gap from where it opened, as at an enable, since a fact queued ahead of the open may have read that enable while the lane was not there yet; a producer read disabled gives the lane its start as its disabled start; a machine reading that fails at the open leaves the lane's start remembered, but an epoch moved since the registration that the last good reading found enabled gives the gap at once. `track.enabledAt` makes the tick count the producer's silence from the enable, and each lane's silence too (`lane.silentSince`, the later of its last take and the enable, for `quiet` and the replay-adjusted silence of `checkDelay` and the close), so a lane that has taken nothing since the enable is not quiet for the deliveries it dropped; a genuine late start kept from before the disable joins the gap of the disabled period: before, a disable longer than the maximum inactivity went down for "no alive for too long" at the first tick and asked from the last subscribed alive, and a shorter one asked for nothing.
- **A full snapshot that must be asked again stays a full snapshot.** A gap whose asked starts (`gap.asked`) hold the zero time, a full snapshot, asks for a full snapshot again (`after`, `asksFullSnapshot`): a timed start cannot give what the full snapshot carried, state older than the start. The asked starts never forget the zero: past `maxStarts` a middle start goes, the one closest to the next, never the zero, the earliest timed start or the latest (`starts.compacted`). The gap's own start stays where it was, and the published resume point is the zero time while a full snapshot is owed (`owesFullSnapshot`, `publishResumePoints`): while the producer or a lane asks for one (`asksFullSnapshot`), while a gap's renumbering deferred one (`renumberedFrom`), while a late lane's `lateAsked` holds the zero, and at the settled close while a lane that missed a full snapshot is late or disabled or the safety net could still reset with a gap that asks one (`netResetAsksZero`). A lane that opened while a full snapshot was in flight (which does not wait for it) asks for one in every gap until it has seen a snapshot_complete (`lane.missedFull`). The safety net holds the zero of a lane's held and late starts in both its recovery before the reset and the gap after it, and a lane that holds one is never judged outside the window (`holdsFullSnapshot`). A gap a full snapshot in flight covered that is renumbered asks for it again only if that recovery is given up (`gap.renumberedFrom`); once it completes, the next unrelated gap asks a timed start. A start the client sets never removes a full snapshot that is owed: a full snapshot already asked and not completed (refused, timed out, discarded, given up, lost with a queue or the connection) stays owed until one completes for it, whatever the order of the start and of that end; the start only shapes a request not asked yet (the first one is timed from it) and lowers a timed start, so a start set after `Connect` costs one more full snapshot at most, never a loss.
- The "slow consumer" situation emits a `slog.Warn` once per detection window if the buffer stays full for >5s — observability, not action.

**Known bound gap (open team decision, pre-beta):** backpressure is
COUNT-based, not byte-based, and the 8 MiB decode cap does not bound
PEAK allocation. Two facets:

  1. *Retention.* Feed payloads are individually capped at 8 MiB
     (oversized deliveries are rejected and retain only a 64 KiB
     diagnostic prefix), but a broker sending valid messages just UNDER
     the cap into a stalled consumer can pin `buffer × payload` bytes —
     ~2 GiB of raw payload at the defaults (halved again by the
     extended-data raw copy when `WithExtendedDataReporting` is on)
     before count-based backpressure engages. Parsed messages retain
     their full `RawMessage`, so truncating it unconditionally would
     break extended-data consumers — the mitigation is an aggregate
     queued-byte budget in admission, or a smaller default buffer for
     raw-retaining interests.
  2. *Peak allocation.* `Decode` checks `len(d.Body)` only AFTER
     amqp091-go has already reassembled the logical body, which the
     dependency preallocates from the untrusted AMQP content-header
     size. A hostile/misconfigured broker declaring a huge content
     length forces that allocation BEFORE the SDK's 8 MiB rejection
     runs. Bounding this requires a broker-side logical-message limit
     and/or an AMQP client that rejects oversized headers pre-allocation
     (patch or replace amqp091-go) — not fixable in the SDK's decode
     path alone.

Both require the authenticated Oddin broker (or a compromise of it) to
emit pathological traffic. Consumers can lower `WithSubscriptionBuffer`
today to cap facet 1. Decide the byte-budget / dependency-patch work
alongside the prefetch bake (§19).

This makes the message-path contract explicit and contrasts cleanly with the event-channel policy (§0.3): events are metadata and may drop; messages are payload and must not.

A future `WithManualAck()` option exposing ack semantics to users is **not in scope for v1.0.0** — see open question §19.9.

### SDK self-identification (version reporting)

So the server side can track which SDK versions are in active use — and proactively support or retire them — the SDK identifies itself on every server contact.

**Version resolution is runtime-first.** `internal/version.Version()` (re-exported as the public `gosdk.Version()`) reads the actual module version the consumer resolved via `go get` from the binary's build info (`runtime/debug.ReadBuildInfo`) — so a consumer on `v1.0.3` reports `1.0.3` with no constant to bump, and the "forgot to bump → stale telemetry" failure mode is designed out. The compiled-in `const version.SDK` is only the **fallback** for unstamped builds (local `go run`, a `replace` directive, `go test`); when it is used the reported value is suffixed `-dev` (e.g. `1.0.0-dev`) so an unstamped build is unmistakable in telemetry. A CI guard on `v*` tags fails the release unless the tag equals `v`+`SDK` and `SDK` is valid semver, keeping the fallback baseline in lockstep with the release line.

- **HTTP (every API request).** Set at the one request choke point (`makeRequest`), so all endpoints carry it — no per-endpoint work:
  - `User-Agent: oddin-gosdk/<version> (go<toolchain>)` — the idiomatic carrier, parseable straight from access / reverse-proxy logs with no server change. The Go toolchain suffix (`runtime.Version()`) tells support what built a given agent.
  - `X-Oddin-SDK-Version: <version>` — the structured field, for server-side filtering/aggregation without parsing the UA string.
- **AMQP (per connection).** The broker `Properties` table sends `SDK` (language, unchanged for backward compatibility) plus `SDK_version`, so the version is visible per live connection in the RabbitMQ management UI and broker logs — the cleanest "who is connected right now, on what version" view, complementing the HTTP-log history.

The HTTP headers apply to all endpoints on purpose: active consumers hit the API continuously, so version telemetry is a genuine liveness signal rather than a once-at-startup beacon. No config knob — self-identification is always on and carries no user data (just the SDK version and Go toolchain).

> **Release identity.** The module path stays `github.com/oddin-gg/gosdk` (no `/v2`), so the first stable release is tagged **`v1.0.0`** — Go requires a `/v2` path suffix for `v2+` tags when a `go.mod` is present, which the "no `/v2`" decision below rules out. "v2" remains the internal name for the rewrite; the released semver line is `v1.x`.

### Reconnect

Single goroutine per client. Receives `*amqp.Error` from `NotifyClose`. On non-nil error:
1. Marks all subscriptions as `Reconnecting` (sends `ConnectionEvent` to `client.ConnectionEvents()`).
2. Backoff via `cenkalti/backoff/v5` with exponential delay, capped (e.g., 30s).
3. Reopens connection, re-declares queues, re-binds, resumes delivery to existing subscription channels.
4. Sends `ConnectionEvent{Kind: Connected}`.

No recursion. No goroutine pyramid. Backs off forever (or until `client.Close`).

### Event channel backpressure policy

All three event channels (`ConnectionEvents`, `RecoveryEvents`, `APIEvents`) are **buffered + lossy** with a documented drop policy:

| Channel | Default buffer | Drop policy | Polling alternative |
|---|---|---|---|
| `ConnectionEvents` | 32 | Drop oldest on overflow + `slog.Warn` once per drop burst | `client.ConnectionState() ConnectionState` |
| `RecoveryEvents` | 1024 | Drop oldest on overflow + `slog.Warn` once per drop burst | `client.ProducerStatus(id) (ProducerStatus, bool)` |
| `APIEvents` | 256 | Drop oldest on overflow + `slog.Warn` once per drop burst | (none — by design, debug-only) |

Rationale: a slow or dead consumer must NEVER block the SDK's internal goroutines. Recovery actors send to `RecoveryEvents` from inside their state-machine loop; blocking them would deadlock the entire recovery pipeline. The buffer is sized so a momentary consumer stall doesn't drop important events; the polling getters give a safety net for consumers that miss events. Document expectation: subscribe-and-drain promptly.

Tests verify: events fire on state changes, drop policy logs once per burst (not per event), polling getter reflects state even when channel was full.

## 9. Logging

### General logging

`log/slog` everywhere internally. Public option to inject:

```go
cfg := gosdk.NewConfig(token, env, gosdk.WithLogger(myLogger))
```

Default (when `WithLogger` not used): `slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))`.

All log call sites use structured attributes — `slog.String("producer", name)`, `slog.Int("request_id", id)`, etc. Drop free-form `Errorf`-style messages.

### API call logging (parity with .NET — explicit client request)

The .NET SDK team received explicit asks for first-class API-call observability — clients want to inspect every REST call the SDK makes, for debugging, audit, latency tracing, and reproducing issues. The Go rewrite ships this as a first-class feature, opt-in.

Three independent layers:

1. **Structured slog at debug level** — a response that returns from the HTTP layer emits a `slog.Debug("api: response", …)` with `method`, `path`, `status`, `latency_ms`, `attempt` (retries and unreadable/failed bodies emit their own Debug lines). Free, automatic, hidden behind log level. Useful for ops/troubleshooting. *(The originally-planned `url`/`request_id`/`bytes_in`/`bytes_out` fields were not added; the `APIEvent` channel below carries URL, bytes, and error detail.)*

2. **`APIEvent` channel** — when `WithAPICallLogging(...)` is set, each API call also emits an event to `client.APIEvents()`:
   ```go
   type APIEvent struct {
       At               time.Time
       Method           string
       URL              string            // scheme://host/path — the ENTIRE query string is stripped before emission
       Status           int               // 0 on transport-level failures
       Latency          time.Duration
       Attempt          int               // for retried calls
       Locale           *types.Locale     // when applicable
       Request          []byte            // populated only when level == APILogFull; redacted + capped
       RequestTruncated bool              // request-side counterpart of Truncated
       Response         []byte            // populated when level >= APILogResponses; redacted + capped
       Truncated        bool              // true if the RESPONSE was truncated at WithAPICallBodyLimit
       Err              error             // set for transport, decode, envelope AND HTTP errors (typed gosdk.APIError — errors.As for Status/Code)
   }
   ```

3. **Verbosity levels** — `WithAPICallLogging(level APILogLevel)`:
   - `APILogOff` (default) — slog-debug only, no events emitted.
   - `APILogMetadata` — events emitted with method/url/status/latency, no bodies.
   - `APILogResponses` — events include response body bytes (typical debug setting).
   - `APILogFull` — events include both request and response bytes (heavy; intended for short-lived diagnosis).

4. **Sensitive-data redaction and size cap.** Body capture is **always sanitized**, regardless of level. Order of operations:
   1. **Capture** up to `WithAPICallBodyLimit(bytes)` (default 64 KiB) into a separate event buffer. The cap applies to the **copied event buffer only** — the response body that the decoder consumes is untouched.
   2. **Redact** the captured prefix: every occurrence of the configured access token (whatever its length) is replaced with `[REDACTED]`. The shipped implementation redacts the ACCESS TOKEN ONLY — there is no registry of additional redaction substrings (the originally-planned "registered substrings" feature was not built; add your own scrubbing downstream if your deployment embeds other secrets in bodies).
   3. **Mark truncation**: `Truncated` (response) / `RequestTruncated` (request) report cap overflow — including the internal 1 MiB error-body cap.
   - **Important:** redaction is applied to whatever was captured, even when truncated — a token inside the captured prefix is always scrubbed.
   - **Headers are never captured.** APIEvent carries no header metadata at all, so there is nothing to redact there (the originally-planned header-redaction list is moot). The access-token header never leaves the transport layer.
   - **URLs.** `APIEvent.URL` is reduced to `scheme://host/path` — the WHOLE query string is stripped before emission (strictly stronger than the originally-planned selective `token=`/`access_token=`/`key=` parameter redaction). `APIEvent.Err` messages get the same treatment (query stripped, token scrubbed, sanitized cause chain).

Implementation: capture lives inside the API client's `do()` path, not a `http.RoundTripper` middleware. On a 2xx the response body is wrapped in an `io.TeeReader` feeding a bounded `capBuf` (a small custom `io.Writer` that accumulates up to `WithAPICallBodyLimit` and then discards, flagging truncation) — the decoder reads THROUGH the tee, so it receives the full unmodified bytes while the buffer fills as a side-effect of the parse. The buffer is redacted before being attached to the `APIEvent`. This guarantees the decoder is never short-fed and large responses are not corrupted. The events channel is buffered (default 256); when full, oldest events are dropped and a single `slog.Warn` is emitted — never blocks the API call.

This closes the gap vs Java's `OddsFeedExtListener.onRawApiDataReceived` and the .NET request that motivated this section. It also subsumes the current `WithExtendedDataReporting` flag for the API path; that flag stays for raw *feed* messages (different concern, different channel).

Tests cover: events emitted on success, events emitted on retry, events dropped when channel full, body capture is faithful to wire bytes, no events emitted when disabled.

## 10. Error handling

### Sentinel errors

```go
// Shipped (errors.go):
var (
    ErrAlreadyClosed  = errors.New("gosdk: client closed")
    ErrInvalidConfig  = errors.New("gosdk: invalid configuration")
    ErrManagerNotOpen = errors.New("gosdk: recovery manager not open (call Connect first)")
)
```

`ErrManagerNotOpen` is surfaced by the Recover* methods invoked before
the feed pipeline is up (internal lifecycle errors are translated to the
public sentinel at the Client boundary; a manager racing into Closed
surfaces `ErrAlreadyClosed` the same way).

Callers can `errors.Is(err, gosdk.ErrAlreadyClosed)` etc. The original
plan also listed `ErrConnectionLost`, `ErrLocaleNotAvailable`,
`ErrProducerNotFound`, `ErrEventNotFound`, and `ErrRecoveryInProgress`;
those conditions are currently reported as wrapped internal errors (or,
for locale misses, as `Optional.None` — the v2.x reshape made "locale
not loaded" a value, not an error). Export them only when a consumer
demonstrates a need to branch on one programmatically.

### Wrapping

Every internal `fmt.Errorf` uses `%w`. No `%v` for errors, ever.

### Exception strategy (parity with .NET/Java)

```go
gosdk.WithExceptionStrategy(gosdk.StrategyCatch)  // logs and emits Unparsable (default)
gosdk.WithExceptionStrategy(gosdk.StrategyThrow)  // terminates the subscription via Sub.Err()
```

**Scope (explicit):** `ExceptionHandlingStrategy` affects exactly one pipeline — the AMQP message consumer's decode-and-route step.

| Where strategy applies | Behavior under `Catch` (default) | Behavior under `Throw` |
|---|---|---|
| AMQP message decode/route failure | Log + emit `Unparsable` into the subscription; subscription stays alive | Terminate the subscription; `Sub.Err()` returns the underlying error |

**Where strategy explicitly does NOT apply:**

- **`Client.X(ctx, ...)` methods.** All public API methods always return `(T, error)`. Strategy does not change return semantics — that's how Go signals errors. There is no "swallow the error" mode in Go without lying to the caller, so a `Catch` setting cannot meaningfully toggle API-call behavior.
- **Background goroutines (recovery actors, reconnect loop).** These always log-and-continue regardless of strategy. A transient API failure in the recovery state machine must not permanently down a producer; a network blip during reconnect must not abort the SDK. These goroutines have no caller to propagate to.

This scope is narrower than .NET/Java's, but it's the only coherent interpretation in Go. `MIGRATION.md` should call this out for users coming from those SDKs.

## 11. Recovery state machine

One goroutine, the recovery actor, runs one state machine (`machine`) that owns the
recovery state of every producer and every session of the client. Nothing else
touches that state, so it needs no lock; the machine reads no clock of its own and
writes only through an outbox. Whoever has something to tell posts a fact and
returns, never waiting.

```go
// As built (internal/recovery). The Handle REGISTRY lives on the Manager; the
// machine tracks the event recoveries in flight, and its outbox publishes.
type recoveryActor struct {
    essential []fact                   // never dropped, in order: sessions, start, alives (one slot per producer),
                                       // snapshot_completes, lost/reopened channels, API answers, rewinds
    commands  chan *recoverEventCommand // bounded; refused when full
    samples   chan fact                // processed messages and session alives; lossy
    machine   *machine                 // the rules; one goroutine, no locks, no time.Now
    ctx       context.Context          // lifetime; cancelled on manager cleanup (aborts the REST requests)
    api       *api.Client
    pm        *producer.Manager        // status, resume point, recovery info
    mgr       actorManagerOps          // registerHandle / completeHandle, etc.
}
```

The actor takes the essential facts first, then the commands, then the samples;
the lesser queues yield as soon as an essential fact waits, so nothing posted after
an essential fact is handled before it. It looks at the clock every second, and handles
the samples already queued (a turn of them at most, none while an essential fact waits)
first, so the look sees a late sample that waits.

The machine models, per producer and per session of the client with a lane, a
checkpoint (the newest live message or subscribed alive the session finished) and
gaps (what a session may be missing: a lost queue opens one from its checkpoint, a
silent or unsubscribed producer from its last subscribed alive, or from its first
alive while none was subscribed). A recovery starts
from the oldest open gap, clamped to the producer's stateful recovery window, and
completes once every session that receives the producer has taken its
`snapshot_complete`. A failed request is asked for again after 5, 10 and 20
seconds, then every 60 seconds, with the producer down. The oldest gap start, the
starts and repeats a late lane keeps, or checkpoint is the producer's resume point
(`Producer.TimestampForRecovery`).

Every point (a checkpoint, a message's or an alive's mark, the time a completed
recovery moves a checkpoint to, a recovery's start, the resume point) is placed no
later than `track.pointNow`: the earliest of the producer's clock as each alive of the
last minute (`offsetWindow`) shows it, each with a clock ahead of the SDK's taken as the
SDK's (`clockOffset.notAhead`); the alives the actor joins in one slot keep the clock
each of them shows (`aliveSlot.clocks`, `machine.clockSeen`), each counted once. The alives
of a producer the client has disabled keep their offsets there too (`machine.keepOffset`):
the alive session drops their deliveries but tells their clock (`OnDisabledAlive`,
`aliveSeen.clockOnly`, `machine.offsetSeen`), and one the machine handles after a disable
keeps its offset alone; none of them counts as an alive of the producer for its status, its
subscription, its inactivity or the cap of the client's starts at its first alive. One
alive stamped ahead moves no point forward; the cost is a recovery that repeats up to
the lead of a producer whose clock is steadily ahead, and one whose clock every alive of
the last minute shows ahead by more than its stateful recovery window is asked for from
the window's start as the earliest of them places it (`track.earliestNow`), which then
lies after the SDK's clock; one alive stamped ahead places no such start by itself. Known
limit: with mixed clocks the same gate can ask from before the window: one alive of the
minute stamped at the SDK's time keeps `earliestNow` at the SDK's clock while the others show
the producer ahead by more than the window, so the first request asks from the window's
start by the SDK's clock plus the margin, before the producer's window. The API refuses it,
and the re-issues, which read the window's start on the latest clock of the minute but no
more than the margin past the earliest (`track.refused`, below), are refused too until that
alive is more than a minute old: four refusals, the last of them at the slow pace, and the
next request asks from the margin after the window's start the producer's clock places.
Nothing is lost; raising the first request's start, or a re-issue's beyond the margin, on one
alive stamped ahead instead could move it past the producer's clock and lose data. The
clamp to the window reads that same earliest clock (`machine.after`), so the last alive
stamped ahead does not move the window's start forward: a gap inside the window is asked
for from where it began, not from the cap. That earliest clock
reads early by the transit of an alive that was delayed, and the API refuses a start
before its window, so retries clamped to the window's start read so would keep failing
while delayed alives keep arriving: a start before the window's start is clamped to the
window's start plus `edgeMargin` (`windowEdgeMargin`, one minute, at most a quarter of the
window), which is not capped: it lies before the producer's now as the cap places it, but
for a producer ahead by about its window or more, where the cap at the SDK's clock would
ask from before the window. The clamp decides on the oldest gap's start against the window's
start, not on the margin after it: a gap that began inside the window keeps its start,
however near the edge, a producer ahead by about its window included, since moving it would
skip what the API still holds and the snapshot_complete would close the gap over it; one
older than the window loses up to the margin at its edge, and no more than that: the
clamped start goes no later than the earliest start inside the window, by the reading the
clamp takes, of the producer's gap, the client's rewind and the lanes' gaps, and of the
recoveries a lane's gap asks for again and their repeat (`machine.earliestInWindow`). A gap
that asks again for the messages of recoveries a lane may have held keeps where each of them
asked from (`gap.asked`, a set of `starts`, at most `maxStarts`, 8; a lane's gap alone has
them): the edge, a moment on, would skip the start of what that recovery sent; once one of
the starts it asks again for has left the window, the gap is clamped to the edge as any
start before the window is (`oldestAskedGap`), lowered by the earliest start still inside
it. A gap also keeps a repeat (`gap.repeat`, a `repeatStart`): where a recovery that
completed while the lane was late closed a gap from, or where it asked when the window
clamped it, for one more recovery to ask from; the starts then move on. A repeat is one
start, not a member of the bounded set, so compaction cannot evict it. The starts a lane
may hold (`machine.heldAsked`) are those of the recovery in flight, of the recoveries that
ended without reaching the session (`ended.undelivered`), of what the lane still owes
(`lane.owed`), and of every completion whose jump the lane keeps and that the start reaches
back past (`jump.asked`). A lane found late keeps the starts of the recoveries that ended
without completing whose jump it keeps (`jump.unfinished`) and the earliest start to repeat of
a completed one (`jump.repeat`, `machine.lateHeldStarts`). A dropped recovery's gap takes
its start (`retryWhatWasDropped`); a lost queue's gap the starts the lane may hold and the
late start's; a late start (`lane.lateAsked`) the starts the lane may hold as it is set or
moved back, and the start of every recovery that ends without completing while it is kept
(`machine.lateOverRecovery`), and gives them to the gap it goes into (the delay gap, a lost
queue's, the net's, and back from a gap it takes back), with its repeat (`lane.repeat`). A
completion keeps its start in `lane.lateAsked` only for a lane that did not see its marker
(`complete`); for a lane that did, it settles the starts it stands for and hands it a start
to repeat when it was a timed recovery. A start to repeat it settles only when the recovery
was asked for with one in the lane's own gap (`active.leftToRepeat`): what a recovery made for
another session sent may have been dropped from this one's backlog. A start that has left the
window then moves to where that recovery asked from, so the part still inside is asked for. A
recovery that ends without completing leaves its start with the gaps that need it, not with one
that asks for nothing so early (`gap.askedForAnother`), and with all of them when it was capped
at the producer's now (`active.capped`), before every gap. A start the lane did not need costs a repeat, unless
the bounded set is full: past `maxStarts` a middle start goes (`compacted`), so it can cost
a skip.
A start within the delay of an alive delayed in transit of the window's true start goes
out unclamped and is refused. A refusal says the start was likely too early, so once a
recovery of the producer's failures in a row has failed at the request (`track.refused`, set
in `machine.failed`; any error of the request call counts, a 503, a 429 or a network error
among them, as the error is not parsed), its re-issues read the window's start on the
latest clock of the minute (`track.latestNow`), the reading that errs toward the API's
window, but no more than `edgeMargin` later than the earliest reading: with an alive on time
in the minute and one delayed by up to the margin, the first re-issue asks from the margin
after the window's true start. The first request of a streak keeps the earliest reading,
which an alive stamped ahead does not move; `track.rearm` (a completion, an alive after the
producer went inactive, a producer up with nothing missing) and a failure with no gap left
clear the flag. One refusal is the cost; with an alive stamped ahead in the minute, the
re-issues after a failure read the window's start up to the margin later than the earliest
clock places it, whatever that alive's lead: a gap inside the window by less than twice
the margin loses up to that much, one older than it up to the margin more. The net still judges
a recovery's start without the margin (`active.netAfter`), on the reading the clamp took. An alive with no positive timestamp, or stamped more than a
day behind the SDK's clock (`farBehind`, `clockSample`) and the producer's clock as the last
alive taken showed it, moved by any step of the SDK's clock since, is no clock
(`farClocks.clock`): the actor refuses it where it comes in, counts it and logs a warning
(the first, then one in a thousand), so it enters no offset, joins no slot and moves
nothing. Three such alives in a row (`farRun`), each stamped later than the one before by the
time between their receipts within five seconds (`farRunJitter`), are the producer's clock
from the third on, so an SDK whose clock is more than a day ahead of a producer's, from the
start or after a step, does not keep it down for good; a far stamp on its own, one that stays
put or one that jumps is still refused. The alive channel follows the clocks of 64 producers
at most (`farClocksKept`); a further one is judged by `clockSample` alone, and one whose every
alive is refused is silent to the SDK. The machine takes the alives the actor hands over for
clocks; `machine.alive`, the entry the tests drive without the actor, judges them by a gate of
its own. Ages, lateness and
the order of messages against a request read `producerNow`, the last alive's offset, as
before. The net's window checks (`windowStart`) read the latest clock the alives of the
last minute show (`track.latestNow`, the counterpart of `earliestNow`): the last alive's
alone, delayed in transit, would read the window's start early and pass a reset whose
follow-up, clamped once on-time alives place the start where it is, skips the first
seconds after the checkpoint. So each side errs the safe way, the clamp by asking for
more, the net by resetting less; it places the window's start no earlier than the clamp
does, and where the two readings disagree a reset is refused, never made.
The net judges a recovery's start without the margin (`active.netAfter`, read by
`earlierThanCheckpoints` and `askedFromTheWindowEdge`), so the margin makes none of its
checks less cautious; and both window checks (`producerOutsideWindow`,
`askedFromTheWindowEdge`) reserve the margin past their own (`resetReserve`), as the
recovery after a reset starts there. A client's rewind earlier than the session's
checkpoint at the request is named over the session's own late start, before or after
the start as it went out (`active.after`), so the late start's exemption at the last
acceptance never covers a rewind the recovery replays. A lane takes the client's start capped at `pointNow` (`seed`), and what the lanes
hold after `pointNow` is lowered to it at the producer's first alive, when its clock is
known (`holdLanesAt`), so a start in the producer's future is never kept; until the first
recovery of the producer is asked for, an alive that places the producer's clock at the
first alive earlier takes them back to it, the first one handled too when the first alives
join in one slot, as the lowest of the slot places it, and with no start set an initial snapshot
interval is counted back from the producer's clock there (`unrecoveredStart`). Every
time.Time the machine compares is wall time only: the stamps are made so (`stampOf`) and
the client's start is taken so, as Go's monotonic reading in a time.Time from time.Now
would compare two of them by itself, against the wall clock after a step; durations
between events, a completed handle's grace period included, read the stamps' monotonic
side. The producers' clocks are trusted to run steadily, ahead of the SDK's or behind it:
a step back or a jump forward is an operational fault, not handled, as the feed is
trusted to stamp its messages.
A session's
end (`OnFeedSessionGone`) is told once both its channel consumer and its loop have
exited (`sessionGone`): a graceful close stops the consumer first, and a
snapshot_complete the loop still drains reaches the recovery before the end. An event recovery waits only for the sessions that can receive its event (with a lane of its producer, and not bound to other events when the interest is the specified-events one); with none the call is refused with `ErrNoEventReceiver` before any request is sent, and, while the feed is running, when its last receiving session closes in flight it ends failed with `errNotAwaited` (with `errDiscarded` instead when a session dropped it and no closed one settled through its `snapshot_complete`), never completed unless a session settled through its `snapshot_complete` first: nothing else says its snapshot reached the client. A `snapshot_complete` says the API took the request, whatever it answers later, so the recovery can complete before the API answers and a later answer changes nothing. One still deferred (waiting for a receiver's channel) fails at once with `errNoReceiver` when its last receiver closes while the feed is running, nothing sent. The SDK matches a specified-events session on the event's canonical replay key (prefix `od`, a competitor as a tournament, same number) against the session's bound events taken literally, since the queue is bound to the subscribed URNs as written (`eventKey` carries the prefix; `keyOfEvent` vs `literalEventKey`); prefix and type are compared as text, while the number is compared as an integer (`types.URN.ID`), so `od:match:01` and `od:match:1` are the same key. The REST request sends the event URN as given, so a tournament recovery takes a tournament URN.

### Staying quiet for API-only clients

There is no per-actor "dormant/armed" lifecycle and no `arm` event. Quietness
is achieved structurally instead:

- **The recovery Manager is OPENED only on the connect path**
  (`client.Connect` / the first live `client.Subscribe`), never by
  `gosdk.New`. `New` constructs an UNOPENED placeholder Manager so the
  atomic handle is never nil, but it owns no goroutines and runs no work
  until opened. An API-only client (`gosdk.New` + `client.Sports(ctx)`
  etc.) that never connects leaves that Manager unopened, so no actor runs and no
  producer-down events are emitted.
- **The actor exists only while the Manager is open.** `Open` builds it over the
  producers of the active-producer catalog (the bootstrap fetch it already
  performs) and starts the feed; a producer that appears later gets its track
  when its first fact arrives. Nothing runs before `Open`, and `gosdk.New` never
  creates the Manager at all.
- **A producer is reported down when its alives stop.** The alive inactivity
  counts from the opening of the feed: a producer that sends no alive within
  `MaxInactivity` of it is reported down with `AliveIntervalViolation`.
- **The delay gap.** Two things come from the same samples. The producer's status
  (`checkDelay`: `lane.late`, from `lane.age`, the last sample of every kind, and from
  taking nothing while alives flow) is as it always was: down for the delay while a
  lane is late, a recovery's replay included, up when every lane is on time, but for a
  lane that keeps a late start, which stays down until it is on time on evidence. Where
  a lane was late from (`lane.lateFrom`, with `lane.lateSet`, by `lateFound`, the earliest
  kept) and whether the lateness is genuine (`lane.genuine`, never cleared but with the
  start, when the start goes into a gap) are judged on each delivery by its own take time
  and generation time:
  - `observeLate`, run on a live delivery or an alive not held, before it moves the
    checkpoint and apart from the newest-sample bookkeeping, judges one over `MaxInactivity`
    old by the producer's clock with the offset fresh (`judge`): it is a possible start at
    `lane.checkpointAt(taken)`, genuine when its age less `session.replayed.within(wait)`
    is still over the limit. A delivery counts when it is of the session's current queue (`machine.current`: its generation is
    later than the newest queue the session was told is gone, `session.deadGen`, and while
    a reset is under way later than the newest it was told is bound, `session.gen`: the
    one it knows is being replaced). Each delivery carries the generation of the channel
    the consumer took it from, and `channelLost`, `channelReopened` and `resetDone` the
    generation they end or begin, so the order the actor handles them in does not matter.
    A late delivery of a queue that is gone records nothing, however late it is
    handled, and neither moves `lane.lastAt` (which is kept monotonic) nor sets an age;
    its checkpoint, and the recovery it is heard for, move as for any delivery.
    `lane.evGen` is the newest generation the lane took evidence from: the end of an older
    queue (`loseLane`) takes none of it away.
  - `session.replayed` (`replayTime`, machine_replay.go) is the time the session spent on
    replayed messages, of any producer and any request id, its own requests or not: its
    queue is one for every producer it receives. A replayed message counts from its take
    to the session's next take, `maxReplaySpan` (1 s) at most: its next take may be one the
    machine never hears of (a disabled producer's delivery, an unparsable message), or
    come after a stall or a lost queue, and one message must not excuse a lateness of any
    size. The machine hears of the messages in take order (one
    pump reports them as they settle) but of a held alive, or a marker (an essential fact),
    possibly before a message taken earlier: those takes are kept (`marks`, at most
    `replayMarks`, 8, the earliest; the later ones forgotten count as ending a span no
    later than the earliest of them), and a span ends at the next message, alive not held,
    or mark, whichever was taken first. Spans less than `replayMergeGap` (1 s) apart are one
    episode (`episodes`, at most `replayEpisodes`, 8, the oldest forgotten), with the replay
    time inside; within a wait an episode counts whole when the wait holds it, else no
    more than the part of its replay that cannot lie outside. Where it cannot tell, it
    counts less: one recovery more at most, never a loss hidden by it. Requests, answers,
    markers as markers, and their ends play no part. A marker of a request another client
    asked for, which the actor drops as a completion, is still posted as a sample of its take
    (`factForeignMarker`, `foreignMarker`). Times are on the monotonic clock: a
    message's generation time is taken to it with its own producer's offset.
  - a held alive (`sessionAlive` with `held`) is judged later, not never (the review's
    design left it unjudged; judging it errs toward recovering): it may wait behind a replayed message not
    reported yet: a late one is kept (`lane.held`, at most `maxHeld`, 4, the oldest judged
    at once beyond) and judged when `session.settled` passes its take (`settle`):
    `settled` is a take time before which the machine has handled every delivery the
    session took, moved by a message's report (the pump settles in take order) and by an
    alive that is not held. Until then `lane.start()` includes the checkpoint it was taken
    at, and it keeps the producer down for the processing delay (`lane.keepsLateStart`, read
    by `anyLateStart`).
  - `lane.start()` is the earliest of the checkpoint, `lateFrom` (genuine or not) and the
    held alives not judged, so the gap of a lost or replaced queue (`loseLane` reads it
    before it clears the start), the net's preflight, the earlier-than-checkpoint naming
    of a request, and the resume point all go back to it;
    `loseLane` goes back further (`lossStart`), to `checkpointBefore` of `session.settled`
    and of the lane's own last take: a delivery of the lost queue taken before a completion
    and not reported yet judges nothing once its queue is gone, and a lane that has just turned
    quiet has no late start until the next tick. The net's window check reads where the
    reset's own drop starts (`dropStart`: `lossStart` without the late start and the held
    alives), so it approves a reset only if the recovery after it can repeat what the reset
    drops; a late start before it is where the queue's limit may have dropped messages
    already, lost or delivered whether the queue is reset or not, and the recovery after
    the reset starts there, clamped to the window. For the same reason the asked-start
    check at the last acceptance leaves out a recovery that started early only for the
    session's own late start. As the close begins, and again after each essential fact
    it handles, the actor looks at the lanes that have turned quiet since the last tick
    (`quietLanesAtClose`) and publishes before the next fact, which may be the session's
    closure: a fresh alive queued behind stale ones makes a lane quiet that the look at the
    start did not; an alive left unhandled at the deadline takes the point back to where
    the lanes it would make quiet were late from. The resume point is published after
    every fact, and as the actor closes it reads the samples it holds, the one it took off
    the queue as the close was signalled (`takenAtClose`) and those still queued, before
    the essential facts left (sessions' closures, which take their lanes, among them): a
    late live delivery or alive
    among them (`sampleAtClose`, judged with no replay excused) takes the point back, so a
    completion handled ahead of them cannot carry it past what they show. A completion
    moves the lane's checkpoint (`lane.jumps`): a delivery taken before one or several and
    handled after starts from the checkpoint the earliest of them moved; a jump is kept
    until `session.settled` passes it and the lane has taken something after it (`lastAt`,
    for the quiet lane's start), at most `maxJumps` (8) of them, the two oldest joined
    beyond (an earlier start, never a later one). A late delivery judged after a
    completion handled after its take keeps the starts of the jumps after the take that
    ended without completing, whatever their relation to the late start (`jump.unfinished`),
    and the earliest start to repeat of a completed timed one (`jump.repeat`), for one
    more recovery to ask from (`judge`). The first delivery taken after a clamped
    completion keeps the completion's start to repeat once too, if it is late
    (`jumpedBy`).
  - a lane that took nothing while alives flow, on a bound queue, for longer than the limit
    since its last delivery, a request awaited or not: a possible start at the checkpoint
    it had at that last take (`checkpointAt(lastAt)`), genuine when the silence less the
    replay time in it (`replayed.until`, which counts the replayed message the session is
    on now, up to a mark already heard of after it, as a closed span ends) is still over the
    limit.

  It keeps the earliest start while the lane stays late (`lane.lateAt`, when it was last
  found late); no gap opens and nothing is asked. When the lane is judged on time again
  with a start that is not genuine, every late delivery of the spell was explained by
  replay traffic: the start is dropped (`dropLateStart`), at the tick or at a request for
  another reason, and the producer comes up as before. With a genuine one, `lateAgain` opens an ordinary gap from
  `lateFrom` through `openGap` (joined, earliest start, a new number, so no recovery in
  flight covers it), flagged `fromLate`, takes the lane's repeat (`gap.repeat`) and marks
  the recovery in flight whose start it adds only for the lateness (`gap.lateOver`); the
  evidence is a sample on the lane's queue taken after it was last found late, within the
  limit, with the clock offset fresh (a lapsed offset, an older age, or a snapshot message
  is none). A lane whose open gap a recovery in flight covers keeps its late start
  instead, until that recovery ends (`checkDelay`). The producer then stays
  down with `causeProcessingDelay` (the flag `delayed` clears) until `complete()` brings
  it up with `causeRecoveryCompleted`, the same public reason as `causeDelayStabilized`.
  A lane judged on time with no start set is brought up as before, with no recovery.
  Nothing opens while the feed closes, but `lateFrom` is still set and lowers the resume
  point (`lane.start()`, in `resumePoint`). `lane.start()`, the checkpoint or the earlier
  `lateFrom`, is also where the net's preflight gap starts and what `loseLane` takes into
  the gap (reset, lost channel, lost connection), which then clears `lateFrom`. A
  producer disabled keeps `lateFrom`; the tick skips it, and at the enable the gap of its disabled period starts no later than it (`lane.start()`): a genuine late start joins that gap as a `fromLate` gap, with its `lateAsked` and its repeat (`lane.repeat` into `gap.repeat`), and is cleared, so the recovery of the disabled period is the producer's delay recovery too (one recovery, `delayNotBefore` set by `request`); one that is not genuine stays, and is dropped once the lane is judged on time. The net is not
  held back by a late lane: there is no gap to hold it. At most one recovery of what a
  lane's lateness may have dropped is asked for each `delayRecoveryEvery` x `MaxInactivity`
  (60 s by default) per producer, whatever becomes of it: `request` sets
  `track.delayNotBefore` when the recovery it sends covers a `fromLate` gap, and
  `checkDelay` opens a lane's gap (`lateAgain`) only from that time, and `maybeRequest` holds
  back (`delayHeld`) any request while every gap the producer has is such a delay-only gap
  (`gap.onlyLate`) and the time is not up, a retry after a refusal included, or any lane of
  the producer is quiet now (`machine.quiet`) or keeps a late start, with a gap or without:
  a silence crosses the limit between two ticks, and a request then (an alive, a completion)
  would go into the stalled queue before the next tick takes the gap back; and the recovery
  goes to every session that receives the producer, so one session on time again waits
  while another is still late, behind whose backlog the snapshot_complete could be dropped
  with it, and one recovery then covers both late starts; a gap of any other
  cause is not held and takes the delay gap with it. A retained late start takes an up
  producer down for the processing delay (`checkDelay`), the same predicate (`anyLateStart`)
  that keeps it down. Until then the lane
  keeps its late start (no gap is held open, so the net is not held back), the producer
  stays down for the processing delay (`held`), and a lane seen late again just keeps the
  start. A recovery that goes out for another reason inside the minute opens the gap of a
  lane that is on time on evidence first (`request`), and covers it. No failure count and
  no backoff come from lateness; a delay recovery that fails (refusal, no
  snapshot_complete) is any failed recovery. A gap that only a lane's lateness opened (`gap.onlyLate`) and
  nothing has asked for goes back into the late start whenever the lane is seen late
  (`seenLate`: a sample of age over the limit, or `lane.late` at the tick, whether or not
  the sample is genuine; it also advances `lane.lateAt` of a lane that keeps a late start,
  quiet or excused included, so only a later sample releases it), genuine as the spell that
  opened it was, with the starts it asked for again and its repeat (`gap.asked`,
  `gap.repeat`), so a request that waited for its backoff or for the recovery in flight is
  not sent into the renewed backlog; a gap another reason joined stays, and so does one a
  recovery in flight covers. A late start folded into a gap the safety net opened for its
  reset (from the lane's start, so from the late start too) keeps that gap the net's, so
  the net's own request does not cancel its reset; the gap, `fromLate`, keeps the producer
  down meanwhile, and a reset not made (`dropPending`) keeps it: as the gap of the net's
  preflight while that recovery is in flight (its marker may be what cancelled the reset),
  which its completion closes, else back in the lane's late start (`lateFound`, genuine),
  with its asked starts and repeat, not deleted with the net's part and not a gap that a
  request before the next tick could send into the backlog of a lane late again;
  `delayHeld` holds a delay gap no recovery
  claims while a lane of the producer keeps a late start. `lateAgain` records the start it
  uses as the lane's `lossFrom`, as a lost queue does, so a seed the client sets before
  the first recovery completed does not move it.
  The lateness of a delivery is the message's own timestamp against the producer's clock:
  a message stamped long before it is published looks late, and leads to one recovery of
  the producer when the lane is next on time. The feed is trusted to stamp its messages,
  as everywhere else in the machine; at most one such recovery follows each completion
  plus the window (about one a minute), and one inside the window waits for the backoff.
- **The asked-start check at the last acceptance.** A recovery the net asked for whose
  start (`a.netAfter`) lies within the reserve (`resetReserve`) of the window's edge at the last acceptance
  cancels the reset, but only one that started before the session's checkpoint when it
  was asked for (`a.earlier`, recorded per awaiting session by `earlierThanCheckpoints`:
  a client's rewind earlier than the checkpoint, or an earlier gap of the producer). One from the checkpoint covers
  what came after it; one from where the session was first found late is reset all the
  same, as the window check at the start leaves the late start out. The recoveries that
  then finish clear the client's timestamp once they complete; a recovery that fails or is given up keeps it.
  Limit: a recovery whose replay exceeds the broker queue's max-length plus
  `WithAMQPPrefetch` is itself cut at the head by the broker's drop-head, and a queue
  limit that keeps the age under `MaxInactivity` is not seen.

### Reliable per-request completion

When a caller invokes `client.RecoverEventOdds(ctx, p, e)`, the actor
(early reply — the API call must not block the actor goroutine):
1. Registers the handle (creates it keyed by `requestID`, status `Pending`)
   and records the in-flight recovery.
2. Queues the reply with the handle to the caller **synchronously**, before
   the actor processes the API outcome — so the caller always gets the handle
   even if it cancels its request `ctx` immediately after (the common
   `defer cancel()` pattern). The caller can receive the handle after the last
   receiver closes, with the recovery already ended: the handle is registered
   before the reply is queued, so it reflects that outcome.
3. The API recovery request runs on a **detached** goroutine whose ctx
   is rooted at the actor lifetime, NOT the caller's ctx. The caller's ctx
   bounds only admission (the send into the actor inbox); once the command
   is queued, the wait for this reply ignores it and can outlast the
   caller's deadline, and a caller-side cancel can no longer abort the
   recovery. The API outcome feeds back to the actor as a
   fact so state mutation stays single-threaded.

The `SnapshotComplete` message is a **correctness event, not lossy observability**: the session admits it to the recovery actor as an essential fact, which is never dropped, and acks the underlying AMQP delivery ONLY after admission succeeds. If admission can't complete (the recovery manager is closed), the delivery is left unacked so the broker redelivers — a dropped-then-acked completion would strand recovery until its deadline. A `snapshot_complete` of a request this feed never asked for (another instance's, which the broker routes here too) completes nothing and is dropped as it is posted.

When the corresponding `SnapshotComplete` arrives (or recovery times out / fails), the machine's outbox updates the handle's status (`Completed` / `Failed` / `TimedOut`) and closes its `Done` channel; a `Completed` recovery also emits a `RecoveryEvent` on the (lossy) channel, unless the manager is closing: a recovery that completes while `Close` drains queued facts updates its handle, and the closed manager suppresses the event. **Even if the channel event is dropped, the handle is reliable** — the caller can `<-handle.Done()`, `handle.Result()`, or `handle.Status()` and get the correct outcome. When the client closes, a recovery still in flight (its API call in flight, accepted and waiting for its marker, or waiting for a channel) ends `Failed` with an error matching `ErrAlreadyClosed`, and its REST request is cancelled; a marker and settlement already queued before the close are handled first and can still complete it, but only within the shutdown budget (two seconds after the last queued fact handled, at most until the `WithShutdownTimeout` deadline) — a settlement not reached in that budget ends `Failed` with `ErrAlreadyClosed`; a call not yet accepted, or still queued when the recovery actor stops, returns a nil handle and an error matching `ErrAlreadyClosed` (a call the actor takes between the start of `Close` and its stop still gets a handle, and that recovery ends as one in flight); one already completed stays `Completed`. Handles are GC'd from the manager's map a grace period after completion (constant `recovery.HandleGCGracePeriod`, currently 5 minutes), after which `client.EventRecoveryStatus(requestID)` returns `(_, false)`. Five minutes is generous enough for late pollers without growing the map indefinitely; a consumer that polls only at very long intervals should cache the request ID + outcome itself rather than relying on the SDK map.

The machine is tested rule by rule on a clock the test moves (a harness that captures its outbox); the actor on its own (queues, order, close); and the manager end to end over an httptest-backed API: start → alive → request → `snapshot_complete` on every session → producer up, a lost channel recovering from the session's checkpoint, an event recovery from the call to its handle's end, and shutdown-vs-admission races.

### Snapshot-complete deadline

A recovery that never completes would hold its producer down, so each request has
two limits. `WithMaxRecoveryExecution` (default 6 h) bounds the request as a whole.
`WithSnapshotCompleteDeadline` (default 5 minutes; must be > 0 and not above
`WithMaxRecoveryExecution`, and it follows that cap when only the cap is lowered)
bounds the silence: once the API accepted the request, the deadline counts from the
last sign that it is on its way — a snapshot message a session that awaits it
finished, or a message queued ahead of it (a live message or alive generated before
the request, a snapshot message of an earlier recovery that failed). Evidence is per
session; nothing global is read. A session with a client message in processing for
longer than `MaxInactivity` counts as heard: its queue is stuck behind the message,
the snapshot with it, and asking again would only queue a second one there.

A request that passes either limit has failed: it is asked for again under a NEW
request id from the same point (a gap keeps its start until a recovery that covers
it completes), after 5, 10 and 20 seconds, and then every 60 seconds with the
producer down (`Other`); a `snapshot_complete` of the abandoned request id is
ignored. An alive after the producer was silent starts the backoff again. Keeping
the gap's start matters: asking from a later point would drop the slice between the
two requests. Enforcement is periodic (the actor's one-second look at the clock), so
a limit is a lower bound.

## 12. Configuration

### Type

```go
type Config struct {
    // unexported; modified only via Option functions
}

type Option func(*Config)
```

Options listed in §4.

### Validation

`gosdk.NewConfig` returns a `Config`; validation happens in `gosdk.New(ctx, cfg)`. Missing/invalid config surfaces as `ErrInvalidConfig` (wrapped with detail) UP FRONT, not as a runtime surprise later. New validates:

- **Required:** access token present; API and MQ endpoints resolvable from the environment/region (or the forced hosts).
- **Bounded options:** durations (`WithMaxInactivity`, `WithMaxRecoveryExecution`, `WithHTTPClientTimeout`, `WithShutdownTimeout`) must be > 0; `WithInitialSnapshotTime` ≥ 0; `WithStaleMessageLimit` > 10 s and `WithStaleMessageWindow` ≥ 1 s, both ≤ 24 h; `WithMessagingPort` in 1..65535; `WithAMQPPrefetch` / `WithSubscriptionBuffer` / `WithAPICallBodyLimit` ≥ 0 (0 = default/none); `WithExceptionStrategy` / `WithAPICallLogging` a known enum; default locale and exchange/prefix names non-empty.
- **Forced hosts:** `WithAPIHost` / `WithMQHost` must be a bare host (no scheme — already rejected at option time — no userinfo/path/query/fragment/whitespace, well-formed IPv6 brackets). The API host may carry an explicit numeric `:port`; the **MQ host must NOT**, because the dialer appends `WithMessagingPort` (a `host:port` MQ value would build `host:port:port`).

### Environment helpers

**NOT SHIPPED — plan superseded.** The `Select*` helper functions were
designed when `Environment` was expected to bundle host+region. The
shipped model keeps them orthogonal: pick the environment constant
(`types.IntegrationEnvironment`, `types.ProductionEnvironment`, …) as
the `NewConfig` argument, the region via `WithRegion(...)`, and custom
hosts via `WithAPIHost`/`WithMQHost`/`WithMessagingPort`. That covers
every `Select*` use case (including replay and fully-custom endpoints)
without a second construction vocabulary. Revisit only if a consumer
asks for one-call environment selection. Region typo (`DefaulRegion` →
`RegionDefault`) fixed; no deprecated alias survives at v1.0.0 (§0.6).

## 13. Migration path

Both internal consumers (`kollector-esport`, `ots-odds-bridge`) need ~30 lines of bootstrap-code changes. Migration guide structure:

### Bootstrap diff (kollector-esport, illustrative)

```diff
-cfg := gosdk.NewConfiguration(token.Token.String(), feedEnv, rand.IntN(1000), false)
-cfg = cfg.SetAPIURL(c.apiURL).SetMQURL(c.mqURL).SetMessagingPort(c.mqPort)
-c.feed = gosdk.NewOddsFeed(cfg)
-sb, err := c.feed.SessionBuilder()
-sCh, err := sb.SetMessageInterest(types.AllMessageInterest).Build()
-fCh, err := c.feed.Open()
+cfg := gosdk.NewConfig(token.Token.String(), feedEnv,
+    gosdk.WithNodeID(rand.IntN(1000)),
+    gosdk.WithAPIHost(c.apiURL),
+    gosdk.WithMQHost(c.mqURL),
+    gosdk.WithMessagingPort(c.mqPort),
+)
+c.client, err = gosdk.New(ctx, cfg)
+sub, err := c.client.Subscribe(ctx, gosdk.WithMessageInterest(types.AllMessageInterest))
```

Then the consumption loop changes from a 3-channel select (session/feed/close) to:

```go
for {
    select {
    case msg, ok := <-sub.Messages():
        if !ok { return }
        // handle message
    case ev := <-c.client.RecoveryEvents():
        // handle recovery event
    case ev := <-c.client.ConnectionEvents():  // NEW
        // handle connection state change
    case <-ctx.Done():
        return
    }
}
```

Manager calls update mechanically:
```diff
-prods, _ := c.feed.ProducerManager()
-avail, _ := prods.AvailableProducers()
+avail, _ := c.client.Producers(ctx)
```

```diff
-rm, _ := c.feed.RecoveryManager()
-id, _ := rm.InitiateEventOddsMessagesRecovery(producerID, urn)
+handle, _ := c.client.RecoverEventOdds(ctx, producerID, urn)
+id := handle.RequestID()  // if you only kept the request ID before; otherwise use handle.Done()/Result()/Status()
```

### Migration guide deliverable

A `MIGRATION.md` in the repo root with a side-by-side table of every old API → new API. Auto-checkable: a one-page script that greps the consumer repo for old method names and reports.

### Source compatibility

*(Original goal; superseded by the shipped v1.0.0 reshape — see §0 and
MIGRATION.md.)* `types/*` identifiers largely survive, but the value
structs, `Optional[T]` accessors, and removed manager interfaces are a
deliberate breaking change; consumers migrate via MIGRATION.md rather
than recompiling unchanged.

### Migration is not just bootstrap — recovery loops change

The bootstrap diff above is the easy part. Both consumers' message-consumption loops require deeper review:

**kollector-esport** (`services/mq/feed/client.go` in the kollector-esport repository — sibling repo, not linkable from here) currently:
- Multiplexes session messages, global recovery messages, and a close signal in one select.
- Per-producer `outOfOrderMessages` buffer (`services/mq/feed/producer.go:37-38` in that repo) holding messages received before recovery completes.
- Drives recovery via `RequestID()` arrival semantics that depend on the current (broken) recovery state machine timing.

The new event channels separate concerns differently — `RecoveryEvents` is independent of `Subscription.Messages()`. The out-of-order buffering pattern still works, but the producer-up/down notifications arrive on a separate channel with different timing. **Plan a real migration pass with the kollector team, not a mechanical rename.** Estimate: ~1–2 days of consumer-side work plus a 24h+ staging bake-in.

**ots-odds-bridge** (`connector/sdkclient/client.go` in the ots-odds-bridge repository — sibling repo, not linkable from here) is closer to the example shape and migrates more straightforwardly. It also currently doesn't call `feed.Close()` — the rewrite needs that path wired in (and the migration is a chance to add a real `defer client.Close(ctx)` plus `panic(err)` replacements at lines 511/517 with proper error handling).

### Beta tagging cadence

Pre-Phase-6 tags are **internal alphas** (`v1.0.0-alpha.N`), not consumer-facing — the public `Client` doesn't exist yet, so consumers can't actually integrate. They're useful internally for pinning a stable reference instead of branch pseudo-versions while Phases 1–5 land.

The first **consumer-facing beta** is `v1.0.0-beta.1`, cut at the end of **Phase 6** (when the public `Client` API is implemented and integration-tested). That's when `kollector-esport` and `ots-odds-bridge` can start their migration on a real tag. Subsequent `v1.0.0-beta.N` cut as bugs surface during Phase 7b. Stable `v1.0.0` after Phase 7b staging bake-in (24h minimum, 72h preferred).

## 14. Testing strategy

### Required coverage gates

- `types/`: 80%+ — pure data types, table-driven tests for URN parsing, locale handling, Optional[T] semantics.
- `internal/api/xml/`, `internal/feed/xml/`: 90%+ — golden-file decode tests for every HTTP response and AMQP envelope (the original plan was a single `internal/xml/` — split per-layer during Phase 1 once it became clear the two wire formats had nothing in common).
- `internal/api/`: 80%+ — every endpoint tested against `httptest.Server` with happy path, 4xx, 5xx, network error, and retry scenarios.
- `internal/cache/` (+ `internal/cache/lru/`): 90%+ — concurrency stress test (`go test -race`), TTL expiry, LRU eviction, single-flight dedup, cache invalidation, multi-locale fill-in, scoreboard-aliasing regression.
- `internal/recovery/`: 90%+ — exhaustive state-machine tests driven by fake tickers/handshakes; covers all transitions documented in §11.
- `internal/feed/`: 80%+ — dial-loop, channel-consumer, and process-delivery tests with an in-process AMQP fake; goroutine-leak detection via structural done-channel joins.
- `internal/factory/`: 80%+ — message and market builders against captured XML samples (covers `feedMessage`, `markets`, `unparsable`, `request_id`).
- `internal/producer/`, `internal/replay/`, `internal/sport/`, `internal/whoami/`: per-manager unit tests with mocked api/cache deps.
- `gosdk` (top-level): 70%+ — end-to-end flows: open → subscribe → close, multiple subscriptions, ctx-cancellation, reconnect.

### Coverage status (2026-07)

The gates above are the TARGET; current actuals are below them in most
packages (cache/feed/factory/recovery furthest). CI publishes a coverage
report on PRs but does not yet FAIL on the thresholds — enforcing the
gate is open work tracked alongside the remaining test build-out.

### Tools

What shipped diverges from the original plan — the test suite settled on
the standard library only:

- Plain `testing` with hand-rolled asserts (no `testify` — the
  dependency was never added; keep it that way for consistency).
- Goroutine-leak checks are done structurally per-test (waiting on
  done-channels) rather than via `go.uber.org/goleak`.
- Deterministic-time tests use fake tickers/gates instead of
  `testing/synctest` so far; `synctest` remains available (Go 1.26)
  where a future test genuinely needs virtual time.
- `httptest.Server` for API client tests.
- An in-process AMQP fake. The original plan placed this under `internal/feed/testfake/`; in practice the test-only stubs live alongside their consumers (`internal/feed/dial_ctx_test.go`, `process_delivery_test.go`, `open_concurrent_test.go`) since the surface needed per-test was small enough that a separate package added more import friction than it removed. Mechanics unchanged: `amqp091-go` exposes concrete `*amqp.Connection` / `*amqp.Channel` types, so `internal/feed/` defines local minimal interfaces covering only the methods the SDK calls (`Channel()`, `NotifyClose()`, `Close()`, `QueueDeclare()`, `QueueBind()`, `Consume()`); production wraps the real types via a thin adapter, tests provide their own implementations.

### Smoke test (planned — NOT yet implemented)

The plan: a `//go:build smoke` integration test running against the real
test environment with a token from the `TOKEN` env var — 30s of the new
client, verifying it connected, received messages, and shut down
cleanly; used pre-release to validate tags. Status: no tracked file
carries the `smoke` (or `integration`) build tag yet, so the Makefile's
`test-smoke` / `test-integration` targets currently just rerun the
ordinary suite under an unused tag. Writing the real smoke test remains
open pre-release work (the manual example runs against the test env
cover it operationally for now).

### CI

GitHub Actions on every PR to `next`:
- `go vet ./...`
- `go test -race ./...`
- `staticcheck ./...`
- `govulncheck ./...`
- Coverage REPORT published on PRs (fgrosse/go-coverage-report). The
  per-package minimums above are TARGETS — the gate does not fail the
  build yet; see "Coverage status" above.

## 15. Demo / examples

Replace the monolithic `example/main.go` with focused, runnable examples under `examples/`:

```
examples/
  basic/         # minimal: connect, subscribe, print odds changes, shutdown on signal
  recovery/     # explicit event recovery, connection-event handling
  multi_locale/ # fetch the same match in 3 locales
  replay/       # use the Replay API
  graceful/     # context-driven shutdown with deadline
  README.md     # index pointing at each
```

Each example is a self-contained `main.go` ≤ 200 lines. The `README.md` describes each. The current `example/main.go` is removed (the new `basic` is its straight-line replacement).

## 16. Dependencies (target go.mod)

```
module github.com/oddin-gg/gosdk

go 1.26.0

require (
    github.com/cenkalti/backoff/v5 v5.x
    github.com/google/uuid v1.6.0
    github.com/hashicorp/golang-lru/v2 v2.x
    github.com/rabbitmq/amqp091-go v1.11.x
    golang.org/x/sync v0.x   // singleflight
)

// Test-only dependencies: NONE — the suite is stdlib-only (see §14
// Tools). testify/goleak from the original plan were never added.
// testing/synctest is stable as of 1.26 — no clockwork shim needed.
```

Tools (`staticcheck`, `govulncheck`) — **superseded:** instead of the
originally-planned sibling `tools/` module, they are managed with the
go.mod `tool` directive (Go 1.24+) in the MAIN module (see the
`tool (…)` block in go.mod). Tool dependencies are excluded from
compilation of the SDK's packages — consumers never BUILD them — but
note the isolation is weaker than the sibling-module plan promised:
they still participate in `go list -m all`, MVS version resolution,
SBOM generation, and vulnerability-graph output for consumers.
Accepted trade-off for the simpler single-module layout. The old
`tools.go` build-tag pattern is gone.

Removed: `sirupsen/logrus`, `patrickmn/go-cache`.

## 17. Phased rollout

Each phase is independently mergeable to `next` and CI-green. No phase merges without tests for the code it adds.

### Phase 0 — Foundation (2–3 days)

The branch must compile and pass CI at the end of every phase, including this one. We do **not** delete `logrus` and `go-cache` until their replacements are wired in (Phase 3 / 6).

- Move `staticcheck`, `govulncheck` into `tools/` submodule. Update Makefile.
- Set `go.mod` directive to `go 1.26.0` (consumers cleared to bump alongside the v2.x cutover).
- **Add** new dependencies (`golang-lru/v2`, `cenkalti/backoff/v5`, `golang.org/x/sync`, `stretchr/testify`, `uber-go/goleak`). Keep `logrus` and `go-cache` for now — they're removed in Phase 6 once nothing imports them.
- Set up CI pipeline with `-race`, coverage gate (initially soft).
- Add `goleak`, `testify` scaffolding.
- Bump `amqp091-go` to v1.11.x.

### Phase 1 — Pure types & decode (2–3 days)

- Stabilize `types/*` — extend `Locale` to 12 values, fix `RegionDefault` typo, add `MessageInterest` constants if any are missing.
- Rewrite XML decoders with proper struct tags, no `<envelope>` synthesis. Split per-layer into `internal/api/xml/` (HTTP responses) and `internal/feed/xml/` (AMQP envelopes) — see §5.
- Golden-file tests for every message type using captures from the test-env smoke log.
- URN, routing-key parsing in `internal/feed/` — table-driven tests.

### Phase 2 — HTTP API client (2 days)

- New `internal/api/Client`: ctx-aware, slog-logged, exponential backoff via `backoff/v5`, body-close on every retry, network-error retry, header canonicalization (`Set` not direct map access), no `count++` bug in replay-start params.
- `httptest.Server`-backed test for every endpoint.

### Phase 3 — Cache layer (3–4 days)

- Generic `EventCache[K, V]` over `golang-lru/v2` + `singleflight`.
- Per-catalog map+RWMutex caches (a shared `StaticCache[K, V]` was prototyped, never wired in, and later removed as dead code).
- Per-entity cache wrappers (Match, Competitor, Player, Tournament, Fixture, MarketDescription, MarketVoidReasons, Sport, MatchStatus).
- All field access in cached entries protected by per-entry mutex (no partial locking).
- Tests: concurrency stress (`-race`), TTL expiry, LRU eviction, single-flight dedup, locale fill-in, public Clear methods.

### Phase 4 — AMQP feed layer (3–4 days)

- New `internal/feed/Client`: single-goroutine reconnect loop, ctx-driven shutdown, backoff, atomic-pointer connection.
- `internal/feed/ChannelConsumer` (renamed from the original plan's `Consumer`): ctx-cancellable channel sends, no recursion, no synthesized `<envelope>`. Internal manual-ack: `noAck=false` on `Consume`, `delivery.Ack(false)` only after the decoded message is admitted to the subscription buffer.
- In-process AMQP fakes alongside their tests (`dial_ctx_test.go`, `process_delivery_test.go`, `open_concurrent_test.go`) — the planned `internal/feed/testfake/` package was inlined per §14 once the surface stayed small.
- Tests: routing-key parsing, reconnect backoff, ctx-cancellation, goroutine leak (`goleak`), and explicit backpressure tests that prove a stalled subscription stops the broker after `prefetch` unacked deliveries.
- End of phase: cut `v1.0.0-alpha.N` (internal-only — public `Client` not yet wired).

### Phase 5 — Recovery state machine (3 days)

- One recovery actor goroutine running one state machine, as described in §11.
- Mock clock; full state-transition coverage.
- Replaces all of `internal/recovery/` from scratch.

### Phase 6 — Public Client & cutover (4–5 days)

- New `gosdk.Client` wiring it all together.
- Lazy AMQP open via `Subscribe` and explicit `Connect` (mutex + state machine, NOT `sync.Once` — failed Connect must be retryable).
- `Subscribe`, `RecoveryEvents`, `ConnectionEvents`, `APIEvents`, polling getters (`ConnectionState`, `ProducerStatus`, `EventRecoveryStatus`), all manager-equivalent methods.
- New `Replay` subtype.
- Functional-options config.
- **Drop** `logrus` and `go-cache` from `go.mod` — at this point nothing imports them.
- Integration tests (open → subscribe → drain → close, multi-subscription, reconnect under load).
- `MIGRATION.md`.
- **End of phase: cut `v1.0.0-beta.1`** — first consumer-facing tag. `kollector-esport` and `ots-odds-bridge` migration starts here.

### Phase 7a — Examples & migration prep (1–2 days)

- New `examples/` directory replacing `example/main.go`.
- `README.md` updates pointing at examples and migration guide.
- Final touch-ups to `MIGRATION.md` based on Phase-6 integration findings.
- Optional: codemod script for mechanical renames in consumer repos.

### Phase 7b — Consumer migration & staging bake-in (1–2 weeks calendar)

This phase is **calendar-bound, not engineer-bound** — most of the elapsed time is staging soak, not coding.

- Update `kollector-esport` on a feature branch; run its integration tests; deploy to staging.
- Update `ots-odds-bridge` on a feature branch; run its integration tests; deploy to staging.
- Soak in staging for **at least 24 hours of representative traffic per consumer**, ideally 72h covering at least one weekend live-event window.
- Cut `v1.0.0-beta.N` tags as bugs surface during bake-in and get fixed (the first beta was cut at end of Phase 6 — see §13).
- After bake-in completes cleanly: cut stable `v1.0.0` tag.

### Total time

| Track | Effort | Calendar |
|---|---|---|
| **Phases 0–6 (engineering)** | 4–5 engineer-weeks of focused work | ~3 weeks calendar with two engineers in parallel on phases 1–4; ~4–5 weeks solo |
| **Phase 7a (examples)** | 1–2 days | Same |
| **Phase 7b (bake-in)** | <1 day of engineer time per consumer + monitoring | 1–2 weeks calendar — staging soak gates the cutover |
| **Total to consumer-facing beta** | ~4–5 weeks | End of Phase 6 |
| **Total to stable v1.0.0** | ~5–7 weeks | After Phase 7b bake-in |

Phases 1–4 are mostly independent and can run in parallel across two engineers. Phase 5 (recovery state machine) is on the critical path — it depends on Phase 4 (feed) and Phase 2 (api) and gates Phase 6.

## 18. Risks

| Risk | Impact | Mitigation |
|---|---|---|
| Recovery state-machine rewrite changes observable behavior under edge cases (e.g., when producers flap) | Medium | Drive tests from real-world traces captured in the smoke run; cover specific scenarios reported as bugs by current consumers. |
| LRU eviction surprises a consumer that assumed unbounded cache | Low | Default capacities are generous (5k entries for event/variant caches, 10k players); no public cache-size option shipped — expose `WithCacheSize(...)` later if a consumer needs it. |
| Locale enum expansion breaks downstream pattern matches on a closed switch | Low | `Locale` stays a string alias; consumers' `switch` statements with a `default` keep compiling and treat new locales as default. |
| `testing/synctest` stabilization (Go 1.26) lands after consumer cutover plan is locked | Resolved | Consumers cleared to bump to 1.26 alongside the v2.x SDK; `testing/synctest` is stable and AVAILABLE — not yet used (the suite settled on fake tickers/handshakes, see §14 Tools); `clockwork` shim never landed. |
| `go 1.26` features unstable when consumer floor is 1.24 | Resolved | Consumer floor raised to 1.26; module directive is `go 1.26.0`. The SDK is free to use 1.25 / 1.26 stdlib idioms (`sync.WaitGroup.Go`, stable `testing/synctest`, etc.). |
| Migration friction in consumer repos | Medium | Migration guide + a small codemod script (`gosdk-migrate`) that does mechanical renames (`feed.ProducerManager().AvailableProducers()` → `client.Producers(ctx)`). |
| Hidden behavior dependencies in `kollector-esport`'s out-of-order message buffer (it relies on current recovery-state semantics) | High | Run kollector against the new SDK on a staging environment for 24h+ before promoting beta to stable. Allow real migration time on the consumer side — see §13. |
| Performance regression vs current implementation | Low | The current implementation is not optimized; the new one isn't slower in any obvious way. Benchmark the per-message hot path (XML decode + market description lookup) and compare. |

## 19. Open questions

(The four reviewer-flagged decisions are now resolved in §0. The list below is what's still unresolved.)

1. ~~**MaxInactivitySeconds default**~~ **RESOLVED:** default kept at 20s (matches Java/.NET). Renamed surface as part of v2's `time.Duration`-everywhere clean-up — `MaxInactivitySeconds() int` and `MaxRecoveryExecutionMinutes() int` on the internal config interface became `MaxInactivity() time.Duration` and `MaxRecoveryExecution() time.Duration`. Drops the `int(d.Seconds())` round-trip in `configAdapter` (which truncated sub-second values to 0) and the `float64(...)` wrappers at the recovery actor's call sites. The interface itself was relocated from `types.OddsFeedConfiguration` to `internal/config.Config` (it's purely internal-facing — consumers construct via `gosdk.NewConfig(...) + WithX(...)` and never implement it). The legacy no-op `Set*` methods on the interface were dropped; nothing called them.
2. ~~**InitialSnapshotTime semantics**~~ **RESOLVED:** `time.Duration` (matches Java's `Duration` shape, Go-idiomatic). Option signature: `gosdk.WithInitialSnapshotTime(d time.Duration)`. Current gosdk has no equivalent field — this is a pure parity addition for .NET/Java, no behavior to preserve.
3. ~~**Connection events on reconnect**~~ **RESOLVED:** first transition only. Sequence: `Disconnected{err}` once on drop → `Reconnecting` once when retry loop starts → per-attempt failures go to `slog.Warn(attempt=N, err)` only (no event) → `Connected` on success. A second drop *during* the reconnecting state must not re-emit `Reconnecting` — the loop just keeps going. Matches Java/.NET (which fire once, not per attempt). Polling `ConnectionState()` covers "still trying" for any consumer that needs it. A future `WithVerboseConnectionEvents()` opt-in can add per-attempt events if there's ever an ask.
4. **Replay session shape** — Java/.NET have a separate `IReplayOddsFeed` / `ReplayFeed` type. We're folding it into `Subscribe(ctx, gosdk.WithReplay())`. Confirm this is acceptable or split into a `ReplayClient` to mirror the references more closely.
5. ~~**`ExceptionHandlingStrategy` scope**~~ **RESOLVED:** message-processing only (AMQP consumer decode-and-route). Does NOT apply to `Client.X(ctx, ...)` API methods (Go's `(T, error)` is always the contract) or to background goroutines (recovery actors, reconnect — they always log-and-continue, otherwise a transient blip permanently downs a producer). See §10 Exception strategy for the full scope rule.
6. **Logger replacement at runtime** — should `client.SetLogger(*slog.Logger)` exist, or is logger immutable post-construction? Lean toward immutable.
7. **Codemod script** — worth writing or just a migration guide table?
8. ~~**Recovery handle GC grace period**~~ **RESOLVED:** 5 minutes (constant `recovery.HandleGCGracePeriod`). Generous enough for a consumer that polls `EventRecoveryStatus(requestID)` minutes after initiating recovery; cheap because completed handles are tiny and GC happens on the actor's tick. A consumer that needs longer retention should cache `(requestID, outcome)` itself rather than rely on SDK retention.
9. **User-facing manual-ack opt-in** — should we offer `WithManualAck()` exposing ack semantics to users (for at-least-once / exactly-once integrations on top), or leave that for v2.1+ if anyone asks? Lean toward "leave for later" — no current ask. Note this is separate from §0.6 (which is internal manual-ack, decided).
10. **Body redaction completeness** — the redaction substring set covers the access token by default. Should we expose `WithAPICallRedaction(substrings ...string)` for callers who route additional secrets through the SDK (e.g., custom headers in a future API)? Lean toward yes, deferred to first concrete need.

---

## Appendix A — Mapping current → new at a glance

| Old | New |
|---|---|
| `gosdk.NewConfiguration(...).SetX(...)` | `gosdk.NewConfig(..., gosdk.WithX(...))` |
| `gosdk.NewOddsFeed(cfg)` | `gosdk.New(ctx, cfg)` (no separate Open) |
| `feed.SessionBuilder().SetMessageInterest(x).Build()` | `client.Subscribe(ctx, gosdk.WithMessageInterest(x))` |
| `feed.Open()` | (split: API/cache setup → `New`; AMQP connect → first `Subscribe` or explicit `client.Connect(ctx)`) |
| `feed.Close()` | `client.Close(ctx)` (idempotent, ctx-aware) |
| `feed.BookmakerDetails()` | `client.BookmakerDetails(ctx)` |
| `feed.ProducerManager().AvailableProducers()` | `client.Producers(ctx)` |
| `feed.ProducerManager().ActiveProducers()` | `client.ActiveProducers(ctx)` |
| `feed.ProducerManager().GetProducer(id)` | `client.Producer(ctx, id)` |
| `feed.ProducerManager().SetProducerState(id, b)` | `client.SetProducerEnabled(ctx, id, b)` |
| `feed.RecoveryManager().InitiateEventOddsMessagesRecovery(p, e)` | `client.RecoverEventOdds(ctx, p, e)` — returns `*RecoveryHandle` instead of bare `requestID` |
| `feed.RecoveryManager().InitiateEventStatefulMessagesRecovery(p, e)` | `client.RecoverEventStateful(ctx, p, e)` — returns `*RecoveryHandle` instead of bare `requestID` |
| `feed.MarketDescriptionManager().MarketDescriptions()` | `client.MarketDescriptions(ctx, locales...)` |
| `feed.MarketDescriptionManager().MarketDescriptionByIDAndVariant(id, v)` | `client.MarketDescription(ctx, id, v, locales...)` |
| `feed.MarketDescriptionManager().MarketVoidReasons()` | `client.MarketVoidReasons(ctx)` |
| `feed.SportsInfoManager().Sports()` | `client.Sports(ctx, locales...)` |
| `feed.SportsInfoManager().Match(urn)` | `client.Match(ctx, urn, locales...)` |
| `feed.SportsInfoManager().ActiveTournaments()` | `client.ActiveTournaments(ctx, locales...)` |
| `feed.SportsInfoManager().Competitor(urn)` | `client.Competitor(ctx, urn, locales...)` |
| `feed.SportsInfoManager().FixtureChanges(after)` | `client.FixtureChanges(ctx, after, locales...)` |
| `feed.ReplayManager().StartReplay(...)` | `client.Replay().Start(ctx, opts...)` |
| `feed.ReplayManager().StopReplay()` | `client.Replay().Stop(ctx)` |
| `feed.ReplayManager().ClearReplay()` | `client.Replay().Clear(ctx)` |
| `feed.ReplayManager().Add/RemoveEvent(urn)` | `client.Replay().AddEvent/RemoveEvent(ctx, urn)` |
| `feed.ReplayManager().GetReplayList()` | `client.Replay().List(ctx)` |
| (no equivalent) | `client.Replay().Status(ctx)` (NEW) |
| (no equivalent) | `client.Replay().StopAndClear(ctx)` (NEW) |
| (no equivalent) | `client.Connect(ctx)` (NEW; explicit AMQP connect — optional) |
| (no equivalent) | `client.ConnectionEvents()` + `client.ConnectionState()` (NEW) |
| (no equivalent) | `client.RecoveryEvents()` + `client.ProducerStatus(id)` + `client.EventRecoveryStatus(reqID)` (NEW polling shape) |
| (no equivalent) | `*RecoveryHandle` (`Done()` / `Result()` / `Status()`) — reliable per-request completion (NEW) |
| (no equivalent) | `Subscription.Done()` + `Subscription.Err()` modeled on `context.Context` (NEW) |
| (no equivalent) | `WithAMQPPrefetch(n)` / `WithSubscriptionBuffer(n)` — explicit backpressure knobs (NEW) |
| (no equivalent) | `client.APIEvents()` + `WithAPICallLogging(level)` (NEW; explicit .NET client ask) |
| (no equivalent) | `client.ClearMatch/Tournament/Competitor/Player(...)` (NEW) |
| (no equivalent) | `client.SetProducerRecoveryFromTimestamp(...)` (NEW; was internal-only) |

**Note:** Appendix A is illustrative, not exhaustive. Methods like `Player`, `MatchesFor`, `LiveMatches`, `ListMatches`, `AvailableTournaments`, `Sport(id)`, etc. follow the same mechanical mapping (manager → direct method on `Client`, with `ctx` first and `locales ...types.Locale` last). Likewise every config option moves from `cfg.SetX(...)` chained-setter form to `gosdk.WithX(...)` functional-option form. The full list is in §4.

## Appendix B — Verified parity gaps closed by this rewrite

(From the cross-SDK audit captured under `/Users/dsaiko/.claude/projects/.../memory/sdk_caching_localization.md` and the `next`-branch analysis.)

1. ✅ Per-call locale on every query method.
2. ✅ Per-message locale — `oddsChange.Markets()` is unchanged (no locale param, matching the existing `types.OddsChange` shape); locale lives on the per-market accessor `market.Name(locale)` returning `Optional[string]`, which reads from preloaded/prefetched cache. Returns `None` if absent (consumer must list locales in `WithPreloadLocales(...)` or prefetch via `client.MarketDescription(ctx, ...)`). No hidden synchronous I/O from message accessors.
3. ✅ Public cache invalidation on managers.
4. ✅ Wider locale enum (12 values vs current 3).
5. ✅ Maintained cache library (`golang-lru/v2` vs unmaintained `go-cache`).
6. ✅ Connection-state observability (`ConnectionEvents()`).
7. ✅ `ExceptionHandlingStrategy` config.
8. ✅ `InitialSnapshotTime` config.
9. ✅ `HTTPClientTimeout` config.
10. ✅ `SetProducerRecoveryFromTimestamp` on public surface.
11. ➖ `SelectReplay` / `SelectCustom` environment helpers — superseded, not shipped: environment constants + `WithRegion`/`WithAPIHost`/`WithMQHost` cover the use cases (see §12 Environment helpers).
12. ✅ Replay status query and `StopAndClear`.
13. ✅ Logger injection (`WithLogger(*slog.Logger)`).
14. ✅ `context.Context` propagation throughout.
15. ✅ API call logging — debug-level slog automatically; opt-in `APIEvent` channel with selectable verbosity (`WithAPICallLogging`). Closes Java's `onRawApiDataReceived` parity gap and the explicit .NET client ask.
