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

// HeroesCache caches the one global list of Dota 2 heroes. The list is
// refreshed at most once per heroesTTL, by the first call after it
// expires. A failed or empty refresh keeps the list already held, so a
// hiccup of the API never empties the catalog; only a cold cache with a
// failed fetch returns an error.
//
// Loads coalesce through singleflight and the mutex is never held across
// I/O (same shape as MarketVoidReasonsCache).
type HeroesCache struct {
	apiClient *api.Client
	life      *lru.Lifetime

	// ttl is heroesTTL, a field so tests can compress the window.
	ttl time.Duration

	mu       sync.RWMutex // state only, never held across I/O
	heroes   []types.Hero
	byKey    map[string]types.Hero
	loadedAt time.Time // start of the last accepted (non-empty) fetch

	sf lru.Flights
}

func newHeroesCache(life *lru.Lifetime, client *api.Client) *HeroesCache {
	return &HeroesCache{apiClient: client, life: life, ttl: heroesTTL}
}

// Heroes returns a copy of the cached list, refreshing it when it is
// older than the TTL.
func (h *HeroesCache) Heroes(ctx context.Context) ([]types.Hero, error) {
	if v, fresh := h.snapshot(); fresh {
		return v, nil
	}
	return lru.LoadCoalesced(ctx, h.life.Context(), &h.sf, apipolicy.EndpointStatic, "heroes", func(loadCtx context.Context) ([]types.Hero, error) {
		if v, fresh := h.snapshot(); fresh {
			return v, nil // a peer refreshed meanwhile
		}
		started := time.Now()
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
			return cloneHeroes(list), nil
		}
		// Failed or empty: keep the old list when there is one.
		h.mu.RLock()
		old := cloneHeroes(h.heroes)
		h.mu.RUnlock()
		if len(old) > 0 {
			return old, nil
		}
		return old, err // cold cache: the error, or an empty list for an empty answer
	})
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

// snapshot returns a copy of the list and whether it is within the TTL.
func (h *HeroesCache) snapshot() ([]types.Hero, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.loadedAt.IsZero() || time.Since(h.loadedAt) >= h.ttl {
		return nil, false
	}
	return cloneHeroes(h.heroes), true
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
