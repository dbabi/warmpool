//go:build linux || darwin

package main

// Startup checks. This file also builds on darwin so its tests run on the
// Mac; warmpoold itself is Linux-only.

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"syscall"
)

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

// lockState takes an exclusive flock on dir/warmpoold.lock, waiting while
// another warmpoold holds it. The lock lasts while the returned file is
// open, which is the life of the process. Without it, a second daemon's
// startup cleanup would kill the first one's microVMs, and each would
// unlink the other's API socket.
func lockState(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o711); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "warmpoold.lock"), os.O_RDWR|os.O_CREATE, 0o600)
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
