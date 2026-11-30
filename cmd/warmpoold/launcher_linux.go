//go:build linux

package main

import (
	"context"

	"github.com/dbabi/warmpool/internal/service"
	"github.com/dbabi/warmpool/internal/vm"
)

// launcher adapts vm.Manager to service.Launcher.
type launcher struct {
	m        *vm.Manager
	backend  vm.Backend
	prefetch bool
	prewarm  bool
}

type machine struct {
	*vm.Machine
	prewarm bool
}

func (m machine) Warm(ctx context.Context) error {
	if !m.prewarm {
		return nil
	}
	return m.Prewarm(ctx, vm.WarmupCommands)
}

func (m machine) ID() string { return m.Machine.ID }

func (m machine) Snapshot(ctx context.Context, name string) error {
	_, err := m.Machine.Snapshot(ctx, name)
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

func (l launcher) Restore(ctx context.Context, template string, paused bool) (service.Machine, error) {
	mc, err := l.m.Restore(ctx, template, vm.RestoreOptions{Backend: l.backend, Resume: !paused, Prefetch: l.prefetch})
	if err != nil {
		return nil, err
	}
	return machine{mc, l.prewarm}, nil
}

func (l launcher) Boot(ctx context.Context) (service.Machine, error) {
	mc, err := l.m.Boot(ctx)
	if err != nil {
		return nil, err
	}
	return machine{mc, false}, nil
}

func (l launcher) HasTemplate(name string) bool {
	_, err := l.m.LoadTemplate(name)
	return err == nil
}
