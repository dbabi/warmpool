//go:build linux

package agent

import (
	"os"
	"testing"
)

// TestAddEntropyRoot runs the real ioctls (RNDADDENTROPY, RNDRESEEDCRNG);
// they need CAP_SYS_ADMIN, so it runs only as root (scripts/vm.sh runs
// tests as root in the Lima VM).
func TestAddEntropyRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if err := (LinuxSystem{}).AddEntropy(make([]byte, 64)); err != nil {
		t.Fatal(err)
	}
	if err := (LinuxSystem{}).AddEntropy(nil); err == nil {
		t.Fatal("empty entropy accepted")
	}
}
