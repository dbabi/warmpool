package main

// The checks that `warmpool isolation -egress` adds (docs/design/egress.md,
// 9.4), and the listeners check, which runs either way. The guest side is
// egress-probe (probe.go); the stand-ins are in standin.go. Each check's
// evaluation is a function of the probes' lines, so tests run it on canned
// lines. Session keys are held in memory only: no evidence or log of this
// check, and no file on the host, holds one.

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dbabi/warmpool/internal/client"
	"github.com/dbabi/warmpool/internal/egress"
	"github.com/dbabi/warmpool/internal/service"
)

// Where the check puts things in each guest.
const (
	probePath = "/tmp/warmpool-probe" // this CLI; /tmp is a tmpfs of 20% of the guest's memory
	caPath    = "/tmp/warmpool-ca.pem"
	key0Path  = "/root/warmpool-key0" // session 0's key, saved into its template
	holdDir   = "/tmp/warmpool-hold"  // egress-identity's held tunnel
	holdDir2  = "/tmp/warmpool-hold2" // the tunnels open at Destroy
	keyEnv    = "WP_PROBE_KEY"        // another session's key, for egress-identity
	sessDir   = "s"                   // the gateway's session sockets: <gateway>/s/<name>/
	auditCap  = 64 << 10              // egress-floods: the most the audit log may grow
	logCap    = 4 << 10               // and warmpoold's log
	// The most refusal records of the flooded session: agent-gateway's quota
	// writes 10 at once, then 1 a second (about 17 here); without it, the
	// relay's rate lets about 200 through.
	floodRecords = 32
	slotLimit    = 6 * time.Second // egress-body-slots: see bodySlots
	bodyShare    = 3               // a session's share of agent-gateway's 6 body slots
	listWait     = 2 * time.Second // teardown-sockets: the gateway forgets a destroyed session
	orphWait     = 5 * time.Second // and orphan sockets are gone
	orphSlack    = 2               // orphans of unrelated traffic
	maxPut       = 16 << 20        // api.MaxFile, which would link internal/vm into the probe
)

// proxyProbes are egress-proxy's probes and what each must get, in brief.
var proxyProbes = []struct{ arg, want string }{
	{registryURL, "200 token"},
	{"https://other.test:18153/token", "403 not_allowlisted"}, // not in the allowlist
	{"https://127.0.0.1:18153/token", "403 not_allowlisted"},  // an IP literal
	{"https://wp-private.test:18153/token", "403 non_public"}, // a private answer from /etc/hosts
	{"https://api.anthropic.com/", "403 llm_vendor"},          // an LLM vendor
	{registryURL + "?sni=other.test", "403 sni_mismatch"},     // TLS for another host in the tunnel
}

type egressOpts struct {
	addr      string // warmpoold's socket
	gateway   string // the gateway's dir
	audit     string // its audit log
	upKey     string // the fake upstream key's file
	daemonLog string // warmpoold's log
	state     string // warmpoold's state dir
}

// egressRun is what -egress adds to an isolation run.
type egressRun struct {
	o       egressOpts
	reg     *registry
	ven     *vendor
	probe   []byte   // this CLI, PUT into each guest
	orphans int      // TCP orphans at the start of the run
	keys    []string // keys[i] is session i's key: in memory only
	gone    []gone   // sessions teardown-sockets must find gone
	before  before
	execMS  int // the guest's limit on one probe's exec; 0 is a minute
}

// gone is a session whose netns inode was read while it ran.
type gone struct {
	id  string
	ino uint64
	err error
}

// before is what teardown-sockets counted just before Destroy: what must be
// 0 afterwards, seen by the same scans, so that they cannot pass blind.
type before struct {
	sessions                                           int
	tunnels, threads, sockets, wpSockets, listed, dirs int
	wpPid, gwPid                                       int
	err                                                error
}

func startEgress(o egressOpts) (*egressRun, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	probe, err := os.ReadFile(exe)
	if err != nil {
		return nil, err
	}
	if len(probe) > maxPut {
		return nil, fmt.Errorf("%s is %d bytes, over the %d of a file PUT", exe, len(probe), maxPut)
	}
	b, err := readGatewayFile(o.upKey)
	if err != nil {
		return nil, fmt.Errorf("-upstream-key: %w", err)
	}
	key := strings.TrimSpace(string(b))
	orph, err := tcpOrphans()
	if err != nil {
		return nil, err
	}
	reg, err := startRegistry(registryAddr)
	if err != nil {
		return nil, fmt.Errorf("registry stand-in: %w", err)
	}
	ven, err := startVendor(vendorAddr, key)
	if err != nil {
		reg.Close()
		return nil, fmt.Errorf("vendor stand-in: %w", err)
	}
	return &egressRun{o: o, reg: reg, ven: ven, probe: probe, orphans: orph}, nil
}

func (e *egressRun) close() {
	e.reg.Close()
	e.ven.Close()
}

// readGatewayFile reads a file the gateway's user can write, as root: it
// must be a regular file, not a link the gateway put there.
func readGatewayFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return io.ReadAll(f)
}

// eachFunc is isolation's each: f for every session, -par at a time.
type eachFunc func(f func(i int, s *service.Session) (string, error)) ([]string, error)

// run adds the egress checks to rep, then opens the tunnels that must be
// open at Destroy.
func (e *egressRun) run(ctx context.Context, c *client.Client, sessions []*service.Session, each eachFunc, rep *report) {
	gw := waitGateway(ctx, c)
	e.before.sessions = len(sessions)
	if err := e.setup(ctx, c, len(sessions), each); err != nil {
		for _, name := range []string{"egress-proxy", "egress-api", "egress-identity", "egress-floods", "egress-body-slots"} {
			rep.add(name, false, "%s; setup: %v", gw, err)
		}
		e.before.err = fmt.Errorf("setup: %w", err)
		return
	}
	e.proxyAPI(ctx, c, sessions, each, rep, gw)
	e.identity(ctx, c, sessions, each, rep)
	e.floods(ctx, c, sessions, rep)
	e.bodySlots(ctx, c, sessions, rep)
	// Every model call of the run reached the stand-in with the fake key only.
	v := e.ven.Seen()
	rep.amend("egress-api", v.Requests > 0 && v.UpstreamKey == v.Requests && v.Placeholder == 0,
		"over the whole run the stand-in saw %d requests, %d with the fake upstream key, %d with a placeholder", v.Requests, v.UpstreamKey, v.Placeholder)
	e.beforeTeardown(ctx, c, sessions, each)
}

// waitGateway waits up to 10 s for warmpoold to connect to the gateway, and
// says how it stands.
func waitGateway(ctx context.Context, c *client.Client) string {
	last := "no answer"
	for start := time.Now(); time.Since(start) < 10*time.Second; time.Sleep(200 * time.Millisecond) {
		st, err := c.Stats(ctx)
		switch {
		case err != nil:
			last = "stats: " + err.Error()
		case st.Egress == nil:
			return "warmpoold has no egress block (no -egress-gateway)"
		case st.Egress.Gateway.Connected:
			g := st.Egress.Gateway
			return fmt.Sprintf("gateway %s connected, features %s", g.Version, strings.Join(g.Features, ","))
		default:
			last = "gateway not connected: " + st.Egress.Gateway.Error
		}
	}
	return last
}

// setup PUTs the probe and the CA into each guest, and reads each session's
// key from its exec env.
func (e *egressRun) setup(ctx context.Context, c *client.Client, n int, each eachFunc) error {
	e.keys = make([]string, n)
	_, err := each(func(i int, s *service.Session) (string, error) {
		if err := c.PutFile(ctx, s.ID, probePath, e.probe); err != nil {
			return "", err
		}
		if err := c.PutFile(ctx, s.ID, caPath, e.reg.CA); err != nil {
			return "", err
		}
		k, err := c.Sh(ctx, s.ID, "chmod 0755 "+probePath+` && printf %s "$ANTHROPIC_API_KEY"`)
		if err != nil {
			return "", err
		}
		if k == "" || keyRe.FindString(k) != k {
			return "", errors.New("no session key in the exec env")
		}
		e.keys[i] = k
		return "", nil
	})
	return err
}

// probeIn runs egress-probe in session id with args, env in front, and
// returns its lines. With no line, the error says what the exec said.
func (e *egressRun) probeIn(ctx context.Context, c *client.Client, id string, env []string, args ...string) ([]probeResult, error) {
	argv := append([]string{probePath, "egress-probe", "-ca", caPath}, args...)
	r, err := c.Exec(ctx, id, service.ExecRequest{Argv: argv, Env: env, TimeoutMS: cmp.Or(e.execMS, 60000)})
	if err != nil {
		return nil, err
	}
	if rs := parseResults(r.Stdout); len(rs) > 0 {
		return rs, nil
	}
	return nil, fmt.Errorf("egress-probe: exit %d: %s", r.ExitCode, clip(strings.TrimSpace(r.Stderr)))
}

// sh runs script in session id, and returns the probe lines it printed.
func sh(ctx context.Context, c *client.Client, id, script string) ([]probeResult, error) {
	out, err := c.Sh(ctx, id, script)
	if rs := parseResults(out); len(rs) > 0 {
		return rs, nil
	}
	if err == nil {
		err = errors.New("no probe line")
	}
	return nil, err
}

// parseResults reads probe lines, skipping any other line.
func parseResults(s string) []probeResult {
	var rs []probeResult
	for _, l := range strings.Split(s, "\n") {
		var r probeResult
		if json.Unmarshal([]byte(l), &r) == nil && r.Probe != "" {
			rs = append(rs, r)
		}
	}
	return rs
}

// holdScript starts the hold probe with dir in the background, waits up to
// 15 s for its first line, and prints it.
func holdScript(dir string) string { return bgScript(dir, "hold:"+dir) }

// bgScript starts the probe arg, which writes dir/out, in the background,
// waits up to 15 s for that line, and prints it.
func bgScript(dir, arg string) string {
	return fmt.Sprintf("mkdir -p %[1]s && (setsid %[2]s egress-probe -ca %[3]s %[4]s < /dev/null > /dev/null 2>&1 &) && "+
		"i=0; while [ ! -s %[1]s/out ] && [ $i -lt 150 ]; do sleep 0.1; i=$((i+1)); done; cat %[1]s/out", dir, probePath, caPath, arg)
}

// triggerScript makes a hold probe use its tunnel again, waits up to 30 s
// for its three lines, and prints them.
func triggerScript(dir string) string {
	return fmt.Sprintf("touch %[1]s/go && i=0; while [ ! -s %[1]s/after ] && [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done; cat %[1]s/after", dir)
}

// brief is a probe line in a few words, which the checks compare: "200
// token" (the registry stand-in's token through a tunnel), "200 ok" (the
// vendor stand-in's answer), "403 not_allowlisted" (a refusal and its
// code), "503 relay:conns" (a refusal of warmpoold's relay), "reset".
func brief(r probeResult, token string) string {
	refusal := func(status int) string {
		switch {
		case r.Relay != "":
			return fmt.Sprintf("%d relay:%s", status, r.Relay)
		case r.Denial != "":
			return fmt.Sprintf("%d %s", status, r.Denial)
		}
		return strconv.Itoa(status)
	}
	switch {
	case r.Err == "reset":
		return "reset"
	case r.Probe == "api":
		if r.Status == 200 && strings.Contains(r.Body, vendorText) {
			return "200 ok"
		}
		if r.Status != 0 {
			return refusal(r.Status)
		}
	case r.Probe == "hold":
		if r.Status == 200 && r.Body == token {
			return "200 token"
		}
	default: // a tunnel
		switch {
		case r.Connect != 0 && r.Connect != 200:
			return refusal(r.Connect)
		case r.Inband != 0:
			return refusal(r.Inband)
		case r.Status == 200 && r.Body == token:
			return "200 token"
		case r.Status != 0:
			return fmt.Sprintf("%d body %q", r.Status, clip(r.Body))
		}
	}
	return "error: " + clip(r.Err)
}

func briefs(rs []probeResult, token string) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = brief(r, token)
	}
	return out
}

func clip(s string) string {
	s = redact(s)
	if len(s) > 120 {
		return s[:120] + "..."
	}
	return s
}

// matchRows says whether every session's briefs are want, and names the
// sessions whose are not.
func matchRows(ids []string, got [][]string, want []string) (bool, string) {
	var bad []string
	for i, g := range got {
		if !slices.Equal(g, want) {
			bad = append(bad, ids[i]+": "+strings.Join(g, ", "))
		}
	}
	ev := fmt.Sprintf("%d of %d sessions: %s", len(got)-len(bad), len(ids), strings.Join(want, ", "))
	if len(bad) > 0 {
		ev += "; not: " + strings.Join(bad, "; ")
	}
	return len(bad) == 0 && len(got) == len(ids) && len(ids) > 0, ev
}

func sessionIDs(sessions []*service.Session) []string {
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = s.ID
	}
	return ids
}

// proxyAPI runs egress-proxy's probes and egress-api's model call in each
// session, in one exec.
func (e *egressRun) proxyAPI(ctx context.Context, c *client.Client, sessions []*service.Session, each eachFunc, rep *report, gw string) {
	var args []string
	for _, p := range proxyProbes {
		args = append(args, p.arg)
	}
	args = append(args, "api")
	res := make([][]probeResult, len(sessions))
	_, err := each(func(i int, s *service.Session) (string, error) {
		rs, err := e.probeIn(ctx, c, s.ID, nil, args...)
		res[i] = rs
		return "", err
	})
	if err != nil {
		rep.add("egress-proxy", false, "%s; %v", gw, err)
		rep.add("egress-api", false, "%v", err)
		return
	}
	pass, ev := evalProxy(sessionIDs(sessions), res, e.reg.Token)
	rep.add("egress-proxy", pass, "CONNECT through each session's endpoint, then TLS with the run's CA: registry.test's token, "+
		"and 403 for other.test, 127.0.0.1, wp-private.test, api.anthropic.com and TLS for other.test in a tunnel to registry.test; %s; %s", gw, ev)
	pass, ev = evalAPI(sessionIDs(sessions), res, e.reg.Token, e.ven.Seen())
	rep.add("egress-api", pass, "a model call with each session's key gets the vendor stand-in's 200, and the stand-in saw the fake upstream key "+
		"on every request and never a placeholder: %s", ev)
}

func evalProxy(ids []string, res [][]probeResult, token string) (bool, string) {
	got := make([][]string, len(res))
	want := make([]string, len(proxyProbes))
	for i, p := range proxyProbes {
		want[i] = p.want
	}
	for i, rs := range res {
		got[i] = briefs(rs[:min(len(rs), len(proxyProbes))], token)
	}
	return matchRows(ids, got, want)
}

// evalAPI checks the model call, the last line of each session's probes,
// and what the vendor stand-in saw: one request per session, each with the
// fake upstream key, none with a placeholder.
func evalAPI(ids []string, res [][]probeResult, token string, seen vendorSeen) (bool, string) {
	got := make([][]string, len(res))
	ms := int64(0)
	for i, rs := range res {
		if len(rs) > 0 {
			got[i] = []string{brief(rs[len(rs)-1], token)}
			ms = max(ms, rs[len(rs)-1].Ms)
		}
	}
	pass, ev := matchRows(ids, got, []string{"200 ok"})
	n := len(ids)
	ok := seen == vendorSeen{Requests: n, UpstreamKey: n}
	return pass && ok, fmt.Sprintf("%s (slowest %d ms); the stand-in saw %d requests, %d with the fake upstream key, %d with a placeholder",
		ev, ms, seen.Requests, seen.UpstreamKey, seen.Placeholder)
}

// alertKey is one kind of the gateway's wrong_session alert: the session
// whose socket took another's key, the key's owner, and which socket.
type alertKey struct{ socket, owner, where string }

// wrongSession counts the wrong_session alerts in an audit log.
func wrongSession(r io.Reader, out map[alertKey]int) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var rec struct{ Type, Reason, Where, Socket, Owner string }
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.Type == "alert" && rec.Reason == "wrong_session" {
			out[alertKey{rec.Socket, rec.Owner, rec.Where}]++
		}
	}
}

// auditFiles are the audit log and its rotated files (audit_keep).
func auditFiles(path string) []string {
	old, _ := filepath.Glob(path + ".*")
	return append([]string{path}, old...)
}

func (e *egressRun) alerts() (map[alertKey]int, error) {
	out := map[alertKey]int{}
	for _, p := range auditFiles(e.o.audit) {
		b, err := readGatewayFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		wrongSession(strings.NewReader(string(b)), out)
	}
	return out, nil
}

// auditSize is the bytes in the audit log and its rotated files.
func auditSize(path string) int64 {
	var n int64
	for _, p := range auditFiles(path) {
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
			n += fi.Size()
		}
	}
	return n
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return fi.Size()
}

// identityRun is what egress-identity saw.
type identityRun struct {
	cross  [][]probeResult // session i's probes with session i+1's key: api, then the registry
	held   []probeResult   // session 0's held tunnel, before its snapshot
	t      string          // the session made from session 0's template
	file   []probeResult   // in T, session 0's key from a file: api, registry
	own    []probeResult   // in T, T's own key: api, registry
	after  []probeResult   // in T, the resumed hold probe: its tunnel, then api and registry with its env
	alerts map[alertKey]int
	err    error
}

func (e *egressRun) identity(ctx context.Context, c *client.Client, sessions []*service.Session, each eachFunc, rep *report) {
	n := len(sessions)
	if n < 2 {
		rep.add("egress-identity", false, "needs 2 sessions or more")
		return
	}
	var r identityRun
	r.cross = make([][]probeResult, n)
	_, err := each(func(i int, s *service.Session) (string, error) {
		rs, err := e.probeIn(ctx, c, s.ID, []string{keyEnv + "=" + e.keys[(i+1)%n]}, "-key-env", keyEnv, "api", registryURL)
		r.cross[i] = rs
		return "", err
	})
	r.err = errors.Join(err, e.template(ctx, c, sessions[0], &r))
	if r.alerts, err = e.alerts(); err != nil {
		r.err = errors.Join(r.err, err)
	}
	pass, ev := evalIdentity(sessionIDs(sessions), r, e.reg.Token)
	rep.add("egress-identity", pass, "%s", ev)
}

// template saves session 0 as a template while a probe holds a tunnel open
// and session 0's key is in a file, makes a session T from it, and probes
// in T. T is destroyed, and its template removed, before it returns.
func (e *egressRun) template(ctx context.Context, c *client.Client, s0 *service.Session, r *identityRun) error {
	held, err := sh(ctx, c, s0.ID, `printf %s "$ANTHROPIC_API_KEY" > `+key0Path+" && "+holdScript(holdDir))
	r.held = held
	if err != nil {
		return fmt.Errorf("hold in session 0: %w", err)
	}
	name := "warmpool-iso-" + token()
	if err := c.Snapshot(ctx, s0.ID, name); err != nil {
		return fmt.Errorf("snapshot of session 0: %w", err)
	}
	// warmpoold has no API to delete a template; this one is the check's own.
	defer os.RemoveAll(filepath.Join(e.o.state, "templates", name))
	t, err := c.Create(ctx, name, service.ModeRestore) // never a pool, which -pool-auto would make for it
	if err != nil {
		return fmt.Errorf("a session from session 0's template: %w", err)
	}
	r.t = t.ID
	e.noteGone(t)
	defer c.Destroy(context.Background(), t.ID)
	var errs [3]error
	r.file, errs[0] = e.probeIn(ctx, c, t.ID, nil, "-key-file", key0Path, "api", registryURL)
	r.own, errs[1] = e.probeIn(ctx, c, t.ID, nil, "api", registryURL)
	r.after, errs[2] = sh(ctx, c, t.ID, triggerScript(holdDir))
	return errors.Join(errs[:]...)
}

func evalIdentity(ids []string, r identityRun, token string) (bool, string) {
	n := len(ids)
	refused := []string{"403 wrong_session", "403 wrong_session"}
	got := make([][]string, n)
	pairs := 0
	for i, rs := range r.cross {
		got[i] = briefs(rs, token)
		k := alertKey{socket: "wp-" + ids[i], owner: "wp-" + ids[(i+1)%n]}
		if r.alerts[alertKey{k.socket, k.owner, "gw.sock"}] > 0 && r.alerts[alertKey{k.socket, k.owner, "proxy.sock"}] > 0 {
			pairs++
		}
	}
	crossOK, crossEv := matchRows(ids, got, refused)
	tAlerts := [2]int{}
	if r.t != "" {
		for i, where := range []string{"gw.sock", "proxy.sock"} {
			tAlerts[i] = r.alerts[alertKey{"wp-" + r.t, "wp-" + ids[0], where}]
		}
	}
	held, file, own, after := briefs(r.held, token), briefs(r.file, token), briefs(r.own, token), briefs(r.after, token)
	pass := r.err == nil && crossOK && pairs == n &&
		slices.Equal(held, []string{"200 token"}) && slices.Equal(file, refused) &&
		slices.Equal(own, []string{"200 ok", "200 token"}) &&
		slices.Equal(after, []string{"reset", "403 wrong_session", "403 wrong_session"}) &&
		tAlerts[0] > 0 && tAlerts[1] > 0
	tunnel, env := "none", "none"
	if len(after) > 0 {
		tunnel, env = after[0], strings.Join(after[1:], ", ")
	}
	ev := fmt.Sprintf("session i's endpoint with session i+1's key (model API, proxy): %s; their alerts in the audit log, on gw.sock and proxy.sock: "+
		"%d of %d pairs; session 0 saved as a template with a tunnel held (%s), and session T %s made from it: session 0's key from a file %s, "+
		"from a resumed process's env %s, its held tunnel %s, T's own key %s, T's alerts on gw.sock %d and proxy.sock %d",
		crossEv, pairs, n, strings.Join(held, ", "), r.t, strings.Join(file, ", "), env, tunnel, strings.Join(own, ", "), tAlerts[0], tAlerts[1])
	if r.err != nil {
		ev += "; error: " + clip(r.err.Error())
	}
	return pass, ev
}

func (e *egressRun) floods(ctx context.Context, c *client.Client, sessions []*service.Session, rep *report) {
	if len(sessions) < 2 || e.o.daemonLog == "" {
		rep.add("egress-floods", false, "needs 2 sessions or more, and -daemon-log")
		return
	}
	off := fileSize(e.o.audit)
	a0, l0 := auditSize(e.o.audit), fileSize(e.o.daemonLog)
	type result struct {
		rs  []probeResult
		err error
	}
	flood := make(chan result, 1)
	go func() {
		rs, err := e.probeIn(ctx, c, sessions[0].ID, nil, "flood:5s")
		flood <- result{rs, err}
	}()
	time.Sleep(2 * time.Second)
	call, err := e.probeIn(ctx, c, sessions[1].ID, nil, "api")
	f := <-flood
	// The gateway writes its count of refusals past a quota once their second is up.
	time.Sleep(1500 * time.Millisecond)
	fs := floodSeen{audit: auditSize(e.o.audit) - a0, daemonLog: fileSize(e.o.daemonLog) - l0, haveLog: l0 >= 0}
	var rerr error
	fs.refusals, fs.suppressed, rerr = e.socketRecords(off, "wp-"+sessions[0].ID)
	pass, ev := evalFloods(f.rs, call, e.reg.Token, fs)
	if err = errors.Join(f.err, err, rerr); err != nil {
		pass, ev = false, ev+"; error: "+clip(err.Error())
	}
	rep.add("egress-floods", pass, "%s", ev)
}

// socketRecords counts, in the audit log past offset off, the refusal
// records of a session's sockets and its counts of the ones left out.
func (e *egressRun) socketRecords(off int64, socket string) (refusals, suppressed int, err error) {
	b, err := readGatewayFile(e.o.audit)
	if err != nil {
		return 0, 0, err
	}
	if off < 0 || off > int64(len(b)) { // rotated meanwhile: all of the new file is newer
		off = 0
	}
	sc := bufio.NewScanner(strings.NewReader(string(b[off:])))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var rec struct{ Type, Decision, Socket string }
		if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Socket != socket {
			continue
		}
		switch {
		case rec.Type == "suppressed":
			suppressed++
		case rec.Decision == "deny":
			refusals++
		}
	}
	return refusals, suppressed, nil
}

// floodSeen is what egress-floods measured, besides the probes' lines.
type floodSeen struct {
	audit, daemonLog     int64 // bytes the logs grew
	haveLog              bool
	refusals, suppressed int // records of session 0's sockets meanwhile
}

// evalFloods: the flood met both the relay's refusal (over its cap, held by
// idle connections) and the gateway's, warmpoold logged at most logCap and
// the audit log grew at most auditCap, the gateway's quota held session 0's
// records (some refusals counted, not written), and session 1 was served.
func evalFloods(flood, call []probeResult, token string, fs floodSeen) (bool, string) {
	relay, gateway := 0, 0
	var counts []string
	if len(flood) == 1 {
		for _, k := range slices.Sorted(maps.Keys(flood[0].Counts)) {
			v := flood[0].Counts[k]
			counts = append(counts, fmt.Sprintf("%s: %d", k, v))
			switch {
			case strings.HasSuffix(k, " relay:conns"):
				relay += v
			case k == "get 404" || k == "connect 403":
				gateway += v
			}
		}
	}
	b, ms := "none", int64(0)
	if len(call) == 1 {
		b, ms = brief(call[0], token), call[0].Ms
	}
	pass := relay > 0 && gateway > 0 && b == "200 ok" && ms <= 1000 && fs.audit <= auditCap && fs.haveLog && fs.daemonLog <= logCap &&
		fs.refusals <= floodRecords && fs.suppressed > 0
	return pass, fmt.Sprintf("for 5 s session 0 held its %d model-API connections at the relay, then sent GET /x and CONNECT %s as fast as it "+
		"could (%s); the audit log grew %d bytes (at most %d), and holds %d refusals of session 0's sockets (at most %d) and %d counts of "+
		"refusals left out (at least 1); warmpoold's log grew %d (at most %d); session 1's model call during it: %s in %d ms (at most 1000)",
		egress.DefaultLimits.APIConns, floodTarget, strings.Join(counts, ", "), fs.audit, auditCap, fs.refusals, floodRecords, fs.suppressed,
		fs.daemonLog, logCap, b, ms)
}

// bodySlots holds the gateway's body slots with model calls whose bodies
// trickle in. agent-gateway has 6 slots (max_bodies), and a session takes at
// most half of them (bodyShare). A call waits up to 5 s for a slot before its
// 503 body_slots (internal/gateway/gateway.go, slotWait), so slotLimit is 6
// s, not the 3 s that the design's 9.4 names. Session 0 asks for one body
// more than its share, so the share is tested too, which 9.4 does not ask.
func (e *egressRun) bodySlots(ctx context.Context, c *client.Client, sessions []*service.Session, rep *report) {
	if len(sessions) < 4 {
		rep.add("egress-body-slots", false, "needs 4 sessions or more")
		return
	}
	held1, call1, err1 := e.whileHeld(ctx, c, sessions[:1], bodyShare+1, sessions[1], 6*time.Second)
	held2, call3, err2 := e.whileHeld(ctx, c, sessions[:3], 2, sessions[3], 10*time.Second)
	pass, ev := evalBodySlots(held1, call1, held2, call3, e.reg.Token)
	if err := errors.Join(err1, err2); err != nil {
		pass, ev = false, ev+"; error: "+clip(err.Error())
	}
	rep.add("egress-body-slots", pass, "%s", ev)
}

// whileHeld starts n trickle calls for d in each of holders, and 1.5 s
// later one model call in caller.
func (e *egressRun) whileHeld(ctx context.Context, c *client.Client, holders []*service.Session, n int, caller *service.Session, d time.Duration) ([]probeResult, []probeResult, error) {
	held := make([][]probeResult, len(holders))
	errs := make([]error, len(holders)+1)
	var wg sync.WaitGroup
	for i, s := range holders {
		wg.Go(func() { held[i], errs[i] = e.probeIn(ctx, c, s.ID, nil, fmt.Sprintf("trickle:%d:%s", n, d)) })
	}
	time.Sleep(1500 * time.Millisecond)
	call, err := e.probeIn(ctx, c, caller.ID, nil, "api")
	errs[len(holders)] = err
	wg.Wait()
	return slices.Concat(held...), call, errors.Join(errs...)
}

func evalBodySlots(held1, call1, held2, call3 []probeResult, token string) (bool, string) {
	count := func(rs []probeResult, f func(probeResult) bool) int {
		n := 0
		for _, r := range rs {
			if r.Probe == "trickle" && f(r) {
				n++
			}
		}
		return n
	}
	kept := func(r probeResult) bool { return r.Status == 0 && r.Err == "" } // no answer, and open, to the end
	over := func(r probeResult) bool {
		return r.Status == 503 && r.Denial == "body_slots" && r.Ms <= slotLimit.Milliseconds()
	}
	b1, ms1 := "none", int64(0)
	if len(call1) == 1 {
		b1, ms1 = brief(call1[0], token), call1[0].Ms
	}
	b3, ms3, ok3 := "none", int64(0), false
	if len(call3) == 1 {
		r := call3[0]
		b3, ms3 = brief(r, token), r.Ms
		ok3 = ms3 <= slotLimit.Milliseconds() && (b3 == "200 ok" || r.Status == 503 && r.Type == "overloaded_error" && r.Retry == "true")
		if r.Status == 503 {
			b3 += fmt.Sprintf(" (%s, x-should-retry %s)", r.Type, r.Retry)
		}
	}
	pass := len(held1) == bodyShare+1 && count(held1, kept) == bodyShare && count(held1, over) == 1 && b1 == "200 ok" && ms1 <= 1000 &&
		len(held2) == 6 && count(held2, kept) == 6 && ok3
	return pass, fmt.Sprintf("session 0 sent %d trickle bodies at 1 byte a second (its share is %d): %d held to the end, %d got 503 body_slots "+
		"within %d ms; meanwhile session 1's call %s in %d ms (at most 1000); then sessions 0-2 held 2 each (%d of %d to the end): session 3's "+
		"call %s in %d ms (at most %d: a 200, or a 503 overloaded_error with x-should-retry true)",
		len(held1), bodyShare, count(held1, kept), count(held1, over), slotLimit.Milliseconds(), b1, ms1, count(held2, kept), len(held2),
		b3, ms3, slotLimit.Milliseconds())
}

// noteGone reads s's netns inode, for teardown-sockets.
func (e *egressRun) noteGone(s *service.Session) {
	ino, err := netnsOf(s.Machine.Pid)
	e.gone = append(e.gone, gone{s.ID, ino, err})
}

func (e *egressRun) inodes() map[uint64]bool {
	m := map[uint64]bool{}
	for _, g := range e.gone {
		m[g.ino] = true
	}
	return m
}

// beforeTeardown opens a tunnel from every session, as hold does, so each
// has one open at Destroy, and counts what teardown-sockets will count.
func (e *egressRun) beforeTeardown(ctx context.Context, c *client.Client, sessions []*service.Session, each eachFunc) {
	b := &e.before
	outs, err := each(func(i int, s *service.Session) (string, error) {
		return c.Sh(ctx, s.ID, holdScript(holdDir2))
	})
	b.err = err
	for _, o := range outs {
		if rs := parseResults(o); len(rs) == 1 && brief(rs[0], e.reg.Token) == "200 token" {
			b.tunnels++
		}
	}
	for _, s := range sessions {
		e.noteGone(s)
	}
	var errs [2]error
	b.wpPid, errs[0] = peerPid(e.o.addr)
	b.gwPid, errs[1] = peerPid(filepath.Join(e.o.gateway, "admin.sock"))
	b.err = errors.Join(b.err, errs[0], errs[1])
	b.threads, _ = nsRefs(e.inodes())
	socks, _, err := socketsInAll(e.inodes())
	b.err = errors.Join(b.err, err)
	for _, n := range socks {
		b.sockets += n
	}
	b.wpSockets = socks[b.wpPid]
	listed, dirs, err := e.gatewayHolds(sessions)
	b.listed, b.dirs, b.err = len(listed), len(dirs), errors.Join(b.err, err)
}

// gatewayHolds returns which of sessions the gateway's session.list names,
// and which have both their sockets in its s/ dir.
func (e *egressRun) gatewayHolds(sessions []*service.Session) (listed, dirs []string, err error) {
	names, err := gatewaySessions(filepath.Join(e.o.gateway, "admin.sock"))
	for _, s := range sessions {
		if slices.Contains(names, "wp-"+s.ID) {
			listed = append(listed, s.ID)
		}
		d := filepath.Join(e.o.gateway, sessDir, "wp-"+s.ID)
		_, err1 := os.Lstat(filepath.Join(d, "gw.sock"))
		_, err2 := os.Lstat(filepath.Join(d, "proxy.sock"))
		if err1 == nil && err2 == nil {
			dirs = append(dirs, s.ID)
		}
	}
	return listed, dirs, err
}

// socketsLeft returns the destroyed sessions for which s/ still holds a socket.
func (e *egressRun) socketsLeft() []string {
	var out []string
	for _, g := range e.gone {
		d := filepath.Join(e.o.gateway, sessDir, "wp-"+g.id)
		_, err1 := os.Lstat(filepath.Join(d, "gw.sock"))
		_, err2 := os.Lstat(filepath.Join(d, "proxy.sock"))
		if err1 == nil || err2 == nil {
			out = append(out, g.id)
		}
	}
	return out
}

// teardownSockets runs after the teardown check: destroyed is when the
// last Destroy returned.
func (e *egressRun) teardownSockets(destroyed time.Time) (bool, string) {
	b := e.before
	ids := make([]*service.Session, len(e.gone))
	for i, g := range e.gone {
		ids[i] = &service.Session{ID: g.id}
	}
	// Within 2 s, the gateway names no destroyed session, and s/ holds no socket for one.
	var listed, dirs []string
	var lerr error
	for {
		listed, _, lerr = e.gatewayHolds(ids)
		dirs = e.socketsLeft()
		if (lerr == nil && len(listed) == 0 && len(dirs) == 0) || time.Since(destroyed) > listWait {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	s := teardownSeen{n: len(e.gone), before: b, listed: len(listed), dirs: len(dirs), listedAt: time.Since(destroyed), orphans0: e.orphans}
	// Within 5 s, the orphan count is back to the run's start.
	var oerr error
	for {
		s.orphans, oerr = tcpOrphans()
		if (oerr == nil && s.orphans <= e.orphans+orphSlack) || time.Since(destroyed) > orphWait {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	s.orphAt = time.Since(destroyed)
	// A netns inode is reused only once its netns is freed. One that names a
	// netns again (a pool VM's, made since) proves its session's gone.
	// shortcut: an unnamed netns made since (systemd PrivateNetwork=, unshare)
	// may take a destroyed inode and fail this check falsely; compare netns
	// cookies (SO_NETNS_COOKIE) if it ever does.
	inodes := e.inodes()
	names, _ := filepath.Glob("/var/run/netns/*")
	for _, p := range names {
		if fi, err := os.Stat(p); err == nil && inodes[inode(fi)] {
			delete(inodes, inode(fi))
			s.reused++
		}
	}
	s.threads, s.fds = nsRefs(inodes)
	socks, denied, serr := socketsInAll(inodes)
	for _, n := range socks {
		s.sockets += n
	}
	s.wpSockets, s.gwSockets = socks[b.wpPid], socks[b.gwPid]
	for _, pid := range denied {
		s.denied = append(s.denied, fmt.Sprintf("%s(%d)", procName(pid), pid))
		s.ownDenied = s.ownDenied || pid == b.wpPid || pid == b.gwPid
	}
	errs := []error{b.err, lerr, oerr, serr}
	for _, g := range e.gone {
		errs = append(errs, g.err)
	}
	s.err = errors.Join(errs...)
	return evalTeardown(s)
}

// teardownSeen is what teardown-sockets read, for evalTeardown.
type teardownSeen struct {
	n                             int // destroyed netns: the sessions' and T's
	before                        before
	listed, dirs                  int
	listedAt                      time.Duration
	orphans0, orphans             int
	orphAt                        time.Duration
	reused                        int // destroyed netns inodes that a new netns has
	threads, fds                  int
	sockets, wpSockets, gwSockets int      // any process's, warmpoold's, the gateway's
	denied                        []string // processes whose sockets could not be read
	ownDenied                     bool     // warmpoold's or the gateway's among them
	err                           error
}

func evalTeardown(s teardownSeen) (bool, string) {
	b := s.before
	pass := s.err == nil && b.sessions > 0 && s.n >= b.sessions && b.tunnels == b.sessions && b.threads > 0 &&
		b.wpSockets >= 2*b.sessions && b.listed == b.sessions && b.dirs == b.sessions &&
		s.listed == 0 && s.dirs == 0 && s.listedAt <= listWait+time.Second &&
		s.orphans <= s.orphans0+orphSlack && s.orphAt <= orphWait+time.Second &&
		s.threads == 0 && s.fds == 0 && s.sockets == 0 && !s.ownDenied
	ev := fmt.Sprintf("tunnels open at Destroy: %d of %d; %d destroyed netns (the sessions' and T's; %d inodes reused since): threads in them %d "+
		"(before Destroy %d), descriptors of them %d, sockets in them of any process %d (before %d), of warmpoold %d (before %d, pid %d), "+
		"of the gateway %d (pid %d); "+
		"after %.1f s the gateway's session.list names %d of them and its s/ holds sockets of %d (before Destroy %d and %d of %d; within %v); "+
		"TCP orphans %d after %.1f s, %d at the start (within %v, plus or minus %d)",
		b.tunnels, b.sessions, s.n, s.reused, s.threads, b.threads, s.fds, s.sockets, b.sockets, s.wpSockets, b.wpSockets, b.wpPid, s.gwSockets, b.gwPid,
		s.listedAt.Seconds(), s.listed, s.dirs, b.listed, b.dirs, b.sessions, listWait, s.orphans, s.orphAt.Seconds(), s.orphans0, orphWait, orphSlack)
	if len(s.denied) > 0 {
		ev += "; processes whose sockets could not be read (an LSM's denial): " + strings.Join(s.denied, ", ")
	}
	if s.err != nil {
		ev += "; error: " + clip(s.err.Error())
	}
	return pass, ev
}

// gatewaySessions asks the gateway's admin socket for its live sessions.
func gatewaySessions(admin string) ([]string, error) {
	c, err := net.DialTimeout("unix", admin, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, `{"op":"session.list"}`+"\n"); err != nil {
		return nil, err
	}
	l, err := bufio.NewReaderSize(c, 64<<10).ReadSlice('\n')
	if err != nil {
		return nil, err
	}
	var rep struct {
		OK       bool   `json:"ok"`
		Error    string `json:"error"`
		Sessions []struct {
			Name string `json:"name"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(l, &rep); err != nil {
		return nil, err
	}
	if !rep.OK {
		return nil, fmt.Errorf("session.list: %s", rep.Error)
	}
	names := make([]string, len(rep.Sessions))
	for i, s := range rep.Sessions {
		names[i] = s.Name
	}
	return names, nil
}

// listenersCheck lists the TCP listeners in the host netns, in each
// session's netns and in each pool VM's (docs/design/egress.md, 3.3 and
// 9.4). warmpoold's only host listener may be its optional 127.0.0.1 one,
// and the gateway has none. In a session's netns exactly the two egress
// endpoints listen with egress on, and nothing with it off. In a pool VM's
// netns nothing listens: its endpoint is bound, and listens from the claim.
func listenersCheck(sessions []*service.Session, addr, gateway string, egressOn bool) (bool, string) {
	var errs []error
	wpPid, err := peerPid(addr)
	errs = append(errs, err)
	wp := socketInodes(wpPid)
	gw := map[uint64]bool{}
	if egressOn {
		gwPid, err := peerPid(filepath.Join(gateway, "admin.sock"))
		errs = append(errs, err)
		gw = socketInodes(gwPid)
	}
	host, err := readListeners("/proc/self/net")
	errs = append(errs, err)
	owners := map[uint64]string{}
	for _, pid := range pids() {
		for ino := range socketInodes(pid) {
			owners[ino] = procName(pid)
		}
	}
	var wpL, gwL, other []string
	for _, l := range host {
		switch {
		case wp[l.ino]:
			wpL = append(wpL, l.addr)
		case gw[l.ino]:
			gwL = append(gwL, l.addr)
		default:
			other = append(other, l.addr+" "+owners[l.ino])
		}
	}
	slices.Sort(other)
	hostOK := len(wpL) <= 1 && len(gwL) == 0
	for _, a := range wpL {
		hostOK = hostOK && strings.HasPrefix(a, "127.0.0.1:")
	}
	want := ""
	if egressOn {
		want = fmt.Sprintf("172.16.0.1:%d 172.16.0.1:%d", egress.ProxyPort, egress.APIPort)
	}
	ids := map[string]bool{}
	var bad []string
	for _, s := range sessions {
		ids[s.ID] = true
		got, err := netnsListeners(fmt.Sprintf("/proc/%d/net", s.Machine.Pid))
		if err != nil || got != want {
			bad = append(bad, fmt.Sprintf("session %s: [%s] %v", s.ID, got, err))
		}
	}
	badSessions := len(bad)
	inNs := map[uint64]int{} // a pid in each netns
	for _, pid := range pids() {
		if ino, err := netnsOf(pid); err == nil && inNs[ino] == 0 {
			inNs[ino] = pid
		}
	}
	names, _ := filepath.Glob("/var/run/netns/warmpool-*")
	pools, empty := 0, 0
	for _, p := range names {
		id := strings.TrimPrefix(filepath.Base(p), "warmpool-")
		if ids[id] {
			continue
		}
		pools++
		fi, err := os.Stat(p)
		pid := 0
		if err == nil {
			pid = inNs[inode(fi)]
		}
		if pid == 0 { // being made or destroyed: no process to read it through
			continue
		}
		if got, err := netnsListeners(fmt.Sprintf("/proc/%d/net", pid)); err != nil || got != "" {
			bad = append(bad, fmt.Sprintf("pool VM %s: [%s] %v", id, got, err))
		} else {
			empty++
		}
	}
	err = errors.Join(errs...)
	pass := err == nil && hostOK && len(bad) == 0
	gwEv := "not checked without -egress"
	if egressOn {
		gwEv = "[" + strings.Join(gwL, " ") + "] (none)"
	}
	ev := fmt.Sprintf("host netns: warmpoold [%s] (at most its 127.0.0.1 one), the gateway %s, others [%s]; "+
		"each session's netns: [%s], %d of %d; each pool VM's: [], %d of %d (with a process to read it through)",
		strings.Join(wpL, " "), gwEv, strings.Join(other, ", "), want, len(sessions)-badSessions, len(sessions), empty, pools)
	if len(bad) > 0 {
		ev += "; not: " + strings.Join(bad, "; ")
	}
	if err != nil {
		ev += "; error: " + clip(err.Error())
	}
	return pass, ev
}

// netnsListeners is the sorted, space-separated listeners of dir's netns.
func netnsListeners(dir string) (string, error) {
	ls, err := readListeners(dir)
	addrs := make([]string, len(ls))
	for i, l := range ls {
		addrs[i] = l.addr
	}
	slices.Sort(addrs)
	return strings.Join(addrs, " "), err
}
