package cache

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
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
