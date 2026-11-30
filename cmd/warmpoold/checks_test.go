//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCheckCounts(t *testing.T) {
	for _, ok := range [][3]int{{16, 4, 2}, {1, 0, 1}} {
		if err := checkCounts(ok[0], ok[1], ok[2]); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	for _, bad := range [][3]int{{0, 4, 2}, {-1, 4, 2}, {16, -1, 2}, {16, 4, 0}, {16, 0, -1}} {
		if err := checkCounts(bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestLockHostWaitsForHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run", "warmpoold.lock") // lockHost creates run/
	first, err := lockHost(path)
	if err != nil {
		t.Fatal(err)
	}
	// The dir is also the default socket's, so only its owner (root) may
	// enter it.
	if fi, err := os.Stat(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o700 {
		t.Fatalf("lock dir mode %v, want 0700", fi.Mode().Perm())
	}
	second := make(chan *os.File, 1)
	go func() {
		f, err := lockHost(path)
		if err != nil {
			t.Error(err)
		}
		second <- f
	}()
	select {
	case <-second:
		t.Fatal("second lock taken while the first was held")
	case <-time.After(100 * time.Millisecond):
	}
	first.Close()
	select {
	case f := <-second:
		f.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("second lock not taken after the first was released")
	}
}
