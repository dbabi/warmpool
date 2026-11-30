//go:build linux || darwin

package main

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// pickTemplate returns the candidate with the lowest median trial time,
// and a one-line summary of every candidate's median. Snapshots of the same
// boot differ in claim latency by up to 2x (results/template-variance-*),
// so building a few and keeping the fastest is cheaper than finding out
// what state makes one slow.
func pickTemplate(trials map[string][]time.Duration) (string, string) {
	names := make([]string, 0, len(trials))
	for n := range trials {
		if len(trials[n]) > 0 {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	best, bestMed := "", time.Duration(0)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		med := median(trials[n])
		parts = append(parts, fmt.Sprintf("%s=%.1fms", n, float64(med)/1e6))
		if best == "" || med < bestMed {
			best, bestMed = n, med
		}
	}
	return best, "median claim+exec over trials: " + strings.Join(parts, " ")
}

func median(ds []time.Duration) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[len(s)/2]
}
