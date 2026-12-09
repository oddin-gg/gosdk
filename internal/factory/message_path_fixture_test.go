package factory

import (
	"testing"

	"github.com/oddin-gg/gosdk/types"
)

// With the match fixture on (the default) the match built on the message
// path carries the fixture and costs one /fixture request.
func TestMessagePath_MatchFixture_DefaultBuildsTheFixture(t *testing.T) {
	r := newMessagePathRig(t)
	if ev := r.buildEvent(t, 99); ev == nil {
		t.Fatal("event not built from a healthy API")
	}
	if got := r.ctl.fixtures.Load(); got != 1 {
		t.Fatalf("fixture requests = %d, want 1", got)
	}
	id := types.URN{Prefix: "od", Type: "match", ID: 99}
	m, err := r.ef.BuildMatch(t.Context(), id, []types.Locale{types.EnLocale}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Fixture.Locale != types.EnLocale {
		t.Fatalf("Fixture.Locale = %q, want en", m.Fixture.Locale)
	}
}

// With the option off the message path makes no /fixture request and the
// match carries the zero Fixture; the event itself is still built.
func TestMessagePath_MatchFixture_OffMakesNoFixtureRequest(t *testing.T) {
	r := newMessagePathRig(t)
	r.ef.matchFixture = false
	if ev := r.buildEvent(t, 99); ev == nil {
		t.Fatal("event not built without the fixture")
	}
	if got := r.ctl.summaries.Load(); got == 0 {
		t.Fatal("no summary request: the match was not built at all")
	}
	if got := r.ctl.fixtures.Load(); got != 0 {
		t.Fatalf("fixture requests = %d, want 0", got)
	}
	id := types.URN{Prefix: "od", Type: "match", ID: 99}
	m, err := r.ef.BuildMatch(t.Context(), id, []types.Locale{types.EnLocale}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Fixture.Locale != "" || m.Fixture.StartTime != nil || len(m.Fixture.ExtraInfo) != 0 {
		t.Fatalf("Fixture = %+v, want the zero value", m.Fixture)
	}
	if got := r.ctl.fixtures.Load(); got != 0 {
		t.Fatalf("fixture requests = %d, want 0", got)
	}
}

// The client's own getters (BuildMatchWithFixture, BuildMatches) still
// fetch the fixture with the option off.
func TestMessagePath_MatchFixture_OffGettersStillFetchTheFixture(t *testing.T) {
	r := newMessagePathRig(t)
	r.ef.matchFixture = false
	id := types.URN{Prefix: "od", Type: "match", ID: 99}
	locales := []types.Locale{types.EnLocale}

	m, err := r.ef.BuildMatchWithFixture(t.Context(), id, locales, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Fixture.Locale != types.EnLocale {
		t.Fatalf("BuildMatchWithFixture: Fixture.Locale = %q, want en", m.Fixture.Locale)
	}
	if got := r.ctl.fixtures.Load(); got != 1 {
		t.Fatalf("fixture requests = %d, want 1", got)
	}

	// BuildMatches ignores the option too; the fixture is cached now, so
	// check the content rather than the request count.
	ms, err := r.ef.BuildMatches(t.Context(), []types.URN{id}, locales)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || ms[0].Fixture.Locale != types.EnLocale {
		t.Fatalf("BuildMatches: %+v, want the fixture", ms)
	}
}
