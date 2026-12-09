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

// With the option off the message path builds the match and leaves nothing behind for the
// client's getters: a getter for the same match then fetches the fixture, once, and returns it.
func TestMessagePath_MatchFixture_OffGetterAfterAMessagePathBuildFetchesTheFixtureOnce(t *testing.T) {
	r := newMessagePathRig(t)
	r.ef.matchFixture = false
	if ev := r.buildEvent(t, 99); ev == nil {
		t.Fatal("event not built without the fixture")
	}
	if got := r.ctl.fixtures.Load(); got != 0 {
		t.Fatalf("fixture requests after the message path = %d, want 0", got)
	}
	id := types.URN{Prefix: "od", Type: "match", ID: 99}
	m, err := r.ef.BuildMatchWithFixture(t.Context(), id, []types.Locale{types.EnLocale}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Fixture.Locale != types.EnLocale {
		t.Fatalf("Fixture.Locale = %q, want en", m.Fixture.Locale)
	}
	if got := r.ctl.fixtures.Load(); got != 1 {
		t.Fatalf("fixture requests = %d, want 1", got)
	}
}

// An unparsable message builds its match on the message path too: with the option off it makes
// no /fixture request, with it on it makes one.
func TestMessagePath_MatchFixture_UnparsableMessageFollowsTheOption(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		want    int32
	}{{"off", false, 0}, {"on", true, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMessagePathRig(t)
			r.ef.matchFixture = tc.enabled
			msg := oddsChangeFor(99)
			out := r.factory.BuildUnparsableMessage(t.Context(), msg)
			if out == nil {
				t.Fatal("no unparsable message built")
			}
			if got := r.ctl.summaries.Load(); got == 0 {
				t.Fatal("no summary request: the match was not built at all")
			}
			if got := r.ctl.fixtures.Load(); got != tc.want {
				t.Fatalf("fixture requests = %d, want %d", got, tc.want)
			}
		})
	}
}

// With /fixture failing, the option off still builds the event on the message path; the option
// on drops it; the client's getters return the error either way.
func TestMessagePath_MatchFixture_FixtureOutage(t *testing.T) {
	id := types.URN{Prefix: "od", Type: "match", ID: 99}
	locales := []types.Locale{types.EnLocale}

	t.Run("off builds the event and the getter fails", func(t *testing.T) {
		r := newMessagePathRig(t)
		r.ctl.plain500.Store(true)
		r.ctl.failFixtures.Store(true)
		r.ef.matchFixture = false
		if ev := r.buildEvent(t, 99); ev == nil {
			t.Fatal("event dropped for a fixture outage with the option off")
		}
		if got := r.ctl.fixtures.Load(); got != 0 {
			t.Fatalf("fixture requests on the message path = %d, want 0", got)
		}
		if _, err := r.ef.BuildMatchWithFixture(t.Context(), id, locales, nil); err == nil {
			t.Fatal("the getter returned no error for a failing /fixture")
		}
	})

	t.Run("on drops the event and the getter fails", func(t *testing.T) {
		r := newMessagePathRig(t)
		r.ctl.plain500.Store(true)
		r.ctl.failFixtures.Store(true)
		if ev := r.buildEvent(t, 99); ev != nil {
			t.Fatalf("event %v built although /fixture fails", ev)
		}
		if _, err := r.ef.BuildMatchWithFixture(t.Context(), id, locales, nil); err == nil {
			t.Fatal("the getter returned no error for a failing /fixture")
		}
	})
}
