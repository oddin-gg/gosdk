package cache

import (
	"context"
	"sync"
	"time"

	"github.com/oddin-gg/gosdk/internal/api"
	data "github.com/oddin-gg/gosdk/internal/api/xml"
	"github.com/oddin-gg/gosdk/internal/apipolicy"
	"github.com/oddin-gg/gosdk/internal/cache/lru"
	"github.com/oddin-gg/gosdk/types"
)

// heroesTTL is how long the hero list is served before the next call
// refetches it.
const heroesTTL = time.Hour

// heroesRetryHold is how long after a failed or empty refresh the next
// attempt is held off, counted from the end of the failed attempt.
const heroesRetryHold = time.Minute

// HeroesCache caches the one global list of Dota 2 heroes. The list is
// refreshed at most once per heroesTTL, by the first call after it
// expires. A failed or empty refresh keeps the list already held, so a
// hiccup of the API never empties the catalog, and holds off the next
// attempt for heroesRetryHold: during an outage the held list is served
// without a fetch (and a cold cache returns the error of the last
// attempt) instead of every lookup waiting on the API. A caller whose
// context ends while a refresh runs gets the held list too; only a cold
// cache returns an error.
//
// Loads coalesce through singleflight and the mutex is never held across
// I/O (same shape as MarketVoidReasonsCache). Every caller gets its own
// copy of the list.
type HeroesCache struct {
	apiClient *api.Client
	life      *lru.Lifetime

	// ttl, retryHold and now are the constants above and the clock, fields
	// so tests can compress the windows.
	ttl       time.Duration
	retryHold time.Duration
	now       func() time.Time

	mu       sync.RWMutex // state only, never held across I/O
	heroes   []types.Hero
	byKey    map[string]types.Hero
	loadedAt time.Time // start of the last accepted (non-empty) fetch
	retryAt  time.Time // no new attempt before this, after a failed or empty one
	retryErr error     // the error of that attempt, nil for an empty answer

	sf lru.Flights
}

func newHeroesCache(life *lru.Lifetime, client *api.Client) *HeroesCache {
	return &HeroesCache{apiClient: client, life: life, ttl: heroesTTL, retryHold: heroesRetryHold, now: time.Now}
}

// Heroes returns a copy of the cached list, refreshing it when it is
// older than the TTL.
func (h *HeroesCache) Heroes(ctx context.Context) ([]types.Hero, error) {
	if r, ok := h.cached(); ok {
		return r.list, r.err
	}
	v, err := lru.LoadCoalesced(ctx, h.life.Context(), &h.sf, apipolicy.EndpointStatic, "heroes", func(loadCtx context.Context) ([]types.Hero, error) {
		if r, ok := h.cached(); ok {
			return r.list, r.err // a peer refreshed or failed meanwhile
		}
		started := h.now()
		fetched, err := h.apiClient.FetchHeroes(loadCtx)
		if err == nil && len(fetched) > 0 {
			list := make([]types.Hero, len(fetched))
			byKey := make(map[string]types.Hero, len(fetched))
			for i := range fetched {
				list[i] = NewHero(fetched[i])
				byKey[list[i].Key] = list[i]
			}
			h.life.Commit(func() {
				h.mu.Lock()
				h.heroes, h.byKey, h.loadedAt = list, byKey, started
				h.mu.Unlock()
			})
			return list, nil
		}
		// Failed or empty: hold off the next attempt, counted from now,
		// and keep the old list when there is one.
		failedAt := h.now()
		h.life.Commit(func() {
			h.mu.Lock()
			h.retryAt, h.retryErr = failedAt.Add(h.retryHold), err
			h.mu.Unlock()
		})
		if old := h.held(); len(old) > 0 {
			return old, nil
		}
		return nil, err // cold cache: the error, or an empty list for an empty answer
	})
	if err != nil {
		// The refresh failed or the caller's context ended: a held list wins.
		if old := h.held(); len(old) > 0 {
			return old, nil
		}
		return nil, err
	}
	return cloneHeroes(v), nil // the flight's slice is shared by its callers
}

// Hero returns the hero with the given key, or nil (and no error) when
// the key is unknown.
func (h *HeroesCache) Hero(ctx context.Context, key string) (*types.Hero, error) {
	if _, err := h.Heroes(ctx); err != nil {
		return nil, err
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if v, ok := h.byKey[key]; ok {
		return &v, nil
	}
	return nil, nil //nolint:nilnil // an unknown key is not an error
}

// heroesAnswer is a list, or the error of the attempt that holds it off.
type heroesAnswer struct {
	list []types.Hero
	err  error
}

// cached returns a copy of the list and whether the call can be answered
// without a fetch: the list is within the TTL, or a failed or empty
// attempt holds off the next one (then the error of that attempt is
// returned when no list is held).
func (h *HeroesCache) cached() (heroesAnswer, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	now := h.now()
	if !h.loadedAt.IsZero() && now.Sub(h.loadedAt) < h.ttl {
		return heroesAnswer{list: cloneHeroes(h.heroes)}, true
	}
	if now.Before(h.retryAt) {
		if len(h.heroes) > 0 {
			return heroesAnswer{list: cloneHeroes(h.heroes)}, true
		}
		return heroesAnswer{err: h.retryErr}, true
	}
	return heroesAnswer{}, false
}

// held returns a copy of the list held, fresh or not.
func (h *HeroesCache) held() []types.Hero {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return cloneHeroes(h.heroes)
}

func cloneHeroes(in []types.Hero) []types.Hero {
	if in == nil {
		return nil
	}
	out := make([]types.Hero, len(in))
	copy(out, in)
	return out
}

// NewHero converts the XML model into the public value.
func NewHero(h data.Hero) types.Hero {
	return types.Hero{
		ID:       h.ID,
		Name:     h.Name,
		Key:      h.Key,
		IconPath: types.FromPtr(h.IconPath),
	}
}
