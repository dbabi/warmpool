//go:build linux

// Command warmpoold serves the warmpool API: Firecracker microVM sandboxes
// restored from snapshots, with a warm pool of pre-restored, paused VMs.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
	"github.com/dbabi/warmpool/internal/api"
	"github.com/dbabi/warmpool/internal/service"
	"github.com/dbabi/warmpool/internal/vm"
)

func main() {
	var (
		sock     = flag.String("socket", "/run/warmpool/warmpool.sock", "Unix socket for the API (mode 0600)")
		tcp      = flag.String("listen", "", "optional extra TCP listener, loopback only (e.g. 127.0.0.1:18150)")
		state    = flag.String("state", "/srv/warmpool/state", "state dir on a reflink-capable filesystem")
		fcBin    = flag.String("firecracker", "/srv/warmpool/bin/firecracker", "firecracker binary")
		jailer   = flag.String("jailer", "/srv/warmpool/bin/jailer", "jailer binary")
		kernel   = flag.String("kernel", "/srv/warmpool/images/vmlinux", "guest kernel")
		rootfs   = flag.String("rootfs", "/srv/warmpool/images/rootfs.ext4", "base rootfs")
		poolSize = flag.Int("pool", 4, "warm pool size (0 disables)")
		poolPar  = flag.Int("pool-concurrency", 2, "parallel restores while refilling")
		refillD  = flag.Duration("refill-delay", 0, "hold pool refills this long after a hit, so they do not compete with the claimed VM")
		maxSess  = flag.Int("max-sessions", 16, "concurrent sessions")
		memMiB   = flag.Int("mem", 256, "guest memory MiB")
		vcpus    = flag.Int("vcpus", 1, "guest vCPUs")
		backend  = flag.String("backend", "uffd", "restore memory backend: uffd or file")
		prefetch = flag.Bool("prefetch", false, "uffd: prefetch the template's recorded working set")
		tmpl     = flag.String("template", "base", "default template (built from a cold boot if missing)")
		bootArgs = flag.String("boot-args", "", "extra guest kernel arguments for cold boots and new templates")
		prewarm  = flag.Bool("prewarm", false, "pool: resume each restored VM, run the warm-up commands, pause again")
		cands    = flag.Int("template-candidates", 1, "build this many snapshots of a missing template and keep the one with the fastest trial claims")
		settle   = flag.Duration("settle", 0, "idle the guest this long after warm-up before snapshotting a new template")
		record   = flag.Bool("record-ws", false, "re-record the default template's working set at startup")
	)
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if *backend != string(vm.BackendUffd) && *backend != string(vm.BackendFile) {
		log.Fatalf("bad -backend %q", *backend)
	}
	if err := checkCounts(*maxSess, *poolSize, *poolPar); err != nil {
		log.Fatal(err)
	}
	if *tcp != "" {
		if err := api.CheckLoopback(*tcp); err != nil {
			log.Fatal(err)
		}
	}
	lock, err := lockHost(hostLock)
	if err != nil {
		log.Fatal(err)
	}
	defer lock.Close()
	m, err := vm.NewManager(vm.Config{
		Firecracker: *fcBin, Jailer: *jailer, Kernel: *kernel, BaseRootfs: *rootfs, StateDir: *state,
		MaxVMs: *maxSess + *poolSize + *poolPar + 1, VCPUs: *vcpus, MemMiB: *memMiB, BootArgs: *bootArgs,
	})
	if err != nil {
		log.Fatal(err)
	}
	l := launcher{m: m, backend: vm.Backend(*backend), prefetch: *prefetch, prewarm: *prewarm}
	if t, err := m.LoadTemplate(*tmpl); err != nil {
		log.Printf("building template %q from a cold boot", *tmpl)
		if err := buildBestTemplate(m, l, *tmpl, *settle, *cands); err != nil {
			log.Fatal(err)
		}
	} else {
		if err := sameSize(t, m.Config()); err != nil {
			log.Fatalf("%v; restart with those flags or pick another -template", err)
		}
		// A failed record after the template was published leaves no
		// working set, and -prefetch would then silently prefetch nothing.
		if *record || (*prefetch && t.WorkingSet == 0) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			err := recordWorkingSet(ctx, m, *tmpl)
			cancel()
			if err != nil {
				log.Fatal(err)
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Bind before the service starts filling its pool, so a bad address
	// exits before any microVM exists.
	if err := os.MkdirAll(filepath.Dir(*sock), 0o700); err != nil {
		log.Fatal(err)
	}
	_ = os.Remove(*sock)
	old := syscall.Umask(0o177)
	ul, err := net.Listen("unix", *sock)
	syscall.Umask(old)
	if err != nil {
		log.Fatal(err)
	}
	ls := []net.Listener{ul}
	var tl net.Listener
	if *tcp != "" {
		if tl, err = net.Listen("tcp", *tcp); err != nil {
			log.Fatal(err)
		}
		ls = append(ls, tl)
	}
	svc := service.New(l, service.Config{DefaultTemplate: *tmpl, PoolSize: *poolSize,
		PoolConcurrency: *poolPar, RefillDelay: *refillD, MaxSessions: *maxSess})
	h := api.Handler(svc, func() any { return m.Templates() })
	log.Printf("serving on unix:%s (pool %d, backend %s)", *sock, *poolSize, *backend)
	if tl != nil {
		log.Printf("serving on tcp:%s", tl.Addr())
	}
	// Serve returns once in-flight requests have finished (or its grace
	// period ran out), so Close does not destroy sessions under them.
	// Closing the Unix listener also removes the socket file.
	if err := api.Serve(ctx, h, ls...); err != nil {
		log.Printf("serve: %v", err)
	}
	log.Printf("shutting down: destroying sessions and pool")
	svc.Close()
	if n := m.InUse(); n != 0 {
		log.Printf("warning: %d microVMs still allocated", n)
	}
}

// buildTemplate cold-boots the base image and snapshots it once the agent
// answers, so restores start with the agent already listening.
func buildTemplate(m *vm.Manager, name string, settle time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	mc, err := m.Boot(ctx)
	if err != nil {
		return err
	}
	defer mc.Destroy()
	// Touch the exec path once so its pages are part of the snapshot.
	if _, err := mc.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: []string{"true"}}); err != nil {
		return fmt.Errorf("warm-up exec: %w", err)
	}
	// Let deferred guest work (timers, workqueues, writeback) run before the
	// snapshot, so it is not replayed after every restore.
	time.Sleep(settle)
	t, err := mc.Snapshot(ctx, name)
	if err != nil {
		return err
	}
	log.Printf("template %s ready (%d MiB, phases %+v)", t.Name, t.MemMiB, mc.Phases)
	return recordWorkingSet(ctx, m, name)
}

// buildBestTemplate builds n candidate snapshots and keeps the one whose
// trial claims (restore as the pool would, prewarm, resume, init, exec) are
// fastest. n == 1 builds one template directly.
func buildBestTemplate(m *vm.Manager, l launcher, name string, settle time.Duration, n int) error {
	if n <= 1 {
		return buildTemplate(m, name, settle)
	}
	const trials = 5
	results := map[string][]time.Duration{}
	for i := 1; i <= n; i++ {
		cand := fmt.Sprintf("%s-cand%d", name, i)
		_ = m.DeleteTemplate(cand)
		if err := buildTemplate(m, cand, settle); err != nil {
			log.Printf("candidate %s: %v", cand, err)
			continue
		}
		for j := 0; j < trials; j++ {
			d, err := trialClaim(l, cand)
			if err != nil {
				log.Printf("candidate %s trial %d: %v", cand, j, err)
				continue
			}
			results[cand] = append(results[cand], d)
		}
	}
	best, note := pickTemplate(results)
	log.Printf("template %s: %s; keeping %s", name, note, best)
	for i := 1; i <= n; i++ {
		if c := fmt.Sprintf("%s-cand%d", name, i); c != best {
			_ = m.DeleteTemplate(c)
		}
	}
	if best == "" {
		return fmt.Errorf("no template candidate built")
	}
	return m.RenameTemplate(best, name, note+"; kept "+best)
}

// trialClaim times what a pool claim plus first exec costs on template.
func trialClaim(l launcher, template string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	sm, err := l.Restore(ctx, template, true)
	if err != nil {
		return 0, err
	}
	defer sm.Destroy()
	if err := sm.Warm(ctx); err != nil {
		return 0, err
	}
	start := time.Now()
	if err := sm.Resume(ctx); err != nil {
		return 0, err
	}
	if err := sm.Init(ctx); err != nil {
		return 0, err
	}
	if _, err := sm.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: []string{"true"}}); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

// recordWorkingSet restores the template once with fault recording on,
// runs what every session runs first (init, a trivial exec, a shell), and
// stores the faulted pages so -prefetch can load them before they are
// touched.
func recordWorkingSet(ctx context.Context, m *vm.Manager, name string) error {
	mc, err := m.Restore(ctx, name, vm.RestoreOptions{Backend: vm.BackendUffd, Resume: true, Record: true})
	if err != nil {
		return err
	}
	defer mc.Destroy()
	if err := mc.Init(ctx); err != nil {
		return err
	}
	for _, argv := range vm.WarmupCommands {
		if _, err := mc.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: argv}); err != nil {
			return fmt.Errorf("record exec: %w", err)
		}
	}
	pages := mc.RecordedPages()
	if err := m.SaveWorkingSet(name, pages); err != nil {
		return err
	}
	log.Printf("template %s: recorded working set of %d faults (%+v)", name, len(pages), mc.UffdStats())
	return nil
}
