//go:build linux

package main

import (
	"testing"

	"github.com/dbabi/warmpool/internal/vm"
)

func TestSameSize(t *testing.T) {
	cfg := vm.Config{MemMiB: 256, VCPUs: 1}
	if err := sameSize(&vm.Template{Name: "base", MemMiB: 256, VCPUs: 1}, cfg); err != nil {
		t.Fatal(err)
	}
	for _, tm := range []vm.Template{
		{Name: "big", MemMiB: 1024, VCPUs: 1},
		{Name: "small", MemMiB: 128, VCPUs: 1},
		{Name: "smp", MemMiB: 256, VCPUs: 2},
	} {
		if err := sameSize(&tm, cfg); err == nil {
			t.Errorf("%s accepted", tm.Name)
		}
	}
}
