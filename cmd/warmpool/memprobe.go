package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// vmMem is what one microVM holds in host memory.
type vmMem struct {
	ID            string `json:"id"`
	Pid           int    `json:"pid"`
	RssKiB        int64  `json:"rss_kib"`
	PssKiB        int64  `json:"pss_kib"`
	AnonKiB       int64  `json:"anon_kib"`
	CgroupCurrent int64  `json:"cgroup_memory_current"`
	CgroupAnon    int64  `json:"cgroup_anon"`
	CgroupFile    int64  `json:"cgroup_file"`
}

// memSnapshot is one probe of the host.
type memSnapshot struct {
	When            time.Time        `json:"when"`
	MemAvailableKiB int64            `json:"mem_available_kib"`
	VMs             []vmMem          `json:"vms"`
	KSM             map[string]int64 `json:"ksm,omitempty"`
}

// parseKiBFields reads "Key:   123 kB" lines (smaps_rollup, meminfo) and
// returns the values of the keys asked for, in KiB.
func parseKiBFields(text string, keys ...string) map[string]int64 {
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	out := map[string]int64{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		k, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok || !want[k] {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		if v, err := strconv.ParseInt(f[0], 10, 64); err == nil {
			out[k] = v
		}
	}
	return out
}

// parseFlatKeyed reads "key value" lines (memory.stat) for the keys asked for.
func parseFlatKeyed(text string, keys ...string) map[string]int64 {
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	out := map[string]int64{}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || !want[f[0]] {
			continue
		}
		if v, err := strconv.ParseInt(f[1], 10, 64); err == nil {
			out[f[0]] = v
		}
	}
	return out
}

func readInt(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return -1
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return -1
	}
	return v
}

// probe reads every microVM cgroup under cgroupRoot (one dir per VM id).
func probe(cgroupRoot, procRoot, ksmRoot, meminfo string) (memSnapshot, error) {
	snap := memSnapshot{When: time.Now().UTC()}
	if b, err := os.ReadFile(meminfo); err == nil {
		snap.MemAvailableKiB = parseKiBFields(string(b), "MemAvailable")["MemAvailable"]
	}
	dirs, err := filepath.Glob(filepath.Join(cgroupRoot, "*", "cgroup.procs"))
	if err != nil {
		return snap, err
	}
	for _, procs := range dirs {
		dir := filepath.Dir(procs)
		b, _ := os.ReadFile(procs)
		pids := strings.Fields(string(b))
		if len(pids) == 0 {
			continue
		}
		pid, _ := strconv.Atoi(pids[0])
		m := vmMem{ID: filepath.Base(dir), Pid: pid, CgroupCurrent: readInt(filepath.Join(dir, "memory.current"))}
		if sb, err := os.ReadFile(filepath.Join(dir, "memory.stat")); err == nil {
			st := parseFlatKeyed(string(sb), "anon", "file")
			m.CgroupAnon, m.CgroupFile = st["anon"], st["file"]
		}
		if rb, err := os.ReadFile(filepath.Join(procRoot, pids[0], "smaps_rollup")); err == nil {
			r := parseKiBFields(string(rb), "Rss", "Pss", "Anonymous")
			m.RssKiB, m.PssKiB, m.AnonKiB = r["Rss"], r["Pss"], r["Anonymous"]
		}
		snap.VMs = append(snap.VMs, m)
	}
	sort.Slice(snap.VMs, func(i, j int) bool { return snap.VMs[i].ID < snap.VMs[j].ID })
	if ksmRoot != "" {
		ksm := map[string]int64{}
		for _, k := range []string{"run", "pages_shared", "pages_sharing", "pages_unshared", "full_scans"} {
			if v := readInt(filepath.Join(ksmRoot, k)); v >= 0 {
				ksm[k] = v
			}
		}
		if v := ksmdCPUms(procRoot); v >= 0 {
			ksm["ksmd_cpu_ms"] = v
		}
		if len(ksm) > 0 {
			snap.KSM = ksm
		}
	}
	return snap, nil
}

// ksmdCPUms is the CPU time ksmd has used since boot (utime+stime, in
// USER_HZ ticks, which are 10 ms on Linux), or -1 if there is no ksmd.
func ksmdCPUms(procRoot string) int64 {
	comms, _ := filepath.Glob(filepath.Join(procRoot, "[0-9]*", "comm"))
	for _, c := range comms {
		if b, err := os.ReadFile(c); err != nil || strings.TrimSpace(string(b)) != "ksmd" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(filepath.Dir(c), "stat"))
		if err != nil {
			return -1
		}
		i := strings.LastIndexByte(string(b), ')') // comm may hold spaces and parens
		if i < 0 {
			return -1
		}
		f := strings.Fields(string(b[i+1:])) // f[0] is field 3 (state); utime is 14, stime 15
		if len(f) < 13 {
			return -1
		}
		u, err1 := strconv.ParseInt(f[11], 10, 64)
		st, err2 := strconv.ParseInt(f[12], 10, 64)
		if err1 != nil || err2 != nil {
			return -1
		}
		return (u + st) * 10
	}
	return -1
}

// summary is the per-VM median and the totals of a snapshot.
func summary(s memSnapshot) string {
	if len(s.VMs) == 0 {
		return fmt.Sprintf("%d VMs, MemAvailable %d MiB", 0, s.MemAvailableKiB/1024)
	}
	med := func(f func(vmMem) int64) int64 {
		v := make([]int64, len(s.VMs))
		for i, m := range s.VMs {
			v[i] = f(m)
		}
		sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
		return v[len(v)/2]
	}
	var pss int64
	for _, m := range s.VMs {
		pss += m.PssKiB
	}
	out := fmt.Sprintf("%d VMs: per VM p50 rss %.1f MiB, pss %.1f MiB, anon %.1f MiB, cgroup %.1f MiB; total pss %.1f MiB; MemAvailable %d MiB",
		len(s.VMs), float64(med(func(m vmMem) int64 { return m.RssKiB }))/1024, float64(med(func(m vmMem) int64 { return m.PssKiB }))/1024,
		float64(med(func(m vmMem) int64 { return m.AnonKiB }))/1024, float64(med(func(m vmMem) int64 { return m.CgroupCurrent }))/(1<<20),
		float64(pss)/1024, s.MemAvailableKiB/1024)
	if s.KSM != nil {
		out += fmt.Sprintf("; ksm run=%d shared=%d sharing=%d full_scans=%d", s.KSM["run"], s.KSM["pages_shared"], s.KSM["pages_sharing"], s.KSM["full_scans"])
	}
	return out
}

// memprobe prints (and appends to -out) one snapshot of every microVM's memory.
func memprobe(args []string) error {
	fs := flag.NewFlagSet("memprobe", flag.ExitOnError)
	out := fs.String("out", "", "append the snapshot as one JSON line to this file")
	label := fs.String("label", "", "label stored with the snapshot")
	cg := fs.String("cgroup", "/sys/fs/cgroup/warmpool", "warmpoold's parent cgroup")
	_ = fs.Parse(args)
	s, err := probe(*cg, "/proc", "/sys/kernel/mm/ksm", "/proc/meminfo")
	if err != nil {
		return err
	}
	fmt.Println(summary(s))
	if *out == "" {
		return nil
	}
	b, _ := json.Marshal(struct {
		Label string `json:"label"`
		memSnapshot
	}{*label, s})
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}
