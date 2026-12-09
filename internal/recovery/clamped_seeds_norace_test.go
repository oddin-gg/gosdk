//go:build !race

package recovery

// clampedDefaultSeeds is the default of -clamped.seeds: about a second without the race detector.
const clampedDefaultSeeds = 300
