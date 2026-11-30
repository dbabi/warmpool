package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseKiBFields(t *testing.T) {
	smaps := "55d0c0000000-7ffd00000000 ---p 00000000 00:00 0 [rollup]\nRss:               10240 kB\nPss:                4096 kB\nPss_Anon:           2048 kB\nAnonymous:          8192 kB\nSwap:                  0 kB\n"
	got := parseKiBFields(smaps, "Rss", "Pss", "Anonymous")
	if got["Rss"] != 10240 || got["Pss"] != 4096 || got["Anonymous"] != 8192 || len(got) != 3 {
		t.Fatalf("%v", got)
	}
	mi := parseKiBFields("MemTotal: 6051840 kB\nMemAvailable:   5300000 kB\n", "MemAvailable")
	if mi["MemAvailable"] != 5300000 {
		t.Fatal(mi)
	}
}

func TestParseFlatKeyed(t *testing.T) {
	got := parseFlatKeyed("anon 8388608\nfile 4096\nkernel 123\nanon_thp 0\n", "anon", "file")
	if got["anon"] != 8388608 || got["file"] != 4096 || len(got) != 2 {
		t.Fatal(got)
	}
}

func TestProbeReadsCgroupsAndProc(t *testing.T) {
	root := t.TempDir()
	cg, proc, ksm := filepath.Join(root, "cg"), filepath.Join(root, "proc"), filepath.Join(root, "ksm")
	write := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(cg, "bbb", "cgroup.procs"), "42\n")
	write(filepath.Join(cg, "bbb", "memory.current"), "20971520\n")
	write(filepath.Join(cg, "bbb", "memory.stat"), "anon 10485760\nfile 1048576\n")
	write(filepath.Join(proc, "42", "smaps_rollup"), "Rss: 12288 kB\nPss: 6144 kB\nAnonymous: 9216 kB\n")
	write(filepath.Join(cg, "aaa", "cgroup.procs"), "") // exited VM: skipped
	write(filepath.Join(ksm, "pages_sharing"), "1500\n")
	write(filepath.Join(ksm, "run"), "1\n")
	write(filepath.Join(proc, "7", "comm"), "kworker/0:1\n")
	write(filepath.Join(proc, "9", "comm"), "ksmd\n")
	write(filepath.Join(proc, "9", "stat"), "9 (ksmd) S 2 0 0 0 -1 2129984 0 0 0 0 31 7 0 0 25 5 1 0 30 0 0\n")
	write(filepath.Join(root, "meminfo"), "MemAvailable: 4096000 kB\n")
	s, err := probe(cg, proc, ksm, filepath.Join(root, "meminfo"))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.VMs) != 1 || s.VMs[0].ID != "bbb" || s.VMs[0].Pid != 42 || s.VMs[0].PssKiB != 6144 ||
		s.VMs[0].CgroupCurrent != 20971520 || s.VMs[0].CgroupAnon != 10485760 || s.MemAvailableKiB != 4096000 {
		t.Fatalf("%+v", s)
	}
	if s.KSM["pages_sharing"] != 1500 || s.KSM["run"] != 1 || s.KSM["ksmd_cpu_ms"] != 380 {
		t.Fatal(s.KSM)
	}
	if out := summary(s); !strings.Contains(out, "1 VMs") || !strings.Contains(out, "pss 6.0 MiB") || !strings.Contains(out, "sharing=1500") {
		t.Fatal(out)
	}
}
