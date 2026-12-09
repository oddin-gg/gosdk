package cache

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/internal/api"
	"github.com/oddin-gg/gosdk/types"
)

const (
	heroesOne = `<heroes response_code="OK"><hero id="1" name="A" key="a" icon_path="https://cdn.example.com/a.png"/><hero id="2" name="B" key="b"/></heroes>`
	heroesTwo = `<heroes response_code="OK"><hero id="3" name="C" key="c"/></heroes>`
)

// heroesServer serves bodies[i] on the i-th call (the last one repeats);
// status 500 for a body "fail".
func heroesServer(t *testing.T, calls *atomic.Int32, bodies ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(bodies) {
			i = len(bodies) - 1
		}
		if bodies[i] == "fail" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(bodies[i]))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHeroesCache_ServesFromCacheWithinTTL(t *testing.T) {
	var calls atomic.Int32
	srv := heroesServer(t, &calls, heroesOne, heroesTwo)
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))

	for range 3 {
		got, err := hc.Heroes(t.Context())
		if err != nil || len(got) != 2 {
			t.Fatalf("Heroes = %v, %v", got, err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("fetched %d times within the TTL, want 1", n)
	}
	h, err := hc.Hero(t.Context(), "b")
	if err != nil || h == nil || h.ID != 2 {
		t.Fatalf("Hero(b) = %v, %v", h, err)
	}
	if _, ok := h.IconPath.Get(); ok {
		t.Error("hero b has an icon")
	}
}

func TestHeroesCache_RefreshesAfterTTL(t *testing.T) {
	var calls atomic.Int32
	srv := heroesServer(t, &calls, heroesOne, heroesTwo)
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
	hc.ttl = 20 * time.Millisecond

	if _, err := hc.Heroes(t.Context()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	got, err := hc.Heroes(t.Context())
	if err != nil || len(got) != 1 || got[0].Key != "c" {
		t.Fatalf("after TTL: %v, %v", got, err)
	}
	if h, _ := hc.Hero(t.Context(), "a"); h != nil {
		t.Error("the replaced list still knows hero a")
	}
}

func TestHeroesCache_KeepsOldListOnFailedOrEmptyRefresh(t *testing.T) {
	for name, second := range map[string]string{
		"failed": "fail",
		"empty":  `<heroes response_code="OK"/>`,
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			srv := heroesServer(t, &calls, heroesOne, second)
			hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
			hc.ttl = 20 * time.Millisecond

			if _, err := hc.Heroes(t.Context()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(40 * time.Millisecond)
			got, err := hc.Heroes(t.Context())
			if err != nil || len(got) != 2 {
				t.Fatalf("refresh %s: %v, %v (want the old 2 heroes)", name, got, err)
			}
			if calls.Load() < 2 {
				t.Fatal("the refresh never ran")
			}
			if h, err := hc.Hero(t.Context(), "a"); err != nil || h == nil {
				t.Fatalf("Hero(a) after %s refresh = %v, %v", name, h, err)
			}
		})
	}
}

func TestHeroesCache_ColdFailureIsAnError(t *testing.T) {
	var calls atomic.Int32
	srv := heroesServer(t, &calls, "fail")
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
	if _, err := hc.Heroes(t.Context()); err == nil {
		t.Fatal("a failed cold fetch returned no error")
	}
}

func TestHeroesCache_ReturnsACopy(t *testing.T) {
	var calls atomic.Int32
	srv := heroesServer(t, &calls, heroesOne)
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
	got, _ := hc.Heroes(t.Context())
	got[0].Name = "mutated"
	again, _ := hc.Heroes(t.Context())
	if again[0].Name != "A" {
		t.Fatalf("caller mutation leaked into the cache: %q", again[0].Name)
	}
	again[0].Name = "mutated"
	third, _ := hc.Heroes(t.Context())
	if third[0].Name != "A" {
		t.Fatalf("mutation of a cached read leaked into the cache: %q", third[0].Name)
	}
}

// fakeClock is a settable clock for the TTL and hold-off windows.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestHeroesCache_DefaultsAreOneHourAndOneMinute(t *testing.T) {
	hc := newHeroesCache(testLife(t), nil)
	if hc.ttl != time.Hour {
		t.Errorf("default ttl = %v, want 1h", hc.ttl)
	}
	if hc.retryHold != time.Minute {
		t.Errorf("default retry hold = %v, want 1m", hc.retryHold)
	}
	if hc.now == nil || time.Since(hc.now()) > time.Minute || time.Since(hc.now()) < -time.Minute {
		t.Error("default clock is not the current time")
	}
}

func TestHeroesCache_TTLWindowEdge(t *testing.T) {
	var calls atomic.Int32
	srv := heroesServer(t, &calls, heroesOne, heroesTwo)
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
	clock := newFakeClock()
	hc.now = clock.Now

	if _, err := hc.Heroes(t.Context()); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Hour - time.Nanosecond)
	if got, _ := hc.Heroes(t.Context()); len(got) != 2 || calls.Load() != 1 {
		t.Fatalf("1ns before the hour: %d heroes, %d fetches (want the cached 2, 1)", len(got), calls.Load())
	}
	clock.Advance(time.Nanosecond)
	got, err := hc.Heroes(t.Context())
	if err != nil || len(got) != 1 || calls.Load() != 2 {
		t.Fatalf("at the hour: %v, %v, %d fetches (want the refreshed list, 2)", got, err, calls.Load())
	}
}

func TestHeroesCache_FailedRefreshHoldsOffTheNextAttemptFromTheFailure(t *testing.T) {
	clock := newFakeClock()
	var calls atomic.Int32
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if fail.Load() {
			clock.Advance(30 * time.Second) // a slow failing request
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(heroesOne))
	}))
	t.Cleanup(srv.Close)
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
	hc.now = clock.Now

	if _, err := hc.Heroes(t.Context()); err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	clock.Advance(time.Hour)
	got, err := hc.Heroes(t.Context())
	if err != nil || len(got) != 2 {
		t.Fatalf("failed refresh: %v, %v (want the held 2 heroes)", got, err)
	}
	attempted := calls.Load()

	// served from the held list, with no fetch, while the attempt is held off
	for range 5 {
		if got, err := hc.Heroes(t.Context()); err != nil || len(got) != 2 {
			t.Fatalf("held off: %v, %v", got, err)
		}
		if h, err := hc.Hero(t.Context(), "a"); err != nil || h == nil {
			t.Fatalf("Hero while held off: %v, %v", h, err)
		}
	}
	clock.Advance(heroesRetryHold - time.Second)
	if _, err := hc.Heroes(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != attempted {
		t.Fatalf("fetched again %v after the failure ended, want a hold-off of a full minute", heroesRetryHold-time.Second)
	}
	clock.Advance(time.Second)
	if got, err := hc.Heroes(t.Context()); err != nil || len(got) != 2 {
		t.Fatalf("retry: %v, %v", got, err)
	}
	if calls.Load() == attempted {
		t.Fatal("no new attempt after the hold-off")
	}
}

func TestHeroesCache_OneHeroSurvivesAFailedOrEmptyRefreshOrAnEndedContext(t *testing.T) {
	for name, second := range map[string]string{
		"failed": "fail",
		"empty":  `<heroes response_code="OK"/>`,
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			srv := heroesServer(t, &calls, heroesTwo, second)
			hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
			clock := newFakeClock()
			hc.now = clock.Now

			if _, err := hc.Heroes(t.Context()); err != nil {
				t.Fatal(err)
			}
			clock.Advance(time.Hour)
			got, err := hc.Heroes(t.Context())
			if err != nil || len(got) != 1 || got[0].Key != "c" {
				t.Fatalf("one-hero list after a %s refresh: %v, %v", name, got, err)
			}
			got, err = hc.Heroes(t.Context()) // held off now
			if err != nil || len(got) != 1 || got[0].Key != "c" {
				t.Fatalf("one-hero list while the next attempt is held off: %v, %v", got, err)
			}
		})
	}
	t.Run("ended context", func(t *testing.T) {
		var calls atomic.Int32
		srv := heroesServer(t, &calls, heroesTwo)
		hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
		clock := newFakeClock()
		hc.now = clock.Now
		if _, err := hc.Heroes(t.Context()); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Hour)
		done, cancel := context.WithCancel(t.Context())
		cancel()
		got, err := hc.Heroes(done)
		if err != nil || len(got) != 1 {
			t.Fatalf("one-hero list with an ended context: %v, %v", got, err)
		}
	})
}

func TestHeroesCache_ColdFailureHoldsOffAndThenRetries(t *testing.T) {
	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(heroesOne))
	}))
	t.Cleanup(srv.Close)
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
	clock := newFakeClock()
	hc.now = clock.Now

	if _, err := hc.Heroes(t.Context()); err == nil {
		t.Fatal("a failed cold fetch returned no error")
	}
	attempted := calls.Load()
	if _, err := hc.Heroes(t.Context()); err == nil || calls.Load() != attempted {
		t.Fatalf("within the hold-off: error %v, %d fetches (want the error again, no fetch)", err, calls.Load()-attempted)
	}
	if h, err := hc.Hero(t.Context(), "a"); err == nil || h != nil {
		t.Fatalf("Hero on a cold failure = %v, %v (want nil and the error)", h, err)
	}
	if calls.Load() != attempted {
		t.Fatal("Hero fetched within the hold-off")
	}
	fail.Store(false)
	clock.Advance(heroesRetryHold)
	got, err := hc.Heroes(t.Context())
	if err != nil || len(got) != 2 {
		t.Fatalf("after the hold-off: %v, %v", got, err)
	}
}

func TestHeroesCache_ColdEmptyAnswerHoldsOffWithoutAnError(t *testing.T) {
	var calls atomic.Int32
	srv := heroesServer(t, &calls, `<heroes response_code="OK"/>`, heroesOne)
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
	clock := newFakeClock()
	hc.now = clock.Now

	for range 3 {
		got, err := hc.Heroes(t.Context())
		if err != nil || len(got) != 0 {
			t.Fatalf("empty answer: %v, %v", got, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("%d fetches for an empty answer within the hold-off, want 1", calls.Load())
	}
	clock.Advance(heroesRetryHold)
	if got, err := hc.Heroes(t.Context()); err != nil || len(got) != 2 {
		t.Fatalf("after the hold-off: %v, %v", got, err)
	}
}

func TestHeroesCache_NonOKResponseCodeIsAnError(t *testing.T) {
	var calls atomic.Int32
	srv := heroesServer(t, &calls, `<heroes response_code="FORBIDDEN"><hero id="1" name="A" key="a"/></heroes>`)
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))

	_, err := hc.Heroes(t.Context())
	var apiErr *api.Error
	if !errors.As(err, &apiErr) || apiErr.Code != "FORBIDDEN" {
		t.Fatalf("Heroes error = %v, want an api.Error with code FORBIDDEN", err)
	}
	if h, err := hc.Hero(t.Context(), "a"); h != nil {
		t.Fatalf("a hero of a non-OK answer was cached: %v, %v", h, err)
	}
}

func TestHeroesCache_CallerContextEndingServesTheHeldList(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) > 1 {
			<-release // the refresh hangs
		}
		_, _ = w.Write([]byte(heroesOne))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs before srv.Close
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
	clock := newFakeClock()
	hc.now = clock.Now

	if _, err := hc.Heroes(t.Context()); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Hour)

	// already ended
	done, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := hc.Heroes(done)
	if err != nil || len(got) != 2 {
		t.Fatalf("ended context, held list: %v, %v (want the held 2 heroes)", got, err)
	}
	got[0].Name = "mutated"

	// ends while the refresh runs
	short, cancel2 := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel2()
	got, err = hc.Heroes(short)
	if err != nil || len(got) != 2 || got[0].Name != "A" {
		t.Fatalf("context ending mid-refresh: %v, %v (want the held, unmutated 2 heroes)", got, err)
	}
	if h, err := hc.Hero(done, "b"); err != nil || h == nil {
		t.Fatalf("Hero with an ended context and a held list: %v, %v", h, err)
	}
}

func TestHeroesCache_ColdCacheWithAnEndedContextIsAnError(t *testing.T) {
	var calls atomic.Int32
	srv := heroesServer(t, &calls, heroesOne)
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
	done, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := hc.Heroes(done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Heroes = %v, want context.Canceled", err)
	}
	if _, err := hc.Hero(done, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Hero = %v, want context.Canceled", err)
	}
}

func TestHeroesCache_HeldListOfAFailedRefreshIsACopy(t *testing.T) {
	var calls atomic.Int32
	srv := heroesServer(t, &calls, heroesOne, "fail")
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))
	clock := newFakeClock()
	hc.now = clock.Now
	if _, err := hc.Heroes(t.Context()); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Hour)

	got, _ := hc.Heroes(t.Context()) // the failed refresh
	got[0].Name = "mutated"
	again, _ := hc.Heroes(t.Context()) // held off
	again[0].Name = "mutated"
	third, _ := hc.Heroes(t.Context())
	if third[0].Name != "A" {
		t.Fatalf("mutation of a held list leaked into the cache: %q", third[0].Name)
	}
}

func TestHeroesCache_ConcurrentColdCallersShareOneFetchAndEachGetsACopy(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte(heroesOne))
	}))
	t.Cleanup(srv.Close)
	hc := newHeroesCache(testLife(t), newAPIClientForTest(t, srv))

	const n = 8
	results := make([][]types.Hero, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got, err := hc.Heroes(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			got[0].Name = "mutated" // must not touch another caller's list
			results[i] = got
		}()
	}
	close(start)
	wg.Wait()

	if c := calls.Load(); c != 1 {
		t.Fatalf("%d fetches for %d concurrent cold callers, want 1", c, n)
	}
	seen := map[*types.Hero]int{}
	for i, r := range results {
		if len(r) != 2 {
			t.Fatalf("caller %d got %d heroes", i, len(r))
		}
		seen[&r[0]]++
	}
	if len(seen) != n {
		t.Fatalf("callers share backing arrays: %d distinct lists for %d callers", len(seen), n)
	}
	if got, _ := hc.Heroes(t.Context()); got[0].Name != "A" {
		t.Fatalf("a caller's mutation reached the cache: %q", got[0].Name)
	}
}
