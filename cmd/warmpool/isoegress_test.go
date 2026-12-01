package main

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/egress"
)

const tok = "0123456789abcdef"

// Canned probe lines, as egress-probe prints them against the real gateway.
var (
	lRegistry = probeResult{Probe: registryURL, Connect: 200, TLS: "ok", Status: 200, Body: tok}
	lOK       = probeResult{Probe: "api", Status: 200, Body: `{"content":[{"text":"` + vendorText + `"}]}`}
	lWrongAPI = probeResult{Probe: "api", Status: 403, Denial: "wrong_session", Type: "permission_error", Retry: "false"}
	lWrongPx  = probeResult{Probe: registryURL, Connect: 403, Denial: "wrong_session"}
	lReset    = probeResult{Probe: "hold", Err: "reset"}
)

func refused(url string, code string) probeResult {
	return probeResult{Probe: url, Connect: 403, Denial: code}
}

// proxyLines is one session's egress-proxy and egress-api lines that pass.
func proxyLines() []probeResult {
	return []probeResult{lRegistry, refused(proxyProbes[1].arg, "not_allowlisted"), refused(proxyProbes[2].arg, "not_allowlisted"),
		refused(proxyProbes[3].arg, "non_public"), refused(proxyProbes[4].arg, "llm_vendor"),
		{Probe: proxyProbes[5].arg, Connect: 200, TLS: "error", Inband: 403, Denial: "sni_mismatch"}, lOK}
}

func TestBrief(t *testing.T) {
	for want, r := range map[string]probeResult{
		"200 token":                     lRegistry,
		"200 ok":                        lOK,
		"403 wrong_session":             lWrongAPI,
		"403 sni_mismatch":              {Probe: registryURL, Connect: 200, TLS: "error", Inband: 403, Denial: "sni_mismatch"},
		"503 relay:gateway_unavailable": {Probe: registryURL, Connect: 503, Relay: "gateway_unavailable"},
		"502":                           {Probe: "api", Status: 502},
		"reset":                         lReset,
		"error: connection refused":     {Probe: "api", Err: "connection refused"},
		`200 body "other"`:              {Probe: registryURL, Connect: 200, TLS: "ok", Status: 200, Body: "other"},
		"error: [key] in an error":      {Probe: registryURL, Err: egress.Mint() + " in an error"},
	} {
		if got := brief(r, tok); got != want {
			t.Errorf("%+v: %q, want %q", r, got, want)
		}
	}
}

// The probe's own lines, against the fake gateway of probe_test.go, read
// as the checks read them.
func TestBriefOfProbeLines(t *testing.T) {
	f := newProbeFixture(t)
	rs := f.run(t, f.env, registryURL, "https://other.test:18153/token", "https://sni.test:18153/token", "api")
	got := strings.Join(briefs(rs, f.reg.Token), ", ")
	if want := "200 token, 403 not_allowlisted, 403 sni_mismatch, 200 ok"; got != want {
		t.Fatalf("%s, want %s", got, want)
	}
}

func TestEvalProxyAPI(t *testing.T) {
	ids := []string{"aaa", "bbb"}
	res := [][]probeResult{proxyLines(), proxyLines()}
	seen := vendorSeen{Requests: 2, UpstreamKey: 2}
	if ok, ev := evalProxy(ids, res, tok); !ok {
		t.Errorf("proxy: %s", ev)
	}
	if ok, ev := evalAPI(ids, res, tok, seen); !ok {
		t.Errorf("api: %s", ev)
	}
	bad := proxyLines()
	bad[3] = probeResult{Probe: proxyProbes[3].arg, Connect: 502, Denial: "resolve_failed"} // no /etc/hosts line
	if ok, ev := evalProxy(ids, [][]probeResult{proxyLines(), bad}, tok); ok || !strings.Contains(ev, "bbb: ") || !strings.Contains(ev, "502 resolve_failed") {
		t.Errorf("a wrong answer passed: %s", ev)
	}
	for _, s := range []vendorSeen{{2, 1, 0}, {2, 2, 1}, {3, 3, 0}} {
		if ok, _ := evalAPI(ids, res, tok, s); ok {
			t.Errorf("the stand-in saw %+v, and it passed", s)
		}
	}
	if ok, _ := evalProxy(ids, res[:1], tok); ok {
		t.Error("a session without lines passed")
	}
}

func identityPass() identityRun {
	ids := []string{"aaa", "bbb", "ccc"}
	r := identityRun{t: "ttt", held: []probeResult{lRegistry}, file: []probeResult{lWrongAPI, lWrongPx},
		own: []probeResult{lOK, lRegistry}, after: []probeResult{lReset, lWrongAPI, lWrongPx}, alerts: map[alertKey]int{}}
	for i := range ids {
		r.cross = append(r.cross, []probeResult{lWrongAPI, lWrongPx})
		for _, w := range []string{"gw.sock", "proxy.sock"} {
			r.alerts[alertKey{"wp-" + ids[i], "wp-" + ids[(i+1)%3], w}] = 1
			r.alerts[alertKey{"wp-ttt", "wp-aaa", w}] = 2
		}
	}
	return r
}

func TestEvalIdentity(t *testing.T) {
	ids := []string{"aaa", "bbb", "ccc"}
	if ok, ev := evalIdentity(ids, identityPass(), tok); !ok {
		t.Fatalf("%s", ev)
	}
	for name, spoil := range map[string]func(*identityRun){
		"another key served":       func(r *identityRun) { r.cross[1][0] = lOK },
		"an alert missing":         func(r *identityRun) { delete(r.alerts, alertKey{"wp-ccc", "wp-aaa", "proxy.sock"}) },
		"the held tunnel survived": func(r *identityRun) { r.after[0] = probeResult{Probe: "hold", Status: 200, Body: tok} },
		"the file's key served":    func(r *identityRun) { r.file[1] = lRegistry },
		"T's own key refused":      func(r *identityRun) { r.own[0] = lWrongAPI },
		"no alert for T":           func(r *identityRun) { delete(r.alerts, alertKey{"wp-ttt", "wp-aaa", "gw.sock"}) },
		"no T":                     func(r *identityRun) { r.t, r.file, r.own, r.after = "", nil, nil, nil },
		"an error":                 func(r *identityRun) { r.err = fmt.Errorf("snapshot of session 0: 500") },
	} {
		r := identityPass()
		spoil(&r)
		if ok, ev := evalIdentity(ids, r, tok); ok {
			t.Errorf("%s: passed: %s", name, ev)
		}
	}
}

func TestEvalFloods(t *testing.T) {
	flood := []probeResult{{Probe: "flood:5s", Counts: map[string]int{"idle held": 16, "get 503 relay:conns": 98, "connect 403": 112}}}
	call := []probeResult{{Probe: "api", Status: 200, Body: vendorText, Ms: 12}}
	good := floodSeen{audit: 6000, haveLog: true, daemonLog: 120, refusals: 17, suppressed: 6}
	if ok, ev := evalFloods(flood, call, tok, good); !ok {
		t.Fatalf("%s", ev)
	}
	slow := []probeResult{{Probe: "api", Status: 200, Body: vendorText, Ms: 1200}}
	noCap := []probeResult{{Probe: "flood:5s", Counts: map[string]int{"get 404": 110, "connect 403": 112}}}
	errs := []probeResult{{Probe: "flood:5s", Counts: map[string]int{"get err": 900, "connect err": 900}}}
	for name, c := range map[string]struct {
		flood, call []probeResult
		spoil       func(*floodSeen)
	}{
		"the audit log grew 65 KiB":            {flood, call, func(f *floodSeen) { f.audit = 65 << 10 }},
		"warmpoold logged 5 KiB":               {flood, call, func(f *floodSeen) { f.daemonLog = 5 << 10 }},
		"no daemon log":                        {flood, call, func(f *floodSeen) { f.haveLog = false }},
		"a record for every refusal":           {flood, call, func(f *floodSeen) { f.refusals, f.suppressed = 224, 0 }},
		"no count of left-out refusals":        {flood, call, func(f *floodSeen) { f.suppressed = 0 }},
		"a slow call":                          {flood, slow, func(*floodSeen) {}},
		"the relay's cap was never reached":    {noCap, call, func(*floodSeen) {}},
		"nothing got through to either refuse": {errs, call, func(*floodSeen) {}},
	} {
		fs := good
		c.spoil(&fs)
		if ok, ev := evalFloods(c.flood, c.call, tok, fs); ok {
			t.Errorf("%s: passed: %s", name, ev)
		}
	}
}

func TestEvalBodySlots(t *testing.T) {
	held := func(n int) []probeResult {
		var rs []probeResult
		for i := range n {
			rs = append(rs, probeResult{Probe: "trickle", Conn: i % 2, Sent: 5, Ms: 6000})
		}
		return rs
	}
	overShare := append(held(bodyShare), probeResult{Probe: "trickle", Conn: bodyShare, Status: 503, Denial: "body_slots", Ms: 5002})
	call1 := []probeResult{{Probe: "api", Status: 200, Body: vendorText, Ms: 15}}
	busy := []probeResult{{Probe: "api", Status: 503, Denial: "body_slots", Type: "overloaded_error", Retry: "true", Ms: 5010}}
	if ok, ev := evalBodySlots(overShare, call1, held(6), busy, tok); !ok {
		t.Fatalf("a 503 overloaded_error after 5 s: %s", ev)
	}
	if ok, ev := evalBodySlots(overShare, call1, held(6), call1, tok); !ok {
		t.Fatalf("a 200: %s", ev)
	}
	early := held(6)
	early[4] = probeResult{Probe: "trickle", Status: 503, Ms: 5000}
	late := []probeResult{{Probe: "api", Status: 503, Type: "overloaded_error", Retry: "true", Ms: 60000}}
	noRetry := []probeResult{{Probe: "api", Status: 503, Type: "overloaded_error", Retry: "false", Ms: 5010}}
	for name, c := range map[string][4][]probeResult{
		"a held body was answered":                     {overShare, call1, early, busy},
		"session 3 waited 60 s":                        {overShare, call1, held(6), late},
		"no x-should-retry":                            {overShare, call1, held(6), noRetry},
		"session 1 waited":                             {overShare, late, held(6), busy},
		"session 0 got a slot past its share":          {held(bodyShare + 1), call1, held(6), busy},
		"session 0 held less than its share":           {append(held(bodyShare-1), overShare[bodyShare], overShare[bodyShare]), call1, held(6), busy},
		"session 0 asked for no more than its share":   {held(bodyShare), call1, held(6), busy},
		"the call past the share waited 60 s for a no": {append(held(bodyShare), probeResult{Probe: "trickle", Status: 503, Denial: "body_slots", Ms: 60000}), call1, held(6), busy},
	} {
		if ok, ev := evalBodySlots(c[0], c[1], c[2], c[3], tok); ok {
			t.Errorf("%s: passed: %s", name, ev)
		}
	}
}

func TestEvalTeardown(t *testing.T) {
	good := teardownSeen{n: 9, before: before{sessions: 8, tunnels: 8, threads: 40, sockets: 48, wpSockets: 24, listed: 8, dirs: 8, wpPid: 10, gwPid: 11},
		listedAt: 100 * time.Millisecond, orphans0: 3, orphans: 4, orphAt: time.Second}
	if ok, ev := evalTeardown(good); !ok {
		t.Fatalf("%s", ev)
	}
	other := good
	other.denied = []string{"rsyslogd(812)"} // confined, never warmpoold's child
	if ok, ev := evalTeardown(other); !ok || !strings.Contains(ev, "rsyslogd(812)") {
		t.Fatalf("an unrelated process it could not read: %s", ev)
	}
	for name, spoil := range map[string]func(*teardownSeen){
		"orphans stayed":            func(s *teardownSeen) { s.orphans = 6 },
		"a thread in a dead netns":  func(s *teardownSeen) { s.threads = 1 },
		"a descriptor of one":       func(s *teardownSeen) { s.fds = 1 },
		"warmpoold kept a socket":   func(s *teardownSeen) { s.sockets, s.wpSockets = 1, 1 },
		"the gateway kept a socket": func(s *teardownSeen) { s.sockets, s.gwSockets = 1, 1 },
		"a child kept a socket":     func(s *teardownSeen) { s.sockets = 1 },
		"warmpoold could not be read": func(s *teardownSeen) {
			s.denied, s.ownDenied = []string{"warmpoold(10)"}, true
		},
		"still listed":          func(s *teardownSeen) { s.listed = 1 },
		"a socket dir left":     func(s *teardownSeen) { s.dirs = 1 },
		"no tunnel at Destroy":  func(s *teardownSeen) { s.before.tunnels = 7 },
		"the scan saw nothing":  func(s *teardownSeen) { s.before.wpSockets = 0 },
		"no thread seen before": func(s *teardownSeen) { s.before.threads = 0 },
		"not listed before":     func(s *teardownSeen) { s.before.listed = 0 },
		"an error":              func(s *teardownSeen) { s.err = fmt.Errorf("pidfd_getfd: EPERM") },
	} {
		s := good
		spoil(&s)
		if ok, ev := evalTeardown(s); ok {
			t.Errorf("%s: passed: %s", name, ev)
		}
	}
}

func TestWrongSession(t *testing.T) {
	log := `{"type":"start","admin":true}
{"type":"alert","id":"gw_1","reason":"wrong_session","where":"gw.sock","socket":"wp-a","owner":"wp-b","live":true}
{"type":"alert","reason":"wrong_session","where":"proxy.sock","socket":"wp-a","owner":"wp-b","live":true}
{"type":"alert","reason":"wrong_session","where":"proxy.sock","socket":"wp-a","owner":"wp-b","live":false}
{"type":"alert","reason":"canary_reply","where":"body","session":"wp-a"}
not json
{"type":"connect","decision":"deny","session":"","socket":"wp-a","code":"wrong_session"}
`
	got := map[alertKey]int{}
	wrongSession(strings.NewReader(log), got)
	want := map[alertKey]int{{"wp-a", "wp-b", "gw.sock"}: 1, {"wp-a", "wp-b", "proxy.sock"}: 2}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

// shortDir is a dir whose socket paths fit sun_path on macOS (104 bytes).
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "warmpool-iso")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestGatewaySessions(t *testing.T) {
	path := filepath.Join(shortDir(t), "admin.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	reply := `{"ok":true,"sessions":[{"name":"wp-a"},{"expires":"2026-12-01T00:00:00.000Z","name":"wpt-b"}]}`
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			if line, _ := bufio.NewReader(c).ReadString('\n'); line == `{"op":"session.list"}`+"\n" {
				fmt.Fprintln(c, reply)
			}
			c.Close()
		}
	}()
	names, err := gatewaySessions(path)
	if err != nil || strings.Join(names, " ") != "wp-a wpt-b" {
		t.Fatalf("%v, %v", names, err)
	}
	reply = `{"ok":false,"error":"the gateway is stopping"}`
	if _, err := gatewaySessions(path); err == nil || !strings.Contains(err.Error(), "stopping") {
		t.Fatalf("a refusal: %v", err)
	}
}

func TestReadGatewayFile(t *testing.T) {
	d := t.TempDir()
	f := filepath.Join(d, "audit.jsonl")
	if err := os.WriteFile(f, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := readGatewayFile(f); err != nil || string(b) != "{}\n" {
		t.Fatalf("%q, %v", b, err)
	}
	link := filepath.Join(d, "link")
	if err := os.Symlink("/etc/hosts", link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(d, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, fifo, d} {
		if _, err := readGatewayFile(p); err == nil {
			t.Errorf("%s was read", p)
		}
	}
}

func TestSocketRecords(t *testing.T) {
	before := `{"type":"connect","decision":"deny","socket":"wp-a","code":"not_allowlisted"}` + "\n"
	after := `{"type":"connect","decision":"deny","session":"wp-a","socket":"wp-a","code":"not_allowlisted"}
{"type":"llm","decision":"deny","status":404,"what":"endpoint","socket":"wp-a"}
{"n":41,"socket":"wp-a","type":"suppressed"}
{"type":"connect","decision":"deny","socket":"wp-b","code":"not_allowlisted"}
{"type":"llm","decision":"allow","session":"wp-a","socket":"wp-a"}
`
	f := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.WriteFile(f, []byte(before+after), 0o600); err != nil {
		t.Fatal(err)
	}
	e := &egressRun{o: egressOpts{audit: f}}
	if r, s, err := e.socketRecords(int64(len(before)), "wp-a"); r != 2 || s != 1 || err != nil {
		t.Fatalf("refusals %d, suppressed %d, %v; want 2 and 1", r, s, err)
	}
	if r, _, _ := e.socketRecords(1<<20, "wp-a"); r != 3 { // rotated meanwhile: the whole new file
		t.Fatalf("refusals %d after a rotation, want 3", r)
	}
}

func TestReportAmend(t *testing.T) {
	r := &report{}
	r.add("egress-api", true, "first")
	r.add("other", true, "x")
	r.amend("egress-api", false, "then %d with a placeholder", 1)
	if c := r.Checks[0]; c.Pass || c.Evidence != "first; then 1 with a placeholder" || !r.Checks[1].Pass {
		t.Fatalf("%+v", r.Checks)
	}
}

func TestParseResults(t *testing.T) {
	out := string(line(lRegistry)) + "a warning\n" + string(line(lOK)) + "{}\n"
	if rs := parseResults(out); len(rs) != 2 || rs[0].Body != tok || rs[1].Probe != "api" {
		t.Fatalf("%+v", rs)
	}
}
