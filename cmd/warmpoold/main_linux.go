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
	"os/user"
	"path/filepath"
	"syscall"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
	"github.com/dbabi/warmpool/internal/api"
	"github.com/dbabi/warmpool/internal/egress"
	"github.com/dbabi/warmpool/internal/service"
	"github.com/dbabi/warmpool/internal/vm"
)

func main() {
	var (
		sock     = flag.String("socket", "/run/warmpool/warmpool.sock", "Unix socket for the API (mode 0600)")
		tcp      = flag.String("listen", "", "optional extra TCP listener, loopback only (e.g. 127.0.0.1:18150)")
		tlsAddr  = flag.String("listen-tls", "", "optional mutual-TLS listener for a scheduler: a private IP:port, never 0.0.0.0 or loopback (DECISIONS.md, \"Several hosts\")")
		tlsCert  = flag.String("tls-cert", "", "-listen-tls: this host's certificate (PEM)")
		tlsKey   = flag.String("tls-key", "", "-listen-tls: its key (PEM)")
		tlsCA    = flag.String("tls-client-ca", "", "-listen-tls: the CA whose client certificates are accepted (PEM); it must sign nothing but the scheduler's")
		state    = flag.String("state", "/srv/warmpool/state", "state dir on a reflink-capable filesystem")
		fcBin    = flag.String("firecracker", "/srv/warmpool/bin/firecracker", "firecracker binary")
		jailer   = flag.String("jailer", "/srv/warmpool/bin/jailer", "jailer binary")
		kernel   = flag.String("kernel", "/srv/warmpool/images/vmlinux", "guest kernel")
		rootfs   = flag.String("rootfs", "/srv/warmpool/images/rootfs.ext4", "base rootfs")
		poolSize = flag.Int("pool", 4, "warm pool size (0 disables)")
		poolsF   = flag.String("pools", "", "warm pools for other templates, as name=n,name=n (each template must exist)")
		auto     = flag.Bool("pool-auto", false, "size every template's pool by demand; -pool and -pools become floors (DECISIONS.md, #8)")
		autoMax  = flag.Int("pool-max", 4, "-pool-auto: a template's target ceiling")
		autoIdle = flag.Duration("pool-idle", time.Minute, "-pool-auto: a pool VM unclaimed this long lowers its pool's target by one")
		autoFgt  = flag.Duration("pool-forget", 10*time.Minute, "-pool-auto: a template with no create this long falls to its floor")
		autoTot  = flag.Int("pool-total", 0, "-pool-auto: cap on all pools' targets together (default -pool plus -pools plus -pool-max)")
		poolPar  = flag.Int("pool-concurrency", 2, "parallel restores while refilling")
		refillD  = flag.Duration("refill-delay", 0, "hold pool refills this long after a hit, so they do not compete with the claimed VM")
		maxSess  = flag.Int("max-sessions", 16, "concurrent sessions")
		maxVMs   = flag.Int("max-vms", 0, "one budget of microVMs for sessions and every pool (default -max-sessions plus all pools plus -pool-concurrency)")
		admitW   = flag.Duration("admit-wait", 0, "a create waits this long, first come first served, for a session place and a microVM before a 503 (0: refuse at once)")
		memMiB   = flag.Int("mem", 256, "guest memory MiB")
		vcpus    = flag.Int("vcpus", 1, "guest vCPUs")
		backend  = flag.String("backend", "uffd", "restore memory backend: uffd or file")
		prefetch = flag.Bool("prefetch", false, "uffd: prefetch the template's recorded working set")
		tmpl     = flag.String("template", "base", "default template (built from a cold boot if missing)")
		bootArgs = flag.String("boot-args", "", "extra guest kernel arguments for cold boots and new templates")
		running  = flag.Bool("pool-running", false, "pool: keep restored VMs running (idle) instead of paused, so no clock jump is replayed at claim")
		prewarm  = flag.Bool("prewarm", false, "pool: resume each restored VM, run the warm-up commands, pause again")
		record   = flag.Bool("record-ws", false, "re-record the default template's working set at startup")
		egressGW = flag.String("egress-gateway", "", "agent-gateway's dir (DIR/admin.sock, DIR/s/<session>/*.sock): each session gets brokered egress through it (docs/design/egress.md); off by default")
		egressU  = flag.String("egress-user", "warmpool-gw", "-egress-gateway: the user agent-gateway runs as, who must own DIR")
	)
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if *backend != string(vm.BackendUffd) && *backend != string(vm.BackendFile) {
		log.Fatalf("bad -backend %q", *backend)
	}
	if err := checkCounts(*maxSess, *poolSize, *poolPar); err != nil {
		log.Fatal(err)
	}
	pools, err := parsePools(*poolsF, *tmpl)
	if err != nil {
		log.Fatal(err)
	}
	pooled := *poolSize
	for _, n := range pools {
		pooled += n
	}
	var autoCfg *service.Auto
	if *auto {
		if *autoMax < 1 || *autoIdle <= 0 || *autoFgt <= 0 || *autoTot < 0 {
			log.Fatal("-pool-max, -pool-idle and -pool-forget must be positive, -pool-total 0 or more")
		}
		autoCfg = &service.Auto{Max: *autoMax, Idle: *autoIdle, Forget: *autoFgt, Total: *autoTot}
		if autoCfg.Total == 0 {
			autoCfg.Total = pooled + *autoMax
		}
		if autoCfg.Total < pooled {
			log.Fatalf("-pool-total %d is below -pool plus -pools (%d)", autoCfg.Total, pooled)
		}
		pooled = autoCfg.Total // the VM cap must hold every pool at once
	}
	budget := *maxVMs
	if budget <= 0 {
		budget = *maxSess + pooled + *poolPar
	}
	if *admitW < 0 {
		log.Fatal("-admit-wait must be 0 or more")
	}
	if *tcp != "" {
		if err := api.CheckLoopback(*tcp); err != nil {
			log.Fatal(err)
		}
	}
	if *tlsAddr != "" {
		if err := api.CheckPrivate(*tlsAddr); err != nil {
			log.Fatal(err)
		}
		if *tlsCert == "" || *tlsKey == "" || *tlsCA == "" {
			log.Fatal("-listen-tls needs -tls-cert, -tls-key and -tls-client-ca")
		}
	}
	// warmpoold never starts the gateway or waits for it: sessions start
	// either way, and the Registrar connects whenever the gateway is up.
	var eg *egressDeps
	if *egressGW != "" {
		uid, err := checkEgress(*egressGW, *egressU, user.Lookup)
		if err != nil {
			log.Fatal(err)
		}
		reg := &egress.Registrar{Admin: filepath.Join(*egressGW, "admin.sock"), GatewayUID: uid}
		eg = &egressDeps{reg: reg, relay: &egress.Relay{Dir: *egressGW, GatewayUID: uid, Ready: reg.Ready}}
	}
	lock, err := lockHost(hostLock)
	if err != nil {
		log.Fatal(err)
	}
	defer lock.Close()
	m, err := vm.NewManager(vm.Config{
		Firecracker: *fcBin, Jailer: *jailer, Kernel: *kernel, BaseRootfs: *rootfs, StateDir: *state,
		// One more than the budget: a working-set recording runs outside it.
		MaxVMs: budget + 1, VCPUs: *vcpus, MemMiB: *memMiB, BootArgs: *bootArgs, Egress: eg != nil,
	})
	if err != nil {
		log.Fatal(err)
	}
	l := launcher{m: m, backend: vm.Backend(*backend), prefetch: *prefetch, prewarm: *prewarm, running: *running, eg: eg}
	// A template left broken by a crash (#53) would block every start.
	if moved, err := m.QuarantineTemplate(*tmpl); err != nil {
		log.Fatal(err)
	} else if moved {
		log.Printf("warning: template %q did not load; moved it aside (.broken-%s-*) to build it again", *tmpl, *tmpl)
	}
	if t, err := m.LoadTemplate(*tmpl); err != nil {
		log.Printf("building template %q from a cold boot", *tmpl)
		if err := buildTemplate(m, *tmpl); err != nil {
			log.Fatal(err)
		}
	} else {
		if err := sameSize(t, m.Config()); err != nil {
			log.Fatalf("%v; restart with those flags or pick another -template", err)
		}
		if w := templateWarning(t.Name, t.Source); w != "" {
			log.Print(w)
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

	for name := range pools {
		t, err := m.LoadTemplate(name)
		if err != nil {
			log.Fatalf("-pools: template %q: %v (save one with POST /v1/sessions/{id}/snapshot)", name, err)
		}
		if err := sameSize(t, m.Config()); err != nil {
			log.Fatalf("-pools: %v", err)
		}
		if w := templateWarning(t.Name, t.Source); w != "" {
			log.Print(w)
		}
		// As for -template: a pool must not fill before -prefetch has a
		// working set to load.
		if *prefetch && t.WorkingSet == 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			err := recordWorkingSet(ctx, m, name)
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
	var tlsHosts []string
	if *tlsAddr != "" {
		ml, err := api.ListenMTLS(*tlsAddr, *tlsCert, *tlsKey, *tlsCA)
		if err != nil {
			log.Fatal(err)
		}
		ls = append(ls, ml)
		host, _, _ := net.SplitHostPort(*tlsAddr)
		tlsHosts = append(tlsHosts, host)
		log.Printf("serving on tls:%s (client certificates from %s only)", ml.Addr(), *tlsCA)
	}
	var regDone chan struct{}
	regCtx, regStop := context.WithCancel(context.Background())
	defer regStop()
	if eg != nil {
		regDone = make(chan struct{})
		go func() { eg.reg.Run(regCtx); close(regDone) }()
		log.Printf("egress through the gateway in %s (user %s)", *egressGW, *egressU)
	}
	svc := service.New(l, service.Config{DefaultTemplate: *tmpl, PoolSize: *poolSize, Pools: pools, Auto: autoCfg,
		PoolConcurrency: *poolPar, RefillDelay: *refillD, MaxSessions: *maxSess, MaxVMs: budget, AdmitWait: *admitW})
	var apiSvc api.Service = svc
	if eg != nil {
		apiSvc = egressSvc{svc, eg}
	}
	h := api.Handler(apiSvc, func() any { return m.Templates() }, tlsHosts...)
	log.Printf("serving on unix:%s (pool %d, backend %s)", *sock, *poolSize, *backend)
	for name, n := range pools {
		log.Printf("pool %d for template %s", n, name)
	}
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
	if eg != nil {
		regStop() // the Registrar sends the queued revokes for at most 1 s
		<-regDone
	}
	if n := m.InUse(); n != 0 {
		log.Printf("warning: %d microVMs still allocated", n)
	}
}

// egressSvc adds the egress block to /v1/stats.
type egressSvc struct {
	*service.Service
	eg *egressDeps
}

func (s egressSvc) Egress() any {
	return map[string]any{"gateway": s.eg.reg.Status(), "relay": s.eg.relay.Stats()}
}

// recordPause is how long the working-set recording keeps its VM paused
// before the claim it records.
const recordPause = 6 * time.Second

// buildTemplate cold-boots the base image and snapshots it once the agent
// answers, so restores start with the agent already listening.
func buildTemplate(m *vm.Manager, name string) error {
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
	t, err := mc.Snapshot(ctx, name, "boot")
	if err != nil {
		return err
	}
	log.Printf("template %s ready (%d MiB, phases %+v)", t.Name, t.MemMiB, mc.Phases)
	return recordWorkingSet(ctx, m, name)
}

// recordWorkingSet restores the template once with fault recording on,
// runs what every session runs first (init, a trivial exec, a shell), and
// stores the faulted pages so -prefetch can load them before they are
// touched.
func recordWorkingSet(ctx context.Context, m *vm.Manager, name string) error {
	// The recording follows a paused pool VM's life: the warm-up, a pause,
	// then the claim's resume, Init and execs. A guest that wakes from a
	// pause runs the timer work it deferred (see Prewarm). A recording with
	// no pause missed those pages, so every claim faulted them in: 95 to 193
	// faults a claim, by template, at 37 us each on x86 nested KVM and about
	// 0.57 ms each under the Mac's nesting (#9, results/bimodal-x86-2026-12-01).
	mc, err := m.Restore(ctx, name, vm.RestoreOptions{Backend: vm.BackendUffd, Resume: false, Record: true})
	if err != nil {
		return err
	}
	defer mc.Destroy()
	if err := mc.Prewarm(ctx, vm.WarmupCommands, false); err != nil {
		return err
	}
	// Longer than the guest's 5 s writeback period, so its timer runs too.
	select {
	case <-time.After(recordPause):
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := mc.Resume(ctx); err != nil {
		return err
	}
	if err := mc.Init(ctx); err != nil {
		return err
	}
	for _, argv := range vm.WarmupCommands {
		// The same agent timeout as prewarm: in a template saved from a
		// session, these binaries are the session's (DECISIONS.md, Prewarm).
		if _, err := mc.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: argv, TimeoutMS: 30000}); err != nil {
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
