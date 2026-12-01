//go:build linux || darwin

package main

// Startup checks. This file also builds on darwin so its tests run on the
// Mac; warmpoold itself is Linux-only.

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/dbabi/warmpool/internal/egress"
	"github.com/dbabi/warmpool/internal/vm"
)

// checkEgress checks -egress-gateway and -egress-user, and returns the
// gateway's uid: the user exists and is not root, and the dir is a real
// directory that only that user can write (docs/design/egress.md, 4.4).
// warmpoold dials sockets in it as root, so it trusts nothing else.
func checkEgress(dir, name string, lookup func(string) (*user.User, error)) (uint32, error) {
	u, err := lookup(name)
	if err != nil {
		return 0, fmt.Errorf("-egress-user: %w", err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil || uid == 0 {
		return 0, fmt.Errorf("-egress-user %s has uid %s: the gateway must run as its own user, never root", name, u.Uid)
	}
	if err := egress.CheckDir(dir, uint32(uid)); err != nil {
		return 0, fmt.Errorf("-egress-gateway: %w", err)
	}
	return uint32(uid), nil
}

// checkCounts rejects session and pool counts that the service or the pool
// would replace with a default. MaxVMs is computed from the flags, so it
// would no longer match what actually runs.
func checkCounts(maxSess, pool, poolPar int) error {
	switch {
	case maxSess < 1:
		return fmt.Errorf("-max-sessions %d: want at least 1", maxSess)
	case pool < 0:
		return fmt.Errorf("-pool %d: want 0 or more", pool)
	case poolPar < 1:
		return fmt.Errorf("-pool-concurrency %d: want at least 1", poolPar)
	}
	return nil
}

// parsePools reads -pools: "name=n,name=n", a warm pool of n VMs for each
// template besides def (whose pool is -pool). Names are template names; n
// is at least 1.
func parsePools(spec, def string) (map[string]int, error) {
	out := map[string]int{}
	if spec == "" {
		return out, nil
	}
	for _, kv := range strings.Split(spec, ",") {
		name, num, ok := strings.Cut(kv, "=")
		n, err := strconv.Atoi(num)
		switch {
		case !ok || err != nil || n < 1:
			return nil, fmt.Errorf("-pools %q: want name=n with n at least 1", kv)
		case !vm.ValidName(name):
			return nil, fmt.Errorf("-pools: bad template name %q", name)
		case name == def:
			return nil, fmt.Errorf("-pools: %q is -template; size its pool with -pool", name)
		case out[name] != 0:
			return nil, fmt.Errorf("-pools: %q twice", name)
		}
		out[name] = n
	}
	return out, nil
}

// hostLock is warmpoold's single-instance lock. It is host-wide, not per
// -state, because what two daemons would collide on is host-wide: the
// uids (30000 + slot), the warmpool cgroup and the default -socket.
const hostLock = "/run/warmpool/warmpoold.lock"

// lockHost takes an exclusive flock on path, waiting while another
// warmpoold holds it. The lock lasts while the returned file is open,
// which is the life of the process. Without it, a second daemon's startup
// cleanup would kill the first one's microVMs, and each would unlink the
// other's API socket.
func lockHost(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		log.Printf("waiting for the warmpoold that holds %s to exit", f.Name())
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
	}
	return f, nil
}

// templateWarning returns a warning when the pool template was not built by
// warmpoold itself (its meta.json source is not "boot"): every pool VM then
// starts inside one saved session's state (#25), and -prewarm runs its
// warm-up commands there (DECISIONS.md, Prewarm). Empty when it is ours.
func templateWarning(name, source string) string {
	if source == "boot" {
		return ""
	}
	if source == "" {
		source = "unknown"
	}
	return fmt.Sprintf("warning: pool template %q was not built by warmpoold (source: %s): "+
		"every pool VM starts inside that saved state; pool another template if that is not intended", name, source)
}
