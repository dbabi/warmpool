//go:build linux

package uffd

import "testing"

func TestIsZero(t *testing.T) {
	b := make([]byte, 4096)
	if !isZero(b) {
		t.Fatal("zero page not zero")
	}
	b[4095] = 1
	if isZero(b) {
		t.Fatal("nonzero page zero")
	}
}
