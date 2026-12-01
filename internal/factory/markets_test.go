package factory

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/types"
)

// stubMarketData is a tiny types.MarketData implementation for tests.
type stubMarketData struct {
	marketName  string
	marketErr   error
	outcomeName string
	outcomeErr  error
}

func (s *stubMarketData) MarketName(_ context.Context, _ types.Locale) (*string, error) {
	if s.marketErr != nil {
		return nil, s.marketErr
	}
	if s.marketName == "" {
		return nil, nil
	}
	return &s.marketName, nil
}

func (s *stubMarketData) OutcomeName(_ context.Context, _ string, _ types.Locale) (*string, error) {
	if s.outcomeErr != nil {
		return nil, s.outcomeErr
	}
	if s.outcomeName == "" {
		return nil, nil
	}
	return &s.outcomeName, nil
}

// --- ConvertFeedMarketStatus ---

func TestConvertFeedMarketStatus(t *testing.T) {
	cases := map[feedXML.MarketStatus]types.MarketStatus{
		feedXML.MarketStatusActive:     types.ActiveMarketStatus,
		feedXML.MarketStatusDeactived:  types.DeactivatedMarketStatus,
		feedXML.MarketStatusSuspended:  types.SuspendedMarketStatus,
		feedXML.MarketStatusHandedOver: types.HandedOverMarketStatus,
		feedXML.MarketStatusSettled:    types.SettledMarketStatus,
		feedXML.MarketStatusCancelled:  types.CancelledMarketStatus,
		feedXML.MarketStatusDefault:    types.UnknownMarketStatus,
	}
	for in, want := range cases {
		s := in
		if got := ConvertFeedMarketStatus(&s); got != want {
			t.Errorf("status %d: got %v, want %v", in, got, want)
		}
	}
	// nil input → Unknown.
	if got := ConvertFeedMarketStatus(nil); got != types.UnknownMarketStatus {
		t.Errorf("nil status: got %v, want Unknown", got)
	}
}

// --- resolveMarketName / resolveOutcomeName ---

func TestResolveMarketName(t *testing.T) {
	ctx := t.Context()
	if got, ok := resolveMarketName(ctx, nil, types.EnLocale); ok {
		t.Errorf("nil md should return ok=false, got %q ok=%v", got, ok)
	}
	md := &stubMarketData{marketName: "1x2"}
	if got, ok := resolveMarketName(ctx, md, types.EnLocale); !ok || got != "1x2" {
		t.Errorf("got (%q, %v), want (\"1x2\", true)", got, ok)
	}
	mdErr := &stubMarketData{marketErr: errors.New("boom")}
	if got, ok := resolveMarketName(ctx, mdErr, types.EnLocale); ok {
		t.Errorf("error path should return ok=false, got %q ok=%v", got, ok)
	}
	mdNil := &stubMarketData{}
	if got, ok := resolveMarketName(ctx, mdNil, types.EnLocale); ok {
		t.Errorf("nil-name path should return ok=false, got %q ok=%v", got, ok)
	}
}

func TestResolveOutcomeName(t *testing.T) {
	ctx := t.Context()
	if _, ok := resolveOutcomeName(ctx, nil, "1", types.EnLocale); ok {
		t.Error("nil md should return ok=false")
	}
	md := &stubMarketData{outcomeName: "home"}
	if got, ok := resolveOutcomeName(ctx, md, "1", types.EnLocale); !ok || got != "home" {
		t.Errorf("got (%q, %v), want (\"home\", true)", got, ok)
	}
	mdErr := &stubMarketData{outcomeErr: errors.New("boom")}
	if got, ok := resolveOutcomeName(ctx, mdErr, "1", types.EnLocale); ok {
		t.Errorf("error should return ok=false, got %q ok=%v", got, ok)
	}
}

// --- MarketFactory.extractSpecifiers ---

func TestMarketFactory_ExtractSpecifiers(t *testing.T) {
	mf := MarketFactory{logger: log.New(nil)}
	cases := []struct {
		name string
		in   *string
		want map[string]string
	}{
		{
			name: "nil",
			in:   nil,
			want: map[string]string{},
		},
		{
			name: "empty",
			in:   ptrStr(""),
			want: map[string]string{},
		},
		{
			name: "single",
			in:   ptrStr("total=1.5"),
			want: map[string]string{"total": "1.5"},
		},
		{
			name: "multiple",
			in:   ptrStr("score=1:1|sideofthe2nd=home"),
			want: map[string]string{"score": "1:1", "sideofthe2nd": "home"},
		},
		{
			// v2.24 F3: pre-fix the parser used strings.Split(part, "=")
			// which yielded a 3-element slice and rejected the whole
			// specifier. strings.Cut splits on the FIRST '=' so values
			// with '=' (opaque base64-ish payloads etc.) survive.
			name: "value contains equals",
			in:   ptrStr("opaque=a=b=c"),
			want: map[string]string{"opaque": "a=b=c"},
		},
		{
			// Defence: an empty key (leading '=') stays rejected.
			name: "leading equals rejected",
			in:   ptrStr("=lonelyvalue"),
			want: map[string]string{},
		},
		{
			// Defence: a part with no '=' at all is still rejected
			// (key without value is meaningless).
			name: "no equals rejected",
			in:   ptrStr("total"),
			want: map[string]string{},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mf.extractSpecifiers(c.in)
			if len(got) != len(c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
			for k, v := range c.want {
				if got[k] != v {
					t.Errorf("key %q: got %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

// --- MarketFactory.buildOutcomeOdds ---

func TestMarketFactory_BuildOutcomeOdds(t *testing.T) {
	mf := MarketFactory{logger: log.New(nil), locales: []types.Locale{types.EnLocale}}
	md := &stubMarketData{outcomeName: "home"}
	odds := float32(1.5)
	prob := float32(0.6)
	active := int(1)

	got := mf.buildOutcomeOdds(t.Context(), feedXML.Outcome{
		ID:            "1",
		Odds:          &odds,
		Probabilities: &prob,
		Active:        &active,
	}, md)

	if got.ID != "1" {
		t.Errorf("ID = %q", got.ID)
	}
	if got.Name(types.EnLocale).ValueOr("") != "home" {
		t.Errorf("Name = %v", got.Name(types.EnLocale))
	}
	if !got.IsActive {
		t.Error("IsActive should be true when Active=1")
	}
	if v, ok := got.DecimalOdds.Get(); !ok || v != 1.5 {
		t.Errorf("DecimalOdds = %v, want Some(1.5)", got.DecimalOdds)
	}
	if v, ok := got.Probability.Get(); !ok || v != 0.6 {
		t.Errorf("Probability = %v, want Some(0.6)", got.Probability)
	}
}

func TestMarketFactory_BuildOutcomeOdds_InactiveDefault(t *testing.T) {
	mf := MarketFactory{logger: log.New(nil), locales: []types.Locale{types.EnLocale}}
	md := &stubMarketData{}
	got := mf.buildOutcomeOdds(t.Context(), feedXML.Outcome{ID: "1"}, md)
	if got.IsActive {
		t.Error("IsActive should default to false when Active is nil")
	}
}

// --- MarketFactory.buildOutcomeSettlement ---

func TestMarketFactory_BuildOutcomeSettlement(t *testing.T) {
	mf := MarketFactory{logger: log.New(nil), locales: []types.Locale{types.EnLocale}}
	md := &stubMarketData{outcomeName: "draw"}

	cases := []struct {
		name       string
		feedResult *feedXML.OutcomeResult
		want       types.OutcomeResult
	}{
		{"lost", ptrFR(feedXML.OutcomeResultLost), types.LostOutcomeResult},
		{"won", ptrFR(feedXML.OutcomeResultWon), types.WonOutcomeResult},
		{"undecided", ptrFR(feedXML.OutcomeResultUndecidedYet), types.UndecidedYetOutcomeResult},
		{"nil", nil, types.UnknownOutcomeResult},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mf.buildOutcomeSettlement(t.Context(), feedXML.Outcome{ID: "1", Result: c.feedResult}, md)
			if got.OutcomeResult != c.want {
				t.Errorf("got %v, want %v", got.OutcomeResult, c.want)
			}
		})
	}
}

// TestMarketWithSettlement_VoidReason_Plumbing is the regression for
// the v2.x parity fix: bet_settlement markets carry void_reason_id /
// void_reason_params, and MarketWithSettlement must surface them as
// Optional[int] / Optional[string] (parity with .NET's
// IMarketWithSettlement which inherits from IMarketCancel).
//
// Verifies the FromPtr → Optional conversion the factory uses (without
// going through the full BuildMarketWithSettlement pipeline, which
// requires a fully-wired MarketDataFactory + cache).
func TestMarketWithSettlement_VoidReason_Plumbing(t *testing.T) {
	t.Run("present", func(t *testing.T) {
		id := int(7)
		params := "k=v"
		market := &feedXML.MarketWithOutcome{
			MarketAttributes: feedXML.MarketAttributes{ID: 42},
			VoidReasonID:     &id,
			VoidReasonParams: &params,
		}
		out := types.MarketWithSettlement{
			Market:           types.Market{ID: market.ID},
			VoidReasonID:     types.FromPtr(market.VoidReasonID),
			VoidReasonParams: types.FromPtr(market.VoidReasonParams),
		}
		if v, ok := out.VoidReasonID.Get(); !ok || v != 7 {
			t.Errorf("VoidReasonID = %v, want Some(7)", out.VoidReasonID)
		}
		if v, ok := out.VoidReasonParams.Get(); !ok || v != "k=v" {
			t.Errorf("VoidReasonParams = %v, want Some(\"k=v\")", out.VoidReasonParams)
		}
	})
	t.Run("absent", func(t *testing.T) {
		market := &feedXML.MarketWithOutcome{
			MarketAttributes: feedXML.MarketAttributes{ID: 42},
		}
		out := types.MarketWithSettlement{
			Market:           types.Market{ID: market.ID},
			VoidReasonID:     types.FromPtr(market.VoidReasonID),
			VoidReasonParams: types.FromPtr(market.VoidReasonParams),
		}
		if out.VoidReasonID.IsSet() {
			t.Errorf("VoidReasonID = %v, want None", out.VoidReasonID)
		}
		if out.VoidReasonParams.IsSet() {
			t.Errorf("VoidReasonParams = %v, want None", out.VoidReasonParams)
		}
	})
}

func TestMarketFactory_BuildOutcomeSettlement_VoidFactor(t *testing.T) {
	mf := MarketFactory{logger: log.New(nil), locales: []types.Locale{types.EnLocale}}
	md := &stubMarketData{}
	full := float32(1.0)
	half := float32(0.5)
	other := float32(0.25)

	cases := []struct {
		name string
		vf   *float32
		want types.Optional[types.VoidFactor]
	}{
		{"nil", nil, types.None[types.VoidFactor]()},
		{"full", &full, types.Some(types.VoidFactorRefundFull)},
		{"half", &half, types.Some(types.VoidFactorRefundHalf)},
		{"other", &other, types.None[types.VoidFactor]()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mf.buildOutcomeSettlement(t.Context(), feedXML.Outcome{ID: "1", VoidFactor: c.vf}, md)
			switch {
			case !c.want.IsSet() && got.VoidFactor.IsSet():
				t.Errorf("want None, got %v", got.VoidFactor)
			case c.want.IsSet() && !got.VoidFactor.IsSet():
				t.Errorf("want %v, got None", c.want)
			case c.want.IsSet() && got.VoidFactor.Value() != c.want.Value():
				t.Errorf("want %v, got %v", c.want, got.VoidFactor)
			}
		})
	}
}

// BuildMarket / BuildMarketWith* depend on a wired-up
// MarketDescriptionFactory + cache; they're exercised through the
// gosdk client tests (httptest with a real fixture server) rather
// than here. This file covers the pure-helper logic.

// --- helpers ---

func ptrStr(s string) *string                              { return &s }
func ptrFR(r feedXML.OutcomeResult) *feedXML.OutcomeResult { return &r }

// countingMarketData counts cache lookups, so the opt-out test can
// assert the work was SKIPPED and not merely discarded.
type countingMarketData struct {
	marketCalls  int
	outcomeCalls int
}

func (c *countingMarketData) MarketName(_ context.Context, _ types.Locale) (*string, error) {
	c.marketCalls++
	name := "1x2"
	return &name, nil
}

func (c *countingMarketData) OutcomeName(_ context.Context, _ string, _ types.Locale) (*string, error) {
	c.outcomeCalls++
	name := "home"
	return &name, nil
}

// TestResolveNames_OptOut pins WithMessageNameResolution(false). The stub
// returns a good name, so a broken gate fails on both the call count and
// the non-nil map rather than passing by accident.
func TestResolveNames_OptOut(t *testing.T) {
	locales := []types.Locale{types.EnLocale, types.RuLocale}

	off := NewMarketFactory(nil, locales, false, log.New(nil))
	md := &countingMarketData{}

	if names := off.resolveMarketNames(t.Context(), md); names != nil {
		t.Fatalf("market names = %v, want nil", names)
	}
	if names := off.resolveOutcomeNames(t.Context(), md, "1"); names != nil {
		t.Fatalf("outcome names = %v, want nil", names)
	}

	// Through the build path a message actually takes, not just the
	// resolvers: the outcome comes out with a nil map, and Name reports
	// None over it — the shape a locale the catalog cannot supply
	// already produces.
	odds := off.buildOutcomeOdds(t.Context(), feedXML.Outcome{ID: "1"}, md)
	if odds.Names != nil {
		t.Fatalf("built outcome Names = %v, want nil", odds.Names)
	}
	if _, ok := odds.Name(types.EnLocale).Get(); ok {
		t.Fatal("built outcome Name = Some, want None")
	}
	settled := off.buildOutcomeSettlement(t.Context(), feedXML.Outcome{ID: "1"}, md)
	if settled.Names != nil {
		t.Fatalf("settled outcome Names = %v, want nil", settled.Names)
	}

	if md.marketCalls != 0 || md.outcomeCalls != 0 {
		t.Fatalf("description cache consulted %d/%d times, want 0/0", md.marketCalls, md.outcomeCalls)
	}
}

// TestResolveNames_DefaultResolves: the default stays ON.
func TestResolveNames_DefaultResolves(t *testing.T) {
	locales := []types.Locale{types.EnLocale, types.RuLocale}

	on := NewMarketFactory(nil, locales, true, log.New(nil))
	md := &countingMarketData{}

	if names := on.resolveMarketNames(t.Context(), md); len(names) != 2 {
		t.Fatalf("market names = %v, want an entry per locale", names)
	}
	if names := on.resolveOutcomeNames(t.Context(), md, "1"); len(names) != 2 {
		t.Fatalf("outcome names = %v, want an entry per locale", names)
	}
	if md.marketCalls != 2 || md.outcomeCalls != 2 {
		t.Fatalf("description cache consulted %d/%d times, want 2/2", md.marketCalls, md.outcomeCalls)
	}

	// And through the build path, on its own stub so the counts stay
	// readable: one lookup per locale for the one outcome built.
	built := &countingMarketData{}
	odds := on.buildOutcomeOdds(t.Context(), feedXML.Outcome{ID: "1"}, built)
	if len(odds.Names) != 2 {
		t.Fatalf("built outcome Names = %v, want an entry per locale", odds.Names)
	}
	if built.outcomeCalls != 2 {
		t.Fatalf("built outcome consulted the cache %d times, want 2", built.outcomeCalls)
	}
}

func specifierLog(t *testing.T, in string) (map[string]string, []string) {
	t.Helper()
	var buf bytes.Buffer
	mf := MarketFactory{badSpecifiers: new(atomic.Int64), logger: log.New(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.Level(-100)})))}
	got := mf.extractSpecifiers(&in)
	var lines []string
	if buf.Len() > 0 {
		lines = strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	}
	return got, lines
}

// One bounded warning, however many fragments are malformed.
func TestExtractSpecifiers_ManyMalformedFragmentsLogOnce(t *testing.T) {
	in := strings.Repeat("|", 100_000) + "total=1.5|" + strings.Repeat("x", 1<<20) + "|a=b"
	got, lines := specifierLog(t, in)
	if len(got) != 2 || got["total"] != "1.5" || got["a"] != "b" {
		t.Fatalf("map = %v", got)
	}
	if len(lines) != 1 {
		t.Fatalf("%d log lines, want 1", len(lines))
	}
	if len(lines[0]) > 1024 || strings.Contains(lines[0], strings.Repeat("x", 100)) {
		t.Fatalf("line is %d bytes or holds the fragment: %.200s", len(lines[0]), lines[0])
	}
	if !strings.Contains(lines[0], "100001 malformed") || !strings.Contains(lines[0], "level=WARN") {
		t.Fatalf("line lacks the count or the level: %s", lines[0])
	}
}

func TestExtractSpecifiers_BadFragmentIsEscaped(t *testing.T) {
	_, lines := specifierLog(t, "ok=1|bad\r\nlevel ERROR forged\x1b[31m")
	if len(lines) != 1 {
		t.Fatalf("%d log lines, want 1 (a raw CR/LF forged one): %q", len(lines), lines)
	}
	if strings.ContainsAny(lines[0], "\r\x1b") || !strings.Contains(lines[0], `\\r\\n`) {
		t.Fatalf("not escaped: %q", lines[0])
	}
}

func TestExtractSpecifiers_WellFormedLogsNothing(t *testing.T) {
	got, lines := specifierLog(t, "score=1:1|opaque=a=b")
	if len(got) != 2 || len(lines) != 0 {
		t.Fatalf("map %v, log %q", got, lines)
	}
}

// The megabyte fragment comes FIRST, so it is the one previewed: the warning
// holds its cut preview and its original length.
func TestExtractSpecifiers_FirstFragmentIsCutInTheWarning(t *testing.T) {
	got, lines := specifierLog(t, strings.Repeat("x", 1<<20)+"|a=b")
	if len(got) != 1 || got["a"] != "b" {
		t.Fatalf("map = %v", got)
	}
	if len(lines) != 1 || len(lines[0]) > 1024 {
		t.Fatalf("%d lines, first is %d bytes", len(lines), len(lines[0]))
	}
	if strings.Contains(lines[0], strings.Repeat("x", 100)) || !strings.Contains(lines[0], "(len=1048576)") || !strings.Contains(lines[0], "1 malformed") {
		t.Fatalf("the warning does not hold the cut preview and the original length: %.300s", lines[0])
	}
}

// With several malformed fragments the preview is the FIRST one.
func TestExtractSpecifiers_PreviewIsTheFirstOfSeveralMalformed(t *testing.T) {
	got, lines := specifierLog(t, "ok=1|first-bad|second-bad|third-bad")
	if len(got) != 1 || got["ok"] != "1" {
		t.Fatalf("map = %v", got)
	}
	if len(lines) != 1 {
		t.Fatalf("%d log lines, want 1: %q", len(lines), lines)
	}
	if !strings.Contains(lines[0], "first-bad") || strings.Contains(lines[0], "second-bad") || strings.Contains(lines[0], "third-bad") || !strings.Contains(lines[0], "3 malformed") {
		t.Fatalf("the line does not preview the first of three malformed fragments: %s", lines[0])
	}
}

// The debug line of the calls after the first (the ones a feed that repeats a
// bad specifier writes thousands of) is as bounded as the warning: the cut
// escaped preview and the original length, never the raw fragment.
func TestExtractSpecifiers_DebugLineHoldsOnlyTheCutPreview(t *testing.T) {
	var buf bytes.Buffer
	mf := MarketFactory{badSpecifiers: new(atomic.Int64), logger: log.New(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.Level(-100)})))}
	in := "a=1|" + strings.Repeat("x", 1<<20) + "\r\n|b=2"
	mf.extractSpecifiers(&in)
	buf.Reset()
	mf.extractSpecifiers(&in) // the second call is a debug line
	line := strings.TrimSuffix(buf.String(), "\n")
	if strings.Contains(line, "\n") || !strings.Contains(line, "level=DEBUG") {
		t.Fatalf("want one debug line, got %.300q", buf.String())
	}
	if len(line) > 1024 || strings.Contains(line, strings.Repeat("x", 100)) || !strings.Contains(line, "(len=1048578)") || !strings.Contains(line, "1 malformed") {
		t.Fatalf("the debug line is %d bytes or lacks the cut preview and the length: %.300s", len(line), line)
	}
}

func TestExtractSpecifiers_ManySeparatorsKeepTheGoodPairs(t *testing.T) {
	got, _ := specifierLog(t, "a=1"+strings.Repeat("|", 100_000)+"|b=2")
	if len(got) != 2 || got["a"] != "1" || got["b"] != "2" {
		t.Fatalf("map = %v", got)
	}
}

type levelCounter struct{ warn, debug, other *atomic.Int64 }

func (h levelCounter) Enabled(context.Context, slog.Level) bool { return true }
func (h levelCounter) Handle(_ context.Context, r slog.Record) error {
	switch r.Level {
	case slog.LevelWarn:
		h.warn.Add(1)
	case slog.LevelDebug:
		h.debug.Add(1)
	default:
		h.other.Add(1)
	}
	return nil
}
func (h levelCounter) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h levelCounter) WithGroup(string) slog.Handler      { return h }

// 250 000 calls with one malformed fragment each (from 8 goroutines at once,
// sharing the factory's counter, also through copies of the factory): the
// first and every thousandth is a warning, the rest are debug.
func TestExtractSpecifiers_WarnsOnTheFirstAndEveryThousandthCall(t *testing.T) {
	lc := levelCounter{new(atomic.Int64), new(atomic.Int64), new(atomic.Int64)}
	mf := NewMarketFactory(nil, nil, false, log.New(slog.New(lc)))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			cp := *mf // methods take the factory by value; copies share the counter
			in := "a=1|broken"
			for range 31_250 {
				cp.extractSpecifiers(&in)
			}
		})
	}
	wg.Wait()
	if lc.warn.Load() != 251 || lc.debug.Load() != 250_000-251 || lc.other.Load() != 0 {
		t.Fatalf("warn %d debug %d other %d, want 251 / %d / 0", lc.warn.Load(), lc.debug.Load(), lc.other.Load(), 250_000-251)
	}
}

// The period is exactly 1000: over 2000 sequential calls the warnings are
// calls 1, 1000 and 2000.
func TestExtractSpecifiers_PeriodIsExactlyOneThousand(t *testing.T) {
	var warned []int
	call := 0
	h := levelFunc(func(l slog.Level) {
		if l == slog.LevelWarn {
			warned = append(warned, call)
		}
	})
	mf := NewMarketFactory(nil, nil, false, log.New(slog.New(h)))
	in := "a=1|broken"
	for call = 1; call <= 2000; call++ {
		mf.extractSpecifiers(&in)
	}
	if want := []int{1, 1000, 2000}; !slices.Equal(warned, want) {
		t.Fatalf("warnings at calls %v, want %v", warned, want)
	}
}

type levelFunc func(slog.Level)

func (f levelFunc) Enabled(context.Context, slog.Level) bool { return true }
func (f levelFunc) Handle(_ context.Context, r slog.Record) error {
	f(r.Level)
	return nil
}
func (f levelFunc) WithAttrs([]slog.Attr) slog.Handler { return f }
func (f levelFunc) WithGroup(string) slog.Handler      { return f }
