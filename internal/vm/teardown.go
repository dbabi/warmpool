package vm

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// cleanupStale removes the jails a crashed run left under jails, each with
// its netns (netnsPrefix + id) and its cgroup under cgroups. It acts only
// on ids it finds there: netns names and cgroups are host-wide, and another
// Manager with its own state dir (an integration test's) may own the rest.
func cleanupStale(jails, cgroups, netnsPrefix string) {
	ents, _ := os.ReadDir(jails)
	for _, e := range ents {
		id := e.Name()
		if !ValidName(id) {
			continue
		}
		log.Printf("vm: removing stale jail %s", id)
		killJailed(filepath.Join(cgroups, id))
		if err := removeJail(jails, cgroups, netnsPrefix, id); err != nil {
			log.Printf("vm: kept stale jail %s for the next start: %v", id, err)
		}
	}
}

// killJailed kills the processes in a stale jail's cgroup.
func killJailed(cgroup string) {
	b, err := os.ReadFile(filepath.Join(cgroup, "cgroup.procs"))
	if err != nil {
		return
	}
	for _, f := range strings.Fields(string(b)) {
		if pid, err := strconv.Atoi(f); err == nil && pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	time.Sleep(50 * time.Millisecond)
}

// removeJail deletes microVM id's netns (netnsPrefix + id) and its cgroup
// under cgroups, then its jail dir under jails. The jail dir is the only
// record that this state dir owns id, so it goes last, and stays if the
// netns or the cgroup is left: the next start finds it and tries again.
func removeJail(jails, cgroups, netnsPrefix, id string) error {
	var errs []error
	if err := runIP(nil, "netns", "del", netnsPrefix+id); err != nil && !strings.Contains(err.Error(), "No such file") {
		errs = append(errs, err)
	}
	// rmdir fails with EBUSY until the killed Firecracker's last task has
	// left the cgroup.
	cg := filepath.Join(cgroups, id)
	for i := 0; ; i++ {
		err := os.Remove(cg)
		if err == nil || os.IsNotExist(err) {
			break
		}
		if i == 49 {
			errs = append(errs, fmt.Errorf("remove cgroup: %w", err))
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return os.RemoveAll(filepath.Join(jails, id))
}

func runIP(stdin []byte, args ...string) error {
	cmd := exec.Command("ip", args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ip %s: %v: %s", strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return nil
}
