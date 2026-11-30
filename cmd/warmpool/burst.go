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
	"strings"
	"sync"
	"time"

	"github.com/dbabi/warmpool/internal/client"
	"github.com/dbabi/warmpool/internal/service"
	"github.com/dbabi/warmpool/internal/stats"
)

// burstSample is one create of a burst.
type burstSample struct {
	Round    int
	Template string
	Source   service.Source
	Ready    time.Duration // create plus first exec
	Err      string
}

// burst runs rounds of concurrent creates spread over templates, holds a
// round's sessions until the whole round is up, then destroys them and
// waits gap before the next round (#8). It reports hits, misses, errors and
// ready-to-first-exec per template.
func burst(args []string) error {
	fs := flag.NewFlagSet("burst", flag.ExitOnError)
	addr := fs.String("addr", "/run/warmpool/warmpool.sock", "warmpoold socket or host:port")
	tmpls := fs.String("templates", "", "comma-separated templates; the creates of a round take turns over them")
	size := fs.Int("size", 8, "concurrent creates per round")
	rounds := fs.Int("rounds", 10, "rounds")
	gap := fs.Duration("gap", 5*time.Second, "pause between rounds")
	out := fs.String("out", "", "output path prefix (writes .csv and .json)")
	_ = fs.Parse(args)
	names := strings.Split(*tmpls, ",")
	if *tmpls == "" || *size < 1 || *rounds < 1 {
		return fmt.Errorf("burst: want -templates a,b and positive -size and -rounds")
	}
	c := client.New(*addr)
	ctx := context.Background()
	var samples []burstSample
	for r := range *rounds {
		if r > 0 {
			time.Sleep(*gap)
		}
		round := make([]burstSample, *size)
		ids := make([]string, *size)
		var wg sync.WaitGroup
		for i := range *size {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := burstSample{Round: r, Template: names[i%len(names)]}
				t0 := time.Now()
				sess, err := c.Create(ctx, s.Template, service.ModeAuto)
				if err == nil {
					ids[i] = sess.ID
					s.Source = sess.Source
					var res *service.ExecResult
					if res, err = c.Exec(ctx, sess.ID, service.ExecRequest{Argv: []string{"true"}}); err == nil && res.ExitCode != 0 {
						err = fmt.Errorf("exit %d", res.ExitCode)
					}
				}
				s.Ready = time.Since(t0)
				if err != nil {
					s.Err = err.Error()
				}
				round[i] = s
			}()
		}
		wg.Wait()
		for _, id := range ids {
			if id != "" {
				_ = c.Destroy(ctx, id)
			}
		}
		samples = append(samples, round...)
	}
	sum := summarizeBurst(samples)
	b, _ := json.MarshalIndent(map[string]any{"templates": names, "size": *size, "rounds": *rounds, "gap": gap.String(), "summary": sum}, "", "  ")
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
	_ = w.Write([]string{"round", "template", "source", "ready_to_first_exec_ms", "error"})
	for _, s := range samples {
		_ = w.Write([]string{strconv.Itoa(s.Round), s.Template, string(s.Source), ms(s.Ready), s.Err})
	}
	w.Flush()
	return w.Error()
}

// burstSummary is one template's result.
type burstSummary struct {
	N      int           `json:"n"`
	Hits   int           `json:"hits"`
	Misses int           `json:"misses"`
	Errors int           `json:"errors"`
	Ready  stats.Summary `json:"ready_to_first_exec"`      // creates that worked
	Hit    stats.Summary `json:"ready_to_first_exec_hit"`  // pool hits
	Miss   stats.Summary `json:"ready_to_first_exec_miss"` // on-demand restores
}

func summarizeBurst(samples []burstSample) map[string]burstSummary {
	by := map[string][]burstSample{}
	for _, s := range samples {
		by[s.Template] = append(by[s.Template], s)
	}
	out := map[string]burstSummary{}
	for name, ss := range by {
		var sum burstSummary
		var all, hit, miss []time.Duration
		for _, s := range ss {
			sum.N++
			switch {
			case s.Err != "":
				sum.Errors++
				continue
			case s.Source == service.SourceWarm:
				sum.Hits++
				hit = append(hit, s.Ready)
			default:
				sum.Misses++
				miss = append(miss, s.Ready)
			}
			all = append(all, s.Ready)
		}
		sum.Ready, sum.Hit, sum.Miss = stats.Summarize(all), stats.Summarize(hit), stats.Summarize(miss)
		out[name] = sum
	}
	return out
}
