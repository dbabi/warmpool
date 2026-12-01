//go:build linux

package main

import (
	"context"
	"fmt"

	"github.com/dbabi/warmpool/internal/egress"
	"github.com/dbabi/warmpool/internal/service"
	"github.com/dbabi/warmpool/internal/vm"
)

var _ service.Preparer = launcher{}

// launcher adapts vm.Manager to service.Launcher.
type launcher struct {
	m        *vm.Manager
	backend  vm.Backend
	prefetch bool
	prewarm  bool
	running  bool
	eg       *egressDeps // nil: egress is off
}

// egressDeps is what -egress-gateway adds: the gateway's sessions, and the
// relay that every armed endpoint copies to.
type egressDeps struct {
	reg   *egress.Registrar
	relay *egress.Relay
}

type machine struct {
	*vm.Machine
	prewarm bool
	running bool // pool VMs wait with vCPUs running instead of paused
	eg      *egressDeps
}

// Arm gives a claimed session its egress: a fresh key, registered with the
// gateway before the endpoint listens, so no connection waits on a name
// the Registrar does not know; then the env that points at it.
func (m machine) Arm(context.Context) ([]string, error) {
	if m.eg == nil {
		return nil, nil
	}
	name, key := "wp-"+m.Machine.ID, egress.Mint()
	m.eg.reg.Add(name, key)
	if err := m.Machine.Arm(m.eg.relay, name); err != nil {
		m.eg.reg.Revoke(name)
		return nil, err
	}
	return egress.Env(key), nil
}

// Destroy tears the VM down, its endpoint included, then queues the
// revoke of its gateway session without waiting for the ack: with the
// endpoint gone, nothing can use the session any more.
func (m machine) Destroy() error {
	err := m.Machine.Destroy()
	if m.eg != nil {
		m.eg.reg.Revoke("wp-" + m.Machine.ID)
	}
	return err
}

func (m machine) Warm(ctx context.Context) error {
	switch {
	case m.prewarm:
		return m.Prewarm(ctx, vm.WarmupCommands, m.running)
	case m.running:
		return m.Resume(ctx)
	}
	return nil
}

func (m machine) ID() string { return m.Machine.ID }

func (m machine) Snapshot(ctx context.Context, name string) error {
	_, err := m.Machine.Snapshot(ctx, name, vm.SessionSource(m.Machine.ID, m.Template))
	return err
}

func (m machine) Info() service.MachineInfo {
	info := service.MachineInfo{Template: m.Template, Pid: m.Pid(), UID: m.UID()}
	for _, p := range m.Phases {
		info.Phases = append(info.Phases, service.Phase{Name: p.Name, Dur: p.Dur})
	}
	if s := m.UffdStats(); s != nil {
		info.Uffd = s
	}
	return info
}

// Prepare records a template's working set before -pool-auto fills its
// pool, as startup does for -template: with -prefetch and no working set,
// a pool VM would prefetch nothing.
func (l launcher) Prepare(ctx context.Context, template string) error {
	if !l.prefetch {
		return nil
	}
	t, err := l.m.LoadTemplate(template)
	if err != nil {
		return err
	}
	if err := sameSize(t, l.m.Config()); err != nil {
		return err
	}
	if t.WorkingSet > 0 {
		return nil
	}
	// One recording at a time: the microVM cap leaves room for one outside
	// the VM budget (main_linux.go), and each template prepares on its own.
	select {
	case recording <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-recording }()
	return recordWorkingSet(ctx, l.m, template)
}

var recording = make(chan struct{}, 1)

func (l launcher) Restore(ctx context.Context, template string, paused bool) (service.Machine, error) {
	// A missing template is left to vm.Restore to report.
	if t, err := l.m.LoadTemplate(template); err == nil {
		if err := sameSize(t, l.m.Config()); err != nil {
			return nil, fmt.Errorf("%w: %w", service.ErrBadRequest, err)
		}
	}
	mc, err := l.m.Restore(ctx, template, vm.RestoreOptions{Backend: l.backend, Resume: !paused, Prefetch: l.prefetch})
	if err != nil {
		return nil, err
	}
	return machine{mc, l.prewarm, l.running, l.eg}, nil
}

func (l launcher) Boot(ctx context.Context) (service.Machine, error) {
	mc, err := l.m.Boot(ctx)
	if err != nil {
		return nil, err
	}
	return machine{mc, false, false, l.eg}, nil
}

func (l launcher) HasTemplate(name string) bool {
	_, err := l.m.LoadTemplate(name)
	return err == nil
}

// sameSize refuses a template whose guest is not the size this daemon runs
// (-mem, -vcpus). The jailer sizes every microVM's memory.max from -mem, so
// a larger snapshot is OOM-killed once its guest uses the difference, and a
// snapshot of any restored VM records the daemon's size, not the guest's.
func sameSize(t *vm.Template, cfg vm.Config) error {
	if t.MemMiB == cfg.MemMiB && t.VCPUs == cfg.VCPUs {
		return nil
	}
	return fmt.Errorf("template %s was built with -mem %d -vcpus %d, but warmpoold runs -mem %d -vcpus %d",
		t.Name, t.MemMiB, t.VCPUs, cfg.MemMiB, cfg.VCPUs)
}
