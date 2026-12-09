//go:build race

package recovery

// clampedDefaultSeeds is the default of -clamped.seeds under the race detector, where a run is
// about thirty times slower: 300 seeds took about 23 s and doubled the package's CI time.
const clampedDefaultSeeds = 60
