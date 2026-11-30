package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLinkStdio(t *testing.T) {
	dev := t.TempDir()
	for range 2 { // existing links are fine
		if err := linkStdio(dev); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2"} {
		if got, err := os.Readlink(filepath.Join(dev, name)); err != nil || got != want {
			t.Errorf("%s -> %q (%v), want %q", name, got, err, want)
		}
	}
}
