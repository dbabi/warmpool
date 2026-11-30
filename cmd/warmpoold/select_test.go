//go:build linux || darwin

package main

import (
	"strings"
	"testing"
	"time"
)

func TestPickTemplate(t *testing.T) {
	ms := func(v ...int) []time.Duration {
		var out []time.Duration
		for _, x := range v {
			out = append(out, time.Duration(x)*time.Millisecond)
		}
		return out
	}
	best, note := pickTemplate(map[string][]time.Duration{
		"base-c1": ms(150, 140, 900), // median 150
		"base-c2": ms(80, 70, 75),    // median 75: best
		"base-c3": ms(76, 300, 60),   // median 76
		"base-c4": nil,               // failed candidate: ignored
	})
	if best != "base-c2" {
		t.Fatalf("best %s", best)
	}
	if !strings.Contains(note, "base-c1=150.0ms") || !strings.Contains(note, "base-c2=75.0ms") || strings.Contains(note, "base-c4") {
		t.Fatalf("note %q", note)
	}
	if b, _ := pickTemplate(nil); b != "" {
		t.Fatalf("empty: %q", b)
	}
	if median(ms(5, 1, 3, 2)) != 3*time.Millisecond {
		t.Fatal("median of even count takes the upper middle")
	}
}
