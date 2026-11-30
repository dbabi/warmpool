package main

import (
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/service"
)

func TestSummarizeBurst(t *testing.T) {
	ms := time.Millisecond
	got := summarizeBurst([]burstSample{
		{Template: "a", Source: service.SourceWarm, Ready: 40 * ms},
		{Template: "a", Source: service.SourceWarm, Ready: 60 * ms},
		{Template: "a", Source: service.SourceRestore, Ready: 300 * ms},
		{Template: "b", Source: service.SourceRestore, Ready: 250 * ms},
		{Template: "b", Err: "too many sessions"},
	})
	a, b := got["a"], got["b"]
	if a.N != 3 || a.Hits != 2 || a.Misses != 1 || a.Errors != 0 || a.Hit.N != 2 || a.Miss.N != 1 || a.Ready.N != 3 {
		t.Fatalf("a: %+v", a)
	}
	if b.N != 2 || b.Hits != 0 || b.Misses != 1 || b.Errors != 1 || b.Ready.N != 1 {
		t.Fatalf("b: %+v", b)
	}
}
