package main

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/dbabi/warmpool/internal/stats"
)

// summarize merges bench CSV files (chunks of one configuration) and
// prints p50/p90/p99 for every *_ms column.
func summarize(args []string) error {
	fs := flag.NewFlagSet("summarize", flag.ExitOnError)
	out := fs.String("out", "", "write the summary JSON here")
	_ = fs.Parse(args)
	cols, n, err := readColumns(fs.Args())
	if err != nil {
		return err
	}
	sum := map[string]stats.Summary{}
	for name, vals := range cols {
		ds := make([]time.Duration, len(vals))
		for i, v := range vals {
			ds[i] = time.Duration(v * float64(time.Millisecond))
		}
		sum[name] = stats.Summarize(ds)
	}
	b, _ := json.MarshalIndent(map[string]any{"files": fs.Args(), "n": n, "summary": sum}, "", "  ")
	fmt.Println(string(b))
	if *out != "" {
		return os.WriteFile(*out, append(b, '\n'), 0o644)
	}
	return nil
}

// readColumns reads the numeric *_ms columns of bench CSVs. All files must
// share a header.
func readColumns(paths []string) (map[string][]float64, int, error) {
	if len(paths) == 0 {
		return nil, 0, fmt.Errorf("no CSV files")
	}
	cols := map[string][]float64{}
	var header []string
	rows := 0
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return nil, 0, err
		}
		recs, err := csv.NewReader(f).ReadAll()
		f.Close()
		if err != nil {
			return nil, 0, fmt.Errorf("%s: %w", p, err)
		}
		if len(recs) == 0 {
			continue
		}
		if header == nil {
			header = recs[0]
		} else if fmt.Sprint(header) != fmt.Sprint(recs[0]) {
			return nil, 0, fmt.Errorf("%s: header differs from %s", p, paths[0])
		}
		for _, r := range recs[1:] {
			rows++
			for i, name := range header {
				if len(name) < 3 || name[len(name)-3:] != "_ms" || i >= len(r) {
					continue
				}
				v, err := strconv.ParseFloat(r[i], 64)
				if err != nil {
					return nil, 0, fmt.Errorf("%s: column %s: %w", p, name, err)
				}
				cols[name] = append(cols[name], v)
			}
		}
	}
	return cols, rows, nil
}
