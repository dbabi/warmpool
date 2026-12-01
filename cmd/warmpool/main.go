// Command warmpool is the client tool for warmpoold: benchmarks and the
// isolation check.
//
//	warmpool bench -mode warm|restore|cold -n 100 -out results/x
//	warmpool isolation -n 8 -out results/isolation
//	warmpool summarize -out x.json chunk1.csv chunk2.csv ...
package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/dbabi/warmpool/internal/client"
	"github.com/dbabi/warmpool/internal/service"
	"github.com/dbabi/warmpool/internal/stats"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: warmpool bench|burst|isolation|egress-bench|summarize|memprobe [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "bench":
		err = bench(os.Args[2:])
	case "isolation":
		err = isolation(os.Args[2:])
	case "summarize":
		err = summarize(os.Args[2:])
	case "memprobe":
		err = memprobe(os.Args[2:])
	case "burst":
		err = burst(os.Args[2:])
	case "egress-probe": // hidden: the guest side of isolation -egress and egress-bench
		err = egressProbe(os.Args[2:])
	case "egress-bench":
		err = egressBench(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "warmpool:", err)
		os.Exit(1)
	}
}

type sample struct {
	Iter     int
	Source   service.Source
	Create   time.Duration // POST /v1/sessions round trip
	Exec     time.Duration // first exec round trip
	Ready    time.Duration // Create+Exec: request to first exec result
	Destroy  time.Duration
	ServerNS time.Duration // server-side create time
	Phases   []service.Phase
	Uffd     map[string]any // uffd counters after the first exec
}

func bench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	addr := fs.String("addr", "/run/warmpool/warmpool.sock", "warmpoold socket or host:port")
	mode := fs.String("mode", "warm", "warm (pool hit), restore (snapshot on demand) or cold (kernel boot)")
	n := fs.Int("n", 100, "iterations")
	warmup := fs.Int("warmup", 3, "iterations to discard first")
	out := fs.String("out", "", "output path prefix (writes .csv and .json)")
	tmpl := fs.String("template", "", "template (default: daemon default)")
	_ = fs.Parse(args)

	c := client.New(*addr)
	ctx := context.Background()
	apiMode := service.ModeAuto
	switch *mode {
	case "warm":
	case "restore":
		apiMode = service.ModeRestore
	case "cold":
		apiMode = service.ModeCold
	default:
		return fmt.Errorf("bad -mode %q", *mode)
	}
	var samples []sample
	for i := 0; i < *n+*warmup; i++ {
		if *mode == "warm" {
			// Measure a pool hit, not a refill race.
			wctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			err := c.WaitPoolFull(wctx)
			cancel()
			if err != nil {
				return fmt.Errorf("wait for pool: %w", err)
			}
		}
		t0 := time.Now()
		sess, err := c.Create(ctx, *tmpl, apiMode)
		if err != nil {
			return fmt.Errorf("iteration %d create: %w", i, err)
		}
		t1 := time.Now()
		res, err := c.Exec(ctx, sess.ID, service.ExecRequest{Argv: []string{"true"}})
		t2 := time.Now()
		if err != nil || res.ExitCode != 0 {
			_ = c.Destroy(ctx, sess.ID)
			return fmt.Errorf("iteration %d exec: %v %+v", i, err, res)
		}
		var uf map[string]any
		if after, err := c.Get(ctx, sess.ID); err == nil {
			uf, _ = after.Machine.Uffd.(map[string]any)
		}
		t2b := time.Now()
		if err := c.Destroy(ctx, sess.ID); err != nil {
			return fmt.Errorf("iteration %d destroy: %w", i, err)
		}
		t3 := time.Now()
		if *mode == "warm" && sess.Source != service.SourceWarm {
			return fmt.Errorf("iteration %d: wanted a pool hit, got %s", i, sess.Source)
		}
		if i < *warmup {
			continue
		}
		samples = append(samples, sample{Iter: i - *warmup, Source: sess.Source, Create: t1.Sub(t0), Exec: t2.Sub(t1),
			Ready: t2.Sub(t0), Destroy: t3.Sub(t2b), ServerNS: sess.CreateNS, Phases: sess.Machine.Phases, Uffd: uf})
	}
	sum := map[string]stats.Summary{
		"ready_to_first_exec": stats.Summarize(pick(samples, func(s sample) time.Duration { return s.Ready })),
		"create":              stats.Summarize(pick(samples, func(s sample) time.Duration { return s.Create })),
		"first_exec":          stats.Summarize(pick(samples, func(s sample) time.Duration { return s.Exec })),
		"destroy":             stats.Summarize(pick(samples, func(s sample) time.Duration { return s.Destroy })),
	}
	phaseNames := []string{}
	byPhase := map[string][]time.Duration{}
	for _, s := range samples {
		for _, p := range s.Phases {
			if _, ok := byPhase[p.Name]; !ok {
				phaseNames = append(phaseNames, p.Name)
			}
			byPhase[p.Name] = append(byPhase[p.Name], p.Dur)
		}
	}
	for _, name := range phaseNames {
		sum["phase_"+name] = stats.Summarize(byPhase[name])
	}
	b, _ := json.MarshalIndent(map[string]any{"mode": *mode, "n": len(samples), "summary": sum}, "", "  ")
	fmt.Println(string(b))
	if *out == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(*out+".json", append(b, '\n'), 0o644); err != nil {
		return err
	}
	f, err := os.Create(*out + ".csv")
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	header := []string{"iter", "source", "create_ms", "first_exec_ms", "ready_to_first_exec_ms", "destroy_ms", "server_create_ms"}
	for _, p := range phaseNames {
		header = append(header, "phase_"+p+"_ms")
	}
	uffdCols := []string{"faults", "pages_copied", "pages_zero", "pages_prefetched", "eexist"}
	for _, u := range uffdCols {
		header = append(header, "uffd_"+u)
	}
	_ = w.Write(header)
	for _, s := range samples {
		row := []string{strconv.Itoa(s.Iter), string(s.Source), ms(s.Create), ms(s.Exec), ms(s.Ready), ms(s.Destroy), ms(s.ServerNS)}
		got := map[string]time.Duration{}
		for _, p := range s.Phases {
			got[p.Name] = p.Dur
		}
		for _, p := range phaseNames {
			row = append(row, ms(got[p]))
		}
		for _, u := range uffdCols {
			v := ""
			if f, ok := s.Uffd[u].(float64); ok {
				v = strconv.FormatFloat(f, 'f', 0, 64)
			}
			row = append(row, v)
		}
		_ = w.Write(row)
	}
	w.Flush()
	return w.Error()
}

func pick(ss []sample, f func(sample) time.Duration) []time.Duration {
	out := make([]time.Duration, len(ss))
	for i, s := range ss {
		out[i] = f(s)
	}
	return out
}

func ms(d time.Duration) string { return strconv.FormatFloat(float64(d)/1e6, 'f', 3, 64) }
