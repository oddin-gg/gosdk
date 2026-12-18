package gosdk

import (
	"errors"

	"github.com/oddin-gg/gosdk/internal/api"
	"github.com/oddin-gg/gosdk/internal/cache"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/internal/sdkerr"
)

// APIError is the typed error surfaced (wrapped) by catalog / entity /
// recovery methods when an HTTP API call fails: non-2xx responses, and
// 2xx responses whose decoded envelope carries a non-OK response_code.
// Branch on it with errors.As instead of parsing error strings:
//
//	var apiErr *gosdk.APIError
//	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound { ... }
//	if errors.As(err, &apiErr) && apiErr.Code != "" { /* envelope code */ }
//
// Type ALIAS to the internal implementation (same pattern as
// RecoveryHandle): the concrete type lives in internal/api, which
// consumers cannot import — without this alias the advertised errors.As
// pattern was unusable outside the SDK. Its exported field set
// (Method, Path, Status, Code, Message) is public v1.0.0 contract.
type APIError = api.Error

// BrokerError is surfaced (wrapped) when the message broker refuses or closes
// a connection or channel: Connect, Subscribe and the connection events carry
// it. Branch on the AMQP reply code with errors.As:
//
//	var be *gosdk.BrokerError
//	if errors.As(err, &be) && be.Code == 403 { /* access refused */ }
//
// The broker's reply as the AMQP library returned it is deliberately not part
// of the chain: its text can quote the access token, which is the AMQP user
// name. The library's own fixed-text errors (amqp.ErrCredentials,
// amqp.ErrVhost, amqp.ErrSASL, amqp.ErrChannelMax and the like) are kept and
// match with errors.Is. Reason is the broker's text with the token removed
// (empty if it could not be made safe).
type BrokerError = sdkerr.BrokerError

// Exported sentinel errors (NEXT.md §10). Match with errors.Is.
var (
	// ErrAlreadyClosed is returned when an operation is attempted on a
	// Client that is closing or closed — Connect, Subscribe, Recover*,
	// and the replay broker-open path all report it — and it is the
	// terminal cause on Subscription.Err() when the parent Client's
	// Close aborted the subscription. Catalog/entity methods that hit
	// the HTTP layer after Close surface it too (the internal API
	// client's closed-error wraps this sentinel); reads served entirely
	// from a warm cache may still SUCCEED after Close — cached data
	// needs no I/O and remains valid.
	ErrAlreadyClosed = sdkerr.ErrClosed

	// ErrInvalidConfig is returned (wrapped, with detail) by New when
	// the supplied Config cannot possibly work: missing access token,
	// or an environment/region combination that resolves to no API or
	// MQ endpoint.
	ErrInvalidConfig = errors.New("gosdk: invalid configuration")

	// ErrProducerNotFound is returned by Client.Producer (and the
	// other by-id producer operations) when the id is not in the
	// producer catalog. Pre-fix an unknown id fabricated a synthetic
	// active/enabled producer — indistinguishable from a real catalog
	// member. Match with errors.Is.
	ErrProducerNotFound = producer.ErrProducerNotFound

	// ErrRecoveryStartTooOld is returned (wrapped) by
	// Client.SetProducerRecoveryFromTimestamp when a nonzero start is older than the
	// producer's stateful recovery window, which the server will not serve. A persisted
	// Producer.TimestampForRecovery is not clamped, so a restart after a downtime longer
	// than the window always meets it. Match with errors.Is.
	//
	// Two fallbacks, both only before Connect: after it a retry with the zero time
	// returns nil and changes nothing, the first recovery still uses the start set
	// before. A consumer that keeps its own state takes a start just inside the window:
	// the producer's window (Producer.StatefulRecoveryWindowInMinutes) back from now,
	// plus the SDK's edge margin (one minute, at most a quarter of the window). It still
	// covers a match that closed during the downtime. The zero time suits a fresh start
	// only: it clears the start, so the request has no start of its own, and with the
	// default settings it recovers only the matches that are not closed or cancelled
	// (with WithInitialSnapshotTime, that interval back from the producer's time when
	// the subscription opens).
	ErrRecoveryStartTooOld = producer.ErrRecoveryStartTooOld

	// ErrManagerNotOpen is returned by feed-dependent operations
	// (RecoverEventOdds, RecoverEventStateful) invoked before the feed
	// pipeline is up — call Connect first, or let Subscribe lazy-connect
	// (see doc.go "API-only mode"). Match with errors.Is; retryable
	// once the client is connected.
	ErrManagerNotOpen = errors.New("gosdk: recovery manager not open (call Connect first)")

	// ErrNoEventReceiver is returned by RecoverEventOdds and
	// RecoverEventStateful when no subscription of the client can receive
	// the event's messages: no subscription receives the producer at all,
	// or the ones that do are bound to other events
	// (WithSpecificEvents). The recovery is refused before any request is
	// sent, nothing is tracked and no pending slot is taken. Match with
	// errors.Is; it is retryable once a subscription that receives the
	// event is open. A subscription of any other interest counts as a
	// receiver, a high- or low-priority-only one included, though an odds
	// event recovery replays high-priority messages only and a stateful
	// one low-priority only: a subscription bound to the other priority
	// takes the snapshot_complete, which has no priority, but none of the
	// replay. The SDK matches a specified-events subscription on the
	// event's canonical replay key (prefix "od", a competitor as a
	// tournament, the same number), and the subscription counts only if it
	// is bound literally to that key: prefix and type are compared as text,
	// while the number is compared as an integer (types.URN.ID), so
	// od:match:01 and od:match:1 are the same key.
	ErrNoEventReceiver = recovery.ErrNoEventReceiver

	// ErrItemNotFound is the "definitive absence" sentinel on catalog /
	// entity lookups (Sport, Match, Tournament, MarketDescription,
	// player, fixture and match-status reads, …): the lookup — and any
	// API fetch
	// it triggered — completed without a transport failure, but the
	// requested entity does not exist upstream. Distinguishes "API said
	// no such item" (not retryable) from API/network errors (see
	// APIError; often retryable). Match with errors.Is. Alias of the
	// internal cache sentinel — internal wrap sites promised errors.Is
	// classification, but the sentinel lived in internal/cache, which
	// consumers cannot import to name it.
	ErrItemNotFound = cache.ErrItemNotFoundInCache

	// ErrMarketLocaleIncomplete is returned (wrapped) by market-
	// description reads when the requested locales were LOADED but the
	// upstream catalog carries no (or malformed, skipped-at-decode)
	// entry for this market in some requested locale. Unlike a
	// transient failure, retrying will not help until the upstream
	// catalog itself changes. Match with errors.Is.
	ErrMarketLocaleIncomplete = cache.ErrMarketLocaleIncomplete

	// ErrSportLocaleIncomplete is returned (wrapped) by Sport when the
	// requested locales were LOADED but the sport catalog carries no
	// name/abbreviation for that sport in some requested locale (the
	// sport is present in a subset of the requested locales only). The
	// sport-catalog analogue of ErrMarketLocaleIncomplete; Sports omits
	// such sports rather than returning partially-localized entries.
	// Retrying will not help until the upstream catalog itself changes.
	// Match with errors.Is.
	ErrSportLocaleIncomplete = cache.ErrSportLocaleIncomplete

	// ErrRecoveryMarkersOverflow is the terminal cause on Subscription.Err() of a
	// subscription that WithRecoveryMarkers owed more recovery markers than its consumer
	// took: Messages() was not read while recoveries kept ending, and the markers waiting
	// for admission to Messages() reached the bound (1024, on top of its buffer). The subscription is ended, its waiting markers released, and
	// its stream closed; the consumer reads what Messages() holds, then subscribes again.
	// Match with errors.Is.
	ErrRecoveryMarkersOverflow = errors.New("gosdk: too many recovery markers waiting: Messages() is not being read")

	// ErrLocaleNotLoaded signals that a localized lookup was asked for a
	// locale that was not requested/preloaded. Public entity VALUE
	// accessors no longer return it directly — they expose per-locale data
	// as Optional[T] (a missing locale is None, not an error). It is
	// surfaced (wrapped) on the internal enrichment / feed-processing
	// paths and, most visibly, as the terminal cause when a subscription
	// using the throw-on-missing locale strategy hits an unloaded locale.
	// Distinct from ErrItemNotFound: the entity exists, the locale was
	// simply not loaded. Match with errors.Is.
	ErrLocaleNotLoaded = cache.ErrLocaleNotLoaded
)
