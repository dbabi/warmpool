//go:build linux

// Command warmpool-agent runs as PID 1 inside a warmpool guest. It mounts
// the basic filesystems, reaps orphans and serves host requests on vsock.
package main

import (
	"log"
	"os"
	"os/exec"
	"runtime/debug"
	"time"

	"github.com/dbabi/warmpool/internal/agent"
	"github.com/dbabi/warmpool/internal/agentproto"
	"golang.org/x/sys/unix"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("warmpool-agent: ")
	// The kernel never OOM-kills PID 1; it panics instead. GOGC alone lets
	// the heap reach twice what was live at the last GC, so garbage from
	// one burst of large calls could stack on the next. Half the guest's
	// RAM is the agent's budget (DECISIONS.md, "Guest memory").
	var si unix.Sysinfo_t
	if err := unix.Sysinfo(&si); err == nil {
		debug.SetMemoryLimit(int64(si.Totalram) * int64(si.Unit) / 2)
	}
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"TERM=dumb",
	}
	var reaper *agent.Reaper
	if os.Getpid() == 1 {
		setupPID1()
		reaper = agent.NewReaper()
		go agent.RunReapLoop(reaper)
	}
	l, err := agent.ListenVsock(agentproto.Port)
	if err != nil {
		log.Fatal(err)
	}
	a := &agent.Agent{Sys: agent.LinuxSystem{}, Reaper: reaper, PipeGrace: 200 * time.Millisecond, Env: env}
	log.Printf("listening on vsock port %d", agentproto.Port)
	log.Fatal(a.Serve(l))
}

func setupPID1() {
	// tmpfs pages stay until their files are deleted (there is no swap, and
	// the OOM killer cannot free them), and without size= each tmpfs may
	// fill half of RAM. Together these get a quarter; the agent's budget is
	// half (DECISIONS.md, "Guest memory").
	mounts := []struct {
		src, dst, fstype string
		flags            uintptr
		data             string
	}{
		{"proc", "/proc", "proc", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, ""},
		{"sysfs", "/sys", "sysfs", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, ""},
		{"devtmpfs", "/dev", "devtmpfs", unix.MS_NOSUID, "mode=0755"},
		{"devpts", "/dev/pts", "devpts", unix.MS_NOSUID | unix.MS_NOEXEC, "gid=5,mode=620,ptmxmode=666"},
		{"tmpfs", "/dev/shm", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=1777,size=4%"},
		{"tmpfs", "/tmp", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=1777,size=20%"},
		{"tmpfs", "/run", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=0755,size=1%"},
	}
	for _, m := range mounts {
		_ = os.MkdirAll(m.dst, 0o755)
		if err := unix.Mount(m.src, m.dst, m.fstype, m.flags, m.data); err != nil && err != unix.EBUSY {
			log.Printf("mount %s: %v", m.dst, err)
		}
	}
	if err := linkStdio("/dev"); err != nil {
		log.Printf("dev links: %v", err)
	}
	_ = unix.Sethostname([]byte("warmpool"))
	// eth0 is configured by the kernel ip= argument; bring up loopback.
	// Before the reap loop starts, so os/exec may wait for it.
	if out, err := exec.Command("/sbin/ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
		log.Printf("lo up: %v %s", err, out)
	}
}
