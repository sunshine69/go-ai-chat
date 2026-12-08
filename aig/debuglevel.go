package main

import (
	"strconv"
	"strings"
)

// debugLevelAtLeast reports whether the configured DEBUG_LEVEL is at least n.
//
// DebugLevel is stored as a string (it comes from the env and from `/debug
// <n>`), and the old comparisons were lexicographic: `DebugLevel >= "2"` is
// false for "10", and `DebugLevel == "2"` is false for "3" — so raising the
// verbosity could silently turn the verbose path OFF. Compare numerically.
// A malformed value counts as level 1 (debug on, no verbosity).
func debugLevelAtLeast(level string, n int) bool {
	s := strings.TrimSpace(level)
	if s == "" {
		return n <= 0
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return n <= 1
	}
	return v >= n
}
