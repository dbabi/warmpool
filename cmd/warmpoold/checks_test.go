//go:build linux || darwin

package main

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCheckEgress(t *testing.T) {
	dir := t.TempDir()
	uid := os.Getuid()
	if uid == 0 { // as root (the Lima VM), the dir gets a gateway-like owner
		uid = 4242
		if err := os.Chown(dir, uid, uid); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	as := func(id int) func(string) (*user.User, error) {
		return func(name string) (*user.User, error) { return &user.User{Username: name, Uid: strconv.Itoa(id)}, nil }
	}
	if got, err := checkEgress(dir, "gw", as(uid)); err != nil || got != uint32(uid) {
		t.Fatalf("a good dir: uid %d, %v", got, err)
	}
	if _, err := checkEgress(dir, "root", as(0)); err == nil || !strings.Contains(err.Error(), "never root") {
		t.Errorf("uid 0: %v", err)
	}
	if _, err := checkEgress(dir, "nobody", func(string) (*user.User, error) { return nil, errors.New("unknown user") }); err == nil {
		t.Error("a missing user accepted")
	}
	if _, err := checkEgress(dir, "other", as(uid+1)); err == nil {
		t.Error("a dir another uid owns accepted")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := checkEgress(link, "gw", as(uid)); err == nil {
		t.Error("a symlinked dir accepted")
	}
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, err := checkEgress(dir, "gw", as(uid)); err == nil {
		t.Error("a group-writable dir accepted")
	}
}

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

func TestTemplateWarning(t *testing.T) {
	if w := templateWarning("base", "boot"); w != "" {
		t.Fatalf("own build warned: %q", w)
	}
	for _, src := range []string{"session 0a1b from base", "session 0a1c from a cold boot", ""} {
		w := templateWarning("base", src)
		if w == "" || !strings.Contains(w, "not built by warmpoold") {
			t.Fatalf("source %q: %q", src, w)
		}
	}
	if w := templateWarning("base", ""); !strings.Contains(w, "source: unknown") {
		t.Fatal(w)
	}
}

func TestParsePools(t *testing.T) {
	got, err := parsePools("alt=2,py-3=1", "base")
	if err != nil || len(got) != 2 || got["alt"] != 2 || got["py-3"] != 1 {
		t.Fatalf("%v %v", got, err)
	}
	if got, err := parsePools("", "base"); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
	for _, bad := range []string{"alt", "alt=0", "alt=-1", "alt=x", "Alt=1", "a/b=1", "base=2", "alt=1,alt=2", "alt=1,"} {
		if _, err := parsePools(bad, "base"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
