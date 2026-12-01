package main

// warmpool egress-bench: the measurements of docs/design/egress.md, 10.2 to
// 10.6, against warmpoold -egress-gateway and the gateway of
// scripts/gateway.sh. Run as root on the warmpoold host, as isolation is.
// The stand-ins and the guest's probe are isolation -egress's (standin.go,
// probe.go); a baseline on the host runs the same probe code against a
// session's own socket. Each part writes PREFIX.json, with every sample,
// and prints its summary.
//
//	warmpool egress-bench -part first-use  -n 100 -out PREFIX
//	warmpool egress-bench -part throughput -sessions 1,4,8 -bytes 1073741824 -limit 60s -out PREFIX
//	warmpool egress-bench -part calls      -n 1000 -every 35ms -out PREFIX
//	warmpool egress-bench -part idle       -tunnels 0,100,500 -out PREFIX
//	warmpool egress-bench -part snapshot   -n 5 -out PREFIX

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dbabi/warmpool/internal/client"
	"github.com/dbabi/warmpool/internal/service"
	"github.com/dbabi/warmpool/internal/stats"
)

// ncCall is a session's first model call: HTTP by hand through nc, so the
// guest needs nothing but busybox (no PUT between Create and the call).
const ncCall = `b='` + modelCall + `'; printf 'POST /anthropic/v1/messages HTTP/1.1\r\nHost: 172.16.0.1\r\nX-Api-Key: %s\r\n` +
	`Content-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s' "$ANTHROPIC_API_KEY" ${#b} "$b" | nc 172.16.0.1 18152`

func egressBench(args []string) error {
	fs := flag.NewFlagSet("egress-bench", flag.ExitOnError)
	part := fs.String("part", "", "first-use, throughput, calls, idle or snapshot")
	addr := fs.String("addr", "/run/warmpool/warmpool.sock", "warmpoold socket")
	gwDir := fs.String("gateway", "/run/warmpool-gw", "the gateway's dir (admin.sock, s/)")
	upKey := fs.String("upstream-key", "/etc/warmpool-gw/anthropic.key", "the fake key the gateway sends the vendor stand-in")
	stateDir := fs.String("state", "/srv/warmpool/state", "warmpoold state dir (snapshot removes the templates it saves)")
	n := fs.Int("n", 100, "first-use: sessions; calls: model calls; snapshot: snapshots")
	ks := fs.String("sessions", "1,4,8", "throughput: how many sessions download at once, in turn")
	size := fs.Int64("bytes", 1<<30, "throughput: bytes each session downloads")
	limit := fs.Duration("limit", 60*time.Second, "throughput: the longest a download may take; it then counts what came")
	every := fs.Duration("every", 35*time.Millisecond, "calls: one call per this, so the relay's 32 new connections a second never wait")
	steps := fs.String("tunnels", "0,100,500", "idle: idle tunnels in all, across 8 sessions, in turn")
	out := fs.String("out", "", "output path prefix (writes .json)")
	_ = fs.Parse(args)
	e, err := startEgress(egressOpts{addr: *addr, gateway: *gwDir, upKey: *upKey, state: *stateDir})
	if err != nil {
		return err
	}
	defer e.close()
	c := client.New(*addr)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	var res any
	switch *part {
	case "first-use":
		res, err = e.firstUse(ctx, c, *n)
	case "throughput":
		var k []int
		if k, err = ints(*ks); err == nil {
			res, err = e.throughput(ctx, c, k, *size, *limit)
		}
	case "calls":
		res, err = e.callsBench(ctx, c, *n, *every)
	case "idle":
		var t []int
		if t, err = ints(*steps); err == nil {
			res, err = e.idle(ctx, c, t)
		}
	case "snapshot":
		res, err = e.snapshotStall(ctx, c, *n)
	default:
		return fmt.Errorf("-part %q: want first-use, throughput, calls, idle or snapshot", *part)
	}
	if res != nil {
		b, _ := json.MarshalIndent(res, "", "  ")
		if *out != "" {
			werr := os.MkdirAll(filepath.Dir(*out), 0o755)
			if werr == nil {
				werr = os.WriteFile(*out+".json", []byte(redact(string(b))+"\n"), 0o644)
			}
			err = errors.Join(err, werr)
		}
		fmt.Print(summaryOf(res))
	}
	return err
}

func ints(s string) ([]int, error) {
	var out []int
	for _, f := range strings.Split(s, ",") {
		v, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || v < 0 {
			return nil, fmt.Errorf("%q: want numbers 0 or more, split by commas", s)
		}
		out = append(out, v)
	}
	return out, nil
}

// sessionsFor starts k sessions, with the probe, the CA and their keys.
// done destroys them.
func (e *egressRun) sessionsFor(ctx context.Context, c *client.Client, k int) (ss []*service.Session, done func(), err error) {
	ss, err = createAll(ctx, c, k)
	if err != nil {
		return nil, nil, err
	}
	done = func() {
		for _, s := range ss {
			_ = c.Destroy(context.Background(), s.ID)
		}
	}
	if err := e.setup(ctx, c, k, eachOf(ss, 2)); err != nil {
		done()
		return nil, nil, err
	}
	return ss, done, nil
}

// hostProber is the probe's code on the host, straight to session i's own
// sockets: the gateway with no guest, tap or relay in the way. warmpoold
// dials those sockets as root too, and root is in relay_uids.
func (e *egressRun) hostProber(s *service.Session, key string, timeout time.Duration) *prober {
	dir := filepath.Join(e.o.gateway, sessDir, "wp-"+s.ID)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(e.reg.CA)
	gw := filepath.Join(dir, "gw.sock")
	return &prober{proxy: "unix:" + filepath.Join(dir, "proxy.sock"), proxyKey: key, apiKey: key, roots: roots, timeout: timeout,
		api: &url.URL{Scheme: "http", Host: "gw", Path: "/anthropic"},
		hc: &http.Client{Timeout: timeout, Transport: &http.Transport{DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", gw)
			}}}}
}

// msOf is a duration in milliseconds, to 3 places.
func msOf(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// firstUseResult is 10.2: the time from Create to a session's first model
// call through the relay, and the relay's waits for the gateway's ack.
type firstUseResult struct {
	Part       string                   `json:"part"`
	Samples    []firstUseSample         `json:"samples"`
	Summary    map[string]stats.Summary `json:"summary"`
	OK         int                      `json:"ok"`
	Warm       int                      `json:"warm"`
	ReadyWaits int64                    `json:"ready_waits"`       // first connections that came before the ack
	WaitMaxMs  float64                  `json:"ready_wait_max_ms"` // the longest of those waits since warmpoold started
	Vendor     vendorSeen               `json:"vendor"`
}

type firstUseSample struct {
	Source   string  `json:"source"`
	CreateMs float64 `json:"create_ms"`
	CallMs   float64 `json:"call_ms"`  // the exec that makes the call, end to end
	TotalMs  float64 `json:"total_ms"` // Create's request to the call's answer
	OK       bool    `json:"ok"`
}

func summarizeMs(v []float64) stats.Summary {
	ds := make([]time.Duration, len(v))
	for i, x := range v {
		ds[i] = time.Duration(x * float64(time.Millisecond))
	}
	return stats.Summarize(ds)
}

func (e *egressRun) firstUse(ctx context.Context, c *client.Client, n int) (*firstUseResult, error) {
	st0, err := c.Stats(ctx)
	if err != nil || st0.Egress == nil {
		return nil, fmt.Errorf("no egress block in /v1/stats (%v): run warmpoold with -egress-gateway", err)
	}
	r := &firstUseResult{Part: "first-use", Summary: map[string]stats.Summary{}}
	var create, call, total []float64
	for range n {
		wctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err := c.WaitPoolFull(wctx) // a pool hit, as a client's first session would get
		cancel()
		if err != nil {
			return r, fmt.Errorf("wait for the pool: %w", err)
		}
		t0 := time.Now()
		s, err := c.Create(ctx, "", service.ModeAuto)
		if err != nil {
			return r, err
		}
		t1 := time.Now()
		x, err := c.Exec(ctx, s.ID, service.ExecRequest{Argv: []string{"sh", "-c", ncCall}, TimeoutMS: 30000})
		t2 := time.Now()
		_ = c.Destroy(ctx, s.ID)
		ok := err == nil && strings.HasPrefix(x.Stdout, "HTTP/1.1 200") && strings.Contains(x.Stdout, vendorText)
		r.Samples = append(r.Samples, firstUseSample{string(s.Source), msOf(t1.Sub(t0)), msOf(t2.Sub(t1)), msOf(t2.Sub(t0)), ok})
		create, call, total = append(create, msOf(t1.Sub(t0))), append(call, msOf(t2.Sub(t1))), append(total, msOf(t2.Sub(t0)))
		if ok {
			r.OK++
		}
		if s.Source == service.SourceWarm {
			r.Warm++
		}
	}
	st1, err := c.Stats(ctx)
	if err != nil || st1.Egress == nil {
		return r, fmt.Errorf("stats after: %v", err)
	}
	r.ReadyWaits = st1.Egress.Relay.ReadyWaits - st0.Egress.Relay.ReadyWaits
	r.WaitMaxMs = msOf(st1.Egress.Relay.ReadyWaitMax)
	r.Summary["create"], r.Summary["call"], r.Summary["total"] = summarizeMs(create), summarizeMs(call), summarizeMs(total)
	r.Vendor = e.ven.Seen()
	return r, nil
}

// throughputRun is one row of 10.3: k sessions downloading at once, on one
// path, and the CPU it cost each process, per GiB that came.
type throughputRun struct {
	Path     string             `json:"path"` // "guest": through the tap, the relay and the gateway; "host": the gateway alone
	Sessions int                `json:"sessions"`
	Bytes    int64              `json:"bytes"`         // all sessions together
	Secs     float64            `json:"secs"`          // the slowest download
	MBps     float64            `json:"mb_per_s"`      // Bytes / Secs, in 10^6 bytes
	Each     []float64          `json:"each_mb_per_s"` // each download's own
	CPU      map[string]float64 `json:"cpu_s_per_gib"`
	Errors   []string           `json:"errors,omitempty"`
}

type throughputResult struct {
	Part  string          `json:"part"`
	Bytes int64           `json:"bytes_each"`
	Limit string          `json:"limit"`
	Runs  []throughputRun `json:"runs"`
}

func (e *egressRun) throughput(ctx context.Context, c *client.Client, ks []int, size int64, limit time.Duration) (*throughputResult, error) {
	most := slices.Max(ks)
	ss, done, err := e.sessionsFor(ctx, c, most)
	if err != nil {
		return nil, err
	}
	defer done()
	wp, err1 := peerPid(e.o.addr)
	gw, err2 := peerPid(filepath.Join(e.o.gateway, "admin.sock"))
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	e.execMS = int((limit + time.Minute).Milliseconds())
	src := fmt.Sprintf("https://%s:18153/bytes?n=%d", registryHost, size)
	r := &throughputResult{Part: "throughput", Bytes: size, Limit: limit.String()}
	for _, k := range ks {
		procs := map[string][]int{"warmpoold": {wp}, "gateway": {gw}, "bench": {os.Getpid()}}
		for _, s := range ss[:k] {
			procs["firecracker"] = append(procs["firecracker"], s.Machine.Pid)
		}
		for _, path := range []string{"guest", "host"} {
			run := throughputRun{Path: path, Sessions: k}
			got := make([]probeResult, k)
			cpu0 := cpuOf(procs)
			var wg sync.WaitGroup
			for i, s := range ss[:k] {
				wg.Go(func() {
					if path == "host" {
						got[i] = e.hostProber(s, e.keys[i], limit).download(src)
						return
					}
					rs, err := e.probeIn(ctx, c, s.ID, nil, "-timeout", limit.String(), "download:"+src)
					if err != nil {
						got[i] = probeResult{Err: err.Error()}
					} else {
						got[i] = rs[0]
					}
				})
			}
			wg.Wait()
			run.CPU = perGiB(cpu0, cpuOf(procs), got)
			for _, g := range got {
				run.Bytes += g.Bytes
				run.Secs = max(run.Secs, float64(g.Ms)/1000)
				run.Each = append(run.Each, mbps(g.Bytes, g.Ms))
				if g.Err != "" || g.Status != http.StatusOK {
					run.Errors = append(run.Errors, fmt.Sprintf("status %d: %s", g.Status, clip(g.Err)))
				}
			}
			if run.Secs > 0 {
				run.MBps = float64(run.Bytes) / run.Secs / 1e6
			}
			r.Runs = append(r.Runs, run)
		}
	}
	return r, nil
}

func mbps(bytes, millis int64) float64 {
	if millis <= 0 {
		return 0
	}
	return float64(bytes) / (float64(millis) / 1000) / 1e6
}

// cpuOf is each group's CPU seconds so far: utime and stime of its pids.
func cpuOf(procs map[string][]int) map[string]float64 {
	out := map[string]float64{}
	for name, pids := range procs {
		for _, pid := range pids {
			b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if err != nil {
				continue
			}
			if secs, err := cpuSecs(string(b)); err == nil {
				out[name] += secs
			}
		}
	}
	return out
}

// cpuSecs reads utime and stime from a /proc/<pid>/stat line, in seconds.
// Its comm field may hold spaces and parentheses, so fields count from the
// last ")". Linux counts in USER_HZ, 100 on x86_64 and arm64.
func cpuSecs(stat string) (float64, error) {
	i := strings.LastIndexByte(stat, ')')
	f := strings.Fields(stat[i+1:])
	if i < 0 || len(f) < 13 {
		return 0, fmt.Errorf("bad /proc stat line %q", clip(stat))
	}
	u, err1 := strconv.ParseFloat(f[11], 64)
	s, err2 := strconv.ParseFloat(f[12], 64)
	if err := errors.Join(err1, err2); err != nil {
		return 0, err
	}
	return (u + s) / 100, nil
}

// perGiB is each group's CPU seconds between a and b, per GiB downloaded.
func perGiB(a, b map[string]float64, got []probeResult) map[string]float64 {
	var bytes int64
	for _, g := range got {
		bytes += g.Bytes
	}
	out := map[string]float64{}
	if bytes == 0 {
		return out
	}
	for name := range b {
		out[name] = (b[name] - a[name]) / (float64(bytes) / (1 << 30))
	}
	return out
}

// callsResult is 10.4: small model calls from the guest, through the tap
// and the relay, against the same calls from the host to the session's
// gw.sock, at the same pace.
type callsResult struct {
	Part    string                   `json:"part"`
	Every   string                   `json:"every"`
	Guest   []int64                  `json:"guest_us"`
	Host    []int64                  `json:"host_us"`
	Counts  map[string]int           `json:"guest_counts"`
	HostOK  map[string]int           `json:"host_counts"`
	Summary map[string]stats.Summary `json:"summary"`
}

func (e *egressRun) callsBench(ctx context.Context, c *client.Client, n int, every time.Duration) (*callsResult, error) {
	ss, done, err := e.sessionsFor(ctx, c, 1)
	if err != nil {
		return nil, err
	}
	defer done()
	e.execMS = int((time.Duration(n)*every + time.Minute).Milliseconds())
	rs, err := e.probeIn(ctx, c, ss[0].ID, nil, fmt.Sprintf("calls:%d:%s", n, every))
	if err != nil {
		return nil, err
	}
	host := e.hostProber(ss[0], e.keys[0], 10*time.Second).calls("calls", n, every)
	r := &callsResult{Part: "calls", Every: every.String(), Guest: rs[0].Lat, Host: host.Lat, Counts: rs[0].Counts,
		HostOK: host.Counts, Summary: map[string]stats.Summary{"guest": usSummary(rs[0].Lat), "host": usSummary(host.Lat)}}
	return r, nil
}

func usSummary(us []int64) stats.Summary {
	ds := make([]time.Duration, len(us))
	for i, v := range us {
		ds[i] = time.Duration(v) * time.Microsecond
	}
	return stats.Summarize(ds)
}

// idleRow is 10.5: the RSS of warmpoold and the gateway with this many idle
// tunnels open, across 8 sessions.
type idleRow struct {
	Tunnels   int   `json:"tunnels"`    // open, as the probes reported
	RelayOpen int   `json:"relay_open"` // relayed connections, as /v1/stats reports
	Warmpoold int64 `json:"warmpoold_rss_kib"`
	Gateway   int64 `json:"gateway_rss_kib"`
}

type idleResult struct {
	Part     string    `json:"part"`
	Sessions int       `json:"sessions"`
	Rows     []idleRow `json:"rows"`
}

func (e *egressRun) idle(ctx context.Context, c *client.Client, steps []int) (*idleResult, error) {
	const k = 8 // 500 tunnels is 63 a session: under the relay's and the gateway's 64
	ss, done, err := e.sessionsFor(ctx, c, k)
	if err != nil {
		return nil, err
	}
	defer done()
	wp, err1 := peerPid(e.o.addr)
	gw, err2 := peerPid(filepath.Join(e.o.gateway, "admin.sock"))
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	r := &idleResult{Part: "idle", Sessions: k}
	held := make([]int, k)
	open := 0
	for j, total := range steps {
		add := spread(total, held)
		_, err := eachOf(ss, k)(func(i int, s *service.Session) (string, error) {
			if add[i] == 0 {
				return "", nil
			}
			dir := fmt.Sprintf("/tmp/warmpool-tunnels-%d", j)
			rs, err := sh(ctx, c, s.ID, bgScript(dir, fmt.Sprintf("tunnels:%d:%s", add[i], dir)))
			if err != nil {
				return "", err
			}
			if got := rs[0].Counts["open"]; got != add[i] {
				return "", fmt.Errorf("%d of %d tunnels open: %s", got, add[i], clip(rs[0].Err))
			}
			return "", nil
		})
		if err != nil {
			return r, err
		}
		for i := range held {
			held[i] += add[i]
		}
		open = total
		time.Sleep(time.Second) // for the copies' buffers to settle
		st, err := c.Stats(ctx)
		if err != nil || st.Egress == nil {
			return r, fmt.Errorf("stats: %v", err)
		}
		r.Rows = append(r.Rows, idleRow{Tunnels: open, RelayOpen: st.Egress.Relay.Open, Warmpoold: rssKiB(wp), Gateway: rssKiB(gw)})
	}
	return r, nil
}

// spread is how many tunnels each session adds so that total are open, as
// evenly as the ones already held allow.
func spread(total int, held []int) []int {
	add := make([]int, len(held))
	have := 0
	for _, h := range held {
		have += h
	}
	for i := 0; have < total; i = (i + 1) % len(held) {
		if held[i]+add[i] <= (total-1)/len(held) {
			add[i]++
			have++
		}
	}
	return add
}

func rssKiB(pid int) int64 {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return -1
	}
	return vmRSS(string(b))
}

// vmRSS is VmRSS from a /proc/<pid>/status, in KiB.
func vmRSS(status string) int64 {
	for _, l := range strings.Split(status, "\n") {
		if v, ok := strings.CutPrefix(l, "VmRSS:"); ok {
			f := strings.Fields(v)
			if len(f) > 0 {
				n, _ := strconv.ParseInt(f[0], 10, 64)
				return n
			}
		}
	}
	return -1
}

// stallRow is 10.6: one snapshot of a session whose guest reads a slow
// stream through a tunnel. The ticker's gap is the pause as the guest saw
// it, and the stream's gap is the tunnel's stall.
type stallRow struct {
	Snapshot   bool    `json:"snapshot"` // false: the control, with no snapshot
	SnapshotMs float64 `json:"snapshot_ms,omitempty"`
	TickMs     float64 `json:"tick_gap_ms"`
	GapMs      float64 `json:"stream_gap_ms"`
	Bytes      int64   `json:"bytes"`
	Err        string  `json:"err,omitempty"`
}

type stallResult struct {
	Part string     `json:"part"`
	Rows []stallRow `json:"rows"`
}

func (e *egressRun) snapshotStall(ctx context.Context, c *client.Client, n int) (*stallResult, error) {
	ss, done, err := e.sessionsFor(ctx, c, 1)
	if err != nil {
		return nil, err
	}
	defer done()
	id := ss[0].ID
	r := &stallResult{Part: "snapshot"}
	for i := 0; i <= n; i++ { // round 0 is the control
		dir := fmt.Sprintf("/tmp/warmpool-stall-%d", i)
		// In the background, so no exec is in flight when the snapshot pauses the VM.
		start := fmt.Sprintf("mkdir -p %[1]s && (setsid sh -c '%[2]s egress-probe -ca %[3]s stall:12s > %[1]s/out.tmp 2>&1; mv %[1]s/out.tmp %[1]s/out' "+
			"< /dev/null > /dev/null 2>&1 &)", dir, probePath, caPath)
		if _, err := c.Sh(ctx, id, start); err != nil {
			return r, err
		}
		time.Sleep(3 * time.Second)
		row := stallRow{Snapshot: i > 0}
		if row.Snapshot {
			name := "warmpool-stall-" + token()
			t0 := time.Now()
			err := c.Snapshot(ctx, id, name)
			row.SnapshotMs = msOf(time.Since(t0))
			// warmpoold has no API to delete a template; this one is the bench's own.
			os.RemoveAll(filepath.Join(e.o.state, "templates", name))
			if err != nil {
				return r, fmt.Errorf("snapshot: %w", err)
			}
		}
		rs, err := sh(ctx, c, id, fmt.Sprintf("i=0; while [ ! -s %[1]s/out ] && [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done; cat %[1]s/out", dir))
		if err != nil {
			return r, err
		}
		row.TickMs, row.GapMs, row.Bytes, row.Err = rs[0].Tick, rs[0].Gap, rs[0].Bytes, clip(rs[0].Err)
		r.Rows = append(r.Rows, row)
	}
	return r, nil
}

// summaryOf is a part's result in a few lines.
func summaryOf(res any) string {
	var b strings.Builder
	switch r := res.(type) {
	case *firstUseResult:
		t := r.Summary["total"]
		fmt.Fprintf(&b, "first use: %d sessions (%d warm), %d calls answered 200; Create to the first call's answer p50 %.1f ms, p90 %.1f, p99 %.1f "+
			"(create p50 %.1f, call p50 %.1f); ready waits %d, longest %.2f ms\n", len(r.Samples), r.Warm, r.OK, t.P50, t.P90, t.P99,
			r.Summary["create"].P50, r.Summary["call"].P50, r.ReadyWaits, r.WaitMaxMs)
	case *throughputResult:
		for _, x := range r.Runs {
			fmt.Fprintf(&b, "throughput: %s, %d sessions: %.1f MB/s (%d bytes in %.1f s); CPU s per GiB: %s%s\n", x.Path, x.Sessions, x.MBps,
				x.Bytes, x.Secs, cpuString(x.CPU), errString(x.Errors))
		}
	case *callsResult:
		g, h := r.Summary["guest"], r.Summary["host"]
		fmt.Fprintf(&b, "calls: guest %d, p50 %.3f ms, p90 %.3f, p99 %.3f; host %d, p50 %.3f ms, p90 %.3f, p99 %.3f; p50 added %.3f ms\n",
			g.N, g.P50, g.P90, g.P99, h.N, h.P50, h.P90, h.P99, g.P50-h.P50)
	case *idleResult:
		for _, x := range r.Rows {
			fmt.Fprintf(&b, "idle: %d tunnels (relay %d): warmpoold %d KiB, gateway %d KiB\n", x.Tunnels, x.RelayOpen, x.Warmpoold, x.Gateway)
		}
	case *stallResult:
		for _, x := range r.Rows {
			fmt.Fprintf(&b, "snapshot %t: call %.0f ms, the guest's ticker gap %.0f ms, the stream's gap %.0f ms, %d bytes%s\n", x.Snapshot,
				x.SnapshotMs, x.TickMs, x.GapMs, x.Bytes, errString([]string{x.Err}))
		}
	}
	return b.String()
}

func cpuString(m map[string]float64) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		parts = append(parts, fmt.Sprintf("%s %.2f", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

func errString(errs []string) string {
	var e []string
	for _, s := range errs {
		if s != "" {
			e = append(e, s)
		}
	}
	if len(e) == 0 {
		return ""
	}
	return "; errors: " + strings.Join(e, "; ")
}
