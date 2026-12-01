package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dbabi/warmpool/internal/client"
	"github.com/dbabi/warmpool/internal/service"
)

type check struct {
	Name     string `json:"name"`
	Pass     bool   `json:"pass"`
	Evidence string `json:"evidence"`
}

type report struct {
	When     time.Time `json:"when"`
	N        int       `json:"sessions"`
	Sessions []string  `json:"session_ids"`
	Checks   []check   `json:"checks"`
	Pass     bool      `json:"pass"`
}

func (r *report) add(name string, pass bool, format string, a ...any) {
	r.Checks = append(r.Checks, check{name, pass, redact(fmt.Sprintf(format, a...))})
}

// amend adds to check name's evidence; it passes only if it did and pass holds.
func (r *report) amend(name string, pass bool, format string, a ...any) {
	for i := range r.Checks {
		if c := &r.Checks[i]; c.Name == name {
			c.Pass = c.Pass && pass
			c.Evidence += "; " + redact(fmt.Sprintf(format, a...))
		}
	}
}

func token() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// isolation starts N sessions at once and checks that none can see
// another's files, processes or network, that clones of one snapshot do not
// share RNG output, what listens where, and that teardown leaves nothing
// behind. With -egress it also checks brokered egress (docs/design/egress.md,
// 9.4; isoegress.go). Host-side checks read /proc, so run it as root on the
// warmpoold host.
func isolation(args []string) error {
	fs := flag.NewFlagSet("isolation", flag.ExitOnError)
	addr := fs.String("addr", "/run/warmpool/warmpool.sock", "warmpoold socket")
	n := fs.Int("n", 8, "concurrent sessions")
	out := fs.String("out", "", "output path prefix (writes .json and .txt)")
	hostIP := fs.String("host-ip", "", "an address of the warmpoold host outside the sessions' netns (probe target)")
	stateDir := fs.String("state", "/srv/warmpool/state", "warmpoold state dir (for leak checks)")
	par := fs.Int("par", 2, "sessions probed at once")
	egressOn := fs.Bool("egress", false, "also check brokered egress, against warmpoold -egress-gateway and the gateway of scripts/gateway.sh; runs the stand-ins on 127.0.0.1:18153-18154")
	gwDir := fs.String("gateway", "/run/warmpool-gw", "the gateway's dir (admin.sock, s/)")
	auditLog := fs.String("audit-log", "/var/lib/warmpool-gw/audit.jsonl", "-egress: the gateway's audit log")
	upKey := fs.String("upstream-key", "/etc/warmpool-gw/anthropic.key", "-egress: the fake key the gateway sends the vendor stand-in")
	daemonLog := fs.String("daemon-log", "", "-egress: warmpoold's log, whose growth egress-floods bounds")
	_ = fs.Parse(args)
	c := client.New(*addr)
	limit := 5 * time.Minute
	if *egressOn {
		limit = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	rep := &report{When: time.Now().UTC(), N: *n}
	var eg *egressRun
	if *egressOn {
		var err error
		eg, err = startEgress(egressOpts{addr: *addr, gateway: *gwDir, audit: *auditLog, upKey: *upKey, daemonLog: *daemonLog, state: *stateDir})
		if err != nil {
			return err
		}
		defer eg.close()
	}

	// 1. Start N sessions concurrently.
	sessions, err := createAll(ctx, c, *n)
	if err != nil {
		return err
	}
	defer func() {
		for _, s := range sessions {
			_ = c.Destroy(context.Background(), s.ID)
		}
	}()
	tokens := make([]string, *n)
	srcs := map[service.Source]int{}
	for i, s := range sessions {
		tokens[i] = token()
		rep.Sessions = append(rep.Sessions, s.ID)
		srcs[s.Source]++
	}
	rep.add("concurrent-create", true, "%d sessions created concurrently, sources %v", *n, srcs)

	// each runs f for every session, -par at a time, and collects outputs.
	// All sessions stay alive throughout; only the probes are throttled, so
	// a contended host does not turn isolation checks into timeouts.
	each := eachOf(sessions, *par)

	// 2. Plant a token in files, shared memory, a process and a listener.
	_, err = each(func(i int, s *service.Session) (string, error) {
		if err := c.PutFile(ctx, s.ID, "/root/secret", []byte(tokens[i])); err != nil {
			return "", err
		}
		return c.Sh(ctx, s.ID, fmt.Sprintf(
			"echo %[1]s > /dev/shm/secret; echo %[1]s > /tmp/secret; "+
				// a process whose argv carries the token (a script whose sh stays in ps; a
				// renamed busybox would look for an applet of that name)
				"printf '#!/bin/sh\\nsleep 600\\n' > /tmp/marker-%[1]s; chmod +x /tmp/marker-%[1]s; "+
				"setsid sh /tmp/marker-%[1]s </dev/null >/dev/null 2>&1 & "+
				// a TCP listener on the guest IP that answers with the token
				"setsid sh -c 'while true; do echo %[1]s | nc -l -p 8080; done' </dev/null >/dev/null 2>&1 & "+
				"sleep 0.3; echo planted", tokens[i]))
	})
	if err != nil {
		return err
	}

	// 3. Files: own token readable; no other token anywhere on disk or tmpfs.
	fileOuts, err := each(func(i int, s *service.Session) (string, error) {
		own, err := c.GetFile(ctx, s.ID, "/root/secret")
		if err != nil {
			return "", err
		}
		var others []string
		for j, t := range tokens {
			if j != i {
				others = append(others, t)
			}
		}
		pat := strings.Join(others, "\\|")
		found, _ := c.Sh(ctx, s.ID, fmt.Sprintf("grep -rl '%s' /root /tmp /dev/shm /etc /var /home 2>/dev/null; ls /tmp | grep -c marker-", pat))
		return fmt.Sprintf("own=%t foreign_hits=%q", string(own) == tokens[i], strings.TrimSpace(found)), nil
	})
	if err != nil {
		return err
	}
	pass := true
	for _, o := range fileOuts {
		pass = pass && o == `own=true foreign_hits="1"`
	}
	rep.add("files", pass, "each session reads its own token and finds no other session's token (grep of /root /tmp /dev/shm /etc /var /home; exactly 1 marker binary): %v", fileOuts)

	// 4. Processes: ps shows only this session's marker.
	psOuts, err := each(func(i int, s *service.Session) (string, error) {
		// 16 hex digits, so the grep does not match its own argv.
		o, err := c.Sh(ctx, s.ID, "ps -o args | grep -o 'marker-[0-9a-f]\\{16\\}' | sort -u")
		return strings.TrimSpace(o), err
	})
	if err != nil {
		return err
	}
	pass = true
	for i, o := range psOuts {
		pass = pass && o == "marker-"+tokens[i]
	}
	rep.add("processes", pass, "ps in each session lists only its own marker process: %v", psOuts)

	// 5. Network: identical guest IPs, but every connection to 172.16.0.2:8080
	// reaches the session's own listener; the host-side tap answers ping;
	// nothing outside the netns is reachable.
	netOuts, err := each(func(i int, s *service.Session) (string, error) {
		self, _ := c.Sh(ctx, s.ID, "nc -w 2 172.16.0.2 8080")
		gw, _ := c.Sh(ctx, s.ID, "ping -c 1 -W 1 172.16.0.1 >/dev/null 2>&1 && echo up || echo down")
		probe := "8.8.8.8"
		if *hostIP != "" {
			probe = *hostIP
		}
		esc, _ := c.Sh(ctx, s.ID, fmt.Sprintf("(nc -w 2 %s 22 </dev/null && echo open) 2>/dev/null || echo blocked; "+
			"ping -c 1 -W 1 %s >/dev/null 2>&1 && echo ping-ok || echo ping-blocked", probe, probe))
		neigh, _ := c.Sh(ctx, s.ID, "ping -c 2 -W 1 -b 172.16.0.3 >/dev/null 2>&1; ip neigh | awk '{print $1}' | sort -u | tr '\\n' ' '")
		return fmt.Sprintf("self=%s gw=%s escape=%s neigh=%s", strings.TrimSpace(self), strings.TrimSpace(gw),
			strings.Join(strings.Fields(esc), ","), strings.TrimSpace(neigh)), nil
	})
	if err != nil {
		return err
	}
	pass = true
	for i, o := range netOuts {
		pass = pass && o == fmt.Sprintf("self=%s gw=up escape=blocked,ping-blocked neigh=172.16.0.1", tokens[i])
	}
	rep.add("network", pass, "connect to 172.16.0.2:8080 returns the session's own token; gateway up; outside address blocked; only neighbor is the host tap: %v", netOuts)

	// 6. RNG: clones of one snapshot must not produce the same random bytes.
	rngOuts, err := each(func(i int, s *service.Session) (string, error) {
		o, err := c.Sh(ctx, s.ID, "head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \\n'; echo; cat /proc/sys/kernel/random/uuid")
		return strings.TrimSpace(o), err
	})
	if err != nil {
		return err
	}
	uniq := map[string]bool{}
	for _, o := range rngOuts {
		for _, line := range strings.Split(o, "\n") {
			uniq[line] = true
		}
	}
	rep.add("rng-divergence", len(uniq) == 2**n, "16 bytes of /dev/urandom and a kernel uuid per session, all distinct (%d unique of %d): %v", len(uniq), 2**n, rngOuts)

	// 7. Host side: distinct pid, uid, netns, cgroup, rootfs inode.
	hostPass, hostEv := hostChecks(sessions, *stateDir)
	rep.add("host-separation", hostPass, "%s", hostEv)

	// 8. Listeners in the host netns, in each session's and each pool VM's.
	lisPass, lisEv := listenersCheck(sessions, *addr, *gwDir, *egressOn)
	rep.add("listeners", lisPass, "%s", lisEv)

	// 9. Egress, then tunnels from every session, open at Destroy.
	if eg != nil {
		eg.run(ctx, c, sessions, each, rep)
	}

	// 10. Teardown: destroy all and check jails, netns and cgroups return to
	// the pool's own count.
	for _, s := range sessions {
		if err := c.Destroy(ctx, s.ID); err != nil {
			return fmt.Errorf("destroy %s: %w", s.ID, err)
		}
	}
	destroyed := time.Now()
	time.Sleep(200 * time.Millisecond)
	leakPass, leakEv := leakCheck(c, sessions, *stateDir)
	rep.add("teardown", leakPass, "%s", leakEv)
	if eg != nil {
		p, ev := eg.teardownSockets(destroyed)
		rep.add("teardown-sockets", p, "%s", ev)
	}

	rep.Pass = true
	for _, ch := range rep.Checks {
		rep.Pass = rep.Pass && ch.Pass
	}
	var txt strings.Builder
	for _, ch := range rep.Checks {
		st := "PASS"
		if !ch.Pass {
			st = "FAIL"
		}
		fmt.Fprintf(&txt, "%s %-16s %s\n", st, ch.Name, ch.Evidence)
	}
	fmt.Fprintf(&txt, "overall: pass=%t\n", rep.Pass)
	fmt.Print(txt.String())
	if *out != "" {
		_ = os.MkdirAll(filepath.Dir(*out), 0o755)
		b, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(*out+".json", append(b, '\n'), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(*out+".txt", []byte(txt.String()), 0o644); err != nil {
			return err
		}
	}
	if !rep.Pass {
		return fmt.Errorf("isolation checks failed")
	}
	return nil
}

// sessionAPI is the part of the client that createAll uses.
type sessionAPI interface {
	Create(ctx context.Context, template string, mode service.Mode) (*service.Session, error)
	Destroy(ctx context.Context, id string) error
}

// createAll starts n sessions concurrently. If any create fails, it
// destroys the ones that were created before returning the error:
// sessions outlive this process (warmpoold only drops them on DELETE or
// shutdown).
func createAll(ctx context.Context, c sessionAPI, n int) ([]*service.Session, error) {
	sessions := make([]*service.Session, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sessions[i], errs[i] = c.Create(ctx, "", service.ModeAuto)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			for j, s := range sessions {
				if errs[j] == nil {
					_ = c.Destroy(context.Background(), s.ID)
				}
			}
			return nil, fmt.Errorf("create session %d: %w", i, err)
		}
	}
	return sessions, nil
}

// eachOf runs f for every session, par at a time, and collects outputs.
func eachOf(sessions []*service.Session, par int) eachFunc {
	sem := make(chan struct{}, par)
	return func(f func(i int, s *service.Session) (string, error)) ([]string, error) {
		outs := make([]string, len(sessions))
		errs := make([]error, len(sessions))
		var wg sync.WaitGroup
		for i, s := range sessions {
			wg.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				outs[i], errs[i] = f(i, s)
			})
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				return nil, fmt.Errorf("session %d (%s): %w", i, sessions[i].ID, err)
			}
		}
		return outs, nil
	}
}

// checkCreds checks a /proc/<pid>/status: the real, effective, saved and
// filesystem uid and gid must all be uid (the jailer gives each microVM
// uid == gid), and uid must not be root.
func checkCreds(status string, uid int) error {
	if uid == 0 {
		return errors.New("uid 0")
	}
	found := 0
	for _, line := range strings.Split(status, "\n") {
		key, ids, ok := strings.Cut(line, ":")
		if !ok || (key != "Uid" && key != "Gid") {
			continue
		}
		f := strings.Fields(ids)
		if len(f) != 4 {
			return fmt.Errorf("%s: %q, want 4 ids", key, ids)
		}
		for _, id := range f {
			if v, err := strconv.Atoi(id); err != nil || v != uid {
				return fmt.Errorf("%s: %s, want %d", key, strings.Join(f, " "), uid)
			}
		}
		found++
	}
	if found != 2 {
		return errors.New("no Uid and Gid lines")
	}
	return nil
}

func hostChecks(sessions []*service.Session, stateDir string) (bool, string) {
	pids, uids, nets, cgs, inodes := map[int]bool{}, map[int]bool{}, map[string]bool{}, map[string]bool{}, map[uint64]bool{}
	var rows []string
	for _, s := range sessions {
		pid := s.Machine.Pid
		netns, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/net", pid))
		if err != nil {
			return false, fmt.Sprintf("read netns of pid %d: %v (run as root on the host)", pid, err)
		}
		// The uid the daemon reports is its own bookkeeping; check what the
		// kernel says the process runs as.
		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err == nil {
			err = checkCreds(string(status), s.Machine.UID)
		}
		if err != nil {
			return false, fmt.Sprintf("credentials of pid %d (session %s): %v", pid, s.ID, err)
		}
		cg, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
		var ino uint64
		if fi, err := os.Stat(filepath.Join(stateDir, "jail", "firecracker", s.ID, "root", "rootfs.ext4")); err == nil {
			ino = inode(fi)
		}
		pids[pid], uids[s.Machine.UID], nets[netns], cgs[strings.TrimSpace(string(cg))], inodes[ino] = true, true, true, true, true
		rows = append(rows, fmt.Sprintf("%s pid=%d uid=%d %s cgroup=%s rootfs_ino=%d", s.ID, pid, s.Machine.UID, netns, strings.TrimSpace(string(cg)), ino))
	}
	hostNet, _ := os.Readlink("/proc/self/ns/net")
	n := len(sessions)
	ok := len(pids) == n && len(uids) == n && len(nets) == n && len(cgs) == n && len(inodes) == n && !nets[hostNet] && !inodes[0]
	sort.Strings(rows)
	return ok, fmt.Sprintf("distinct pids=%d uids=%d (uid and gid checked in /proc) netns=%d cgroups=%d rootfs inodes=%d of %d; host netns %s not used; %s",
		len(pids), len(uids), len(nets), len(cgs), len(inodes), n, hostNet, strings.Join(rows, "; "))
}

func leakCheck(c *client.Client, sessions []*service.Session, stateDir string) (bool, string) {
	st, err := c.Stats(context.Background())
	if err != nil {
		return false, err.Error()
	}
	jails, _ := os.ReadDir(filepath.Join(stateDir, "jail", "firecracker"))
	cgs, _ := filepath.Glob("/sys/fs/cgroup/warmpool/*/cgroup.procs")
	nsList, _ := filepath.Glob("/var/run/netns/warmpool-*")
	left := 0
	for _, s := range sessions {
		for _, p := range []string{filepath.Join(stateDir, "jail", "firecracker", s.ID), "/sys/fs/cgroup/warmpool/" + s.ID, "/var/run/netns/warmpool-" + s.ID} {
			if _, err := os.Stat(p); err == nil {
				left++
			}
		}
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", s.Machine.Pid)); err == nil {
			left++
		}
	}
	// Only the warm pools' VMs (ready + in flight) may remain.
	pooled := st.Pool.Ready + st.Pool.Inflight
	if st.Pools != nil {
		pooled = 0
		for _, p := range st.Pools {
			pooled += p.Ready + p.Inflight
		}
	}
	ok := left == 0 && st.Sessions == 0 && len(jails) <= pooled && len(cgs) <= pooled && len(nsList) <= pooled
	return ok, fmt.Sprintf("destroyed sessions leave %d jails/cgroups/netns/processes; daemon reports %d sessions; remaining jails=%d cgroups=%d netns=%d, pool holds %d",
		left, st.Sessions, len(jails), len(cgs), len(nsList), pooled)
}
