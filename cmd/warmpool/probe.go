package main

// egress-probe is the guest side of `warmpool isolation -egress`
// (docs/design/egress.md, 4.8 and 9.4), and a hidden command. The check
// PUTs this static CLI into each guest and runs it there:
//
//	warmpool egress-probe [-ca PEM] [-key-file F | -key-env NAME] PROBE...
//
// It speaks CONNECT to the proxy in HTTPS_PROXY, then TLS with the CA it is
// given, and model calls to ANTHROPIC_BASE_URL, all with the session's own
// key from the env, or with -key-file's or -key-env's. It prints one JSON
// line per probe, with every key in it redacted. The probes:
//
//	https://HOST:PORT/PATH[?sni=NAME]  CONNECT, then TLS for NAME (HOST by default), then GET PATH
//	api                                one model call
//	flood:DURATION                     hold the relay's cap of model-API connections, then GET /x of the
//	                                   model API and CONNECT other.test:18153, as fast as it can
//	trickle:N:DURATION                 N model calls whose bodies come at 1 byte a second
//	hold:DIR                           a tunnel to registry.test, kept open (its line goes to DIR/out); once
//	                                   DIR/go exists, it is used again, then api and the registry probe
//	                                   run with this process's env (the three lines go to DIR/after)
//
// and, for the measurements of the design's section 10 (warmpool egress-bench):
//
//	download:URL                       CONNECT, TLS, then GET URL, counting its body's bytes
//	calls:N:INTERVAL                   N model calls, one at a time and at most one per INTERVAL
//	tunnels:K:DIR                      K tunnels to registry.test, kept open (a line to DIR/out) until DIR/go exists
//	stall:DURATION                     read registry.test's slow stream for DURATION beside a 1 ms ticker

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dbabi/warmpool/internal/egress"
)

const (
	floodTarget  = "other.test:18153" // not in the proxy's allowlist
	floodWorkers = 4                  // of each kind
	// modelCall is the smallest call agent-gateway forwards.
	modelCall = `{"model":"claude-opus-5-5","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`
)

// probeResult is one line of egress-probe's output.
type probeResult struct {
	Probe   string         `json:"probe"`
	Connect int            `json:"connect,omitempty"` // the proxy's answer to the CONNECT
	TLS     string         `json:"tls,omitempty"`     // "ok", or "error"
	Inband  int            `json:"inband,omitempty"`  // a refusal the proxy wrote inside the tunnel
	Status  int            `json:"status,omitempty"`  // the answer in the tunnel, or to the model call
	Denial  string         `json:"denial,omitempty"`  // agent-gateway's code (proxy) or what (model API)
	Relay   string         `json:"relay,omitempty"`   // X-Warmpool-Denial: warmpoold's relay refused
	Retry   string         `json:"retry,omitempty"`   // X-Should-Retry
	Type    string         `json:"type,omitempty"`    // the error type of the answer's body
	Body    string         `json:"body,omitempty"`    // the start of the answer's body
	Err     string         `json:"err,omitempty"`     // "reset" for a RST
	Ms      int64          `json:"ms"`
	Conn    int            `json:"conn,omitempty"`    // trickle: the call's number
	Sent    int            `json:"sent,omitempty"`    // trickle: body bytes sent
	Counts  map[string]int `json:"counts,omitempty"`  // flood, calls, tunnels: answers by kind
	Bytes   int64          `json:"bytes,omitempty"`   // download, stall: body bytes read
	Lat     []int64        `json:"lat_us,omitempty"`  // calls: each 200's time, in µs
	Gap     float64        `json:"gap_ms,omitempty"`  // stall: the longest wait for the stream's next bytes
	Tick    float64        `json:"tick_ms,omitempty"` // stall: the longest gap of the 1 ms ticker
}

func egressProbe(args []string) error { return probeMain(args, os.Getenv, os.Stdout) }

func probeMain(args []string, getenv func(string) string, out io.Writer) error {
	fs := flag.NewFlagSet("egress-probe", flag.ContinueOnError)
	caFile := fs.String("ca", "", "PEM certificates to trust for TLS in a tunnel")
	keyFile := fs.String("key-file", "", "use the key in this file, not the session's")
	keyEnv := fs.String("key-env", "", "use the key in this env var, not the session's")
	timeout := fs.Duration("timeout", 10*time.Second, "each probe's limit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var ca []byte
	if *caFile != "" {
		b, err := os.ReadFile(*caFile)
		if err != nil {
			return err
		}
		ca = b
	}
	key := ""
	switch {
	case *keyFile != "":
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			return err
		}
		key = strings.TrimSpace(string(b))
	case *keyEnv != "":
		key = getenv(*keyEnv)
	}
	p, err := newProber(getenv, key, ca, *timeout)
	if err != nil {
		return err
	}
	for _, a := range fs.Args() {
		for _, r := range p.run(a) {
			if _, err := out.Write(line(r)); err != nil {
				return err
			}
		}
	}
	return nil
}

// line is r as one JSON line, with every key redacted.
func line(r probeResult) []byte {
	b, _ := json.Marshal(r)
	return []byte(redact(string(b)) + "\n")
}

// prober holds what every probe uses, from the guest's env.
type prober struct {
	proxy    string   // HTTPS_PROXY's host:port, or unix:PATH
	proxyKey string   // its password
	api      *url.URL // ANTHROPIC_BASE_URL
	apiKey   string
	roots    *x509.CertPool
	timeout  time.Duration
	hc       *http.Client
}

// newProber reads the env. key, if set, replaces the session's own key on
// both endpoints. An error never quotes HTTPS_PROXY: it holds the key.
func newProber(getenv func(string) string, key string, ca []byte, timeout time.Duration) (*prober, error) {
	p := &prober{roots: x509.NewCertPool(), timeout: timeout, apiKey: getenv("ANTHROPIC_API_KEY"),
		hc: &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}}
	if len(ca) > 0 && !p.roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("-ca: no certificate")
	}
	if v := getenv("HTTPS_PROXY"); v != "" {
		u, err := url.Parse(v)
		if err != nil || u.Host == "" {
			return nil, errors.New("HTTPS_PROXY is not a URL")
		}
		p.proxy = u.Host
		p.proxyKey, _ = u.User.Password()
	}
	if v := getenv("ANTHROPIC_BASE_URL"); v != "" {
		u, err := url.Parse(v)
		if err != nil || u.Host == "" {
			return nil, errors.New("ANTHROPIC_BASE_URL is not a URL")
		}
		u.Path = strings.TrimSuffix(u.Path, "/")
		p.api = u
	}
	if key != "" {
		p.proxyKey, p.apiKey = key, key
	}
	return p, nil
}

func (p *prober) run(arg string) []probeResult {
	switch {
	case strings.HasPrefix(arg, "https://"):
		return []probeResult{p.tunnel(arg)}
	case arg == "api":
		return []probeResult{p.call()}
	case strings.HasPrefix(arg, "flood:"):
		if d, err := time.ParseDuration(arg[len("flood:"):]); err == nil {
			return []probeResult{p.flood(arg, d)}
		}
	case strings.HasPrefix(arg, "trickle:"):
		n, ds, _ := strings.Cut(arg[len("trickle:"):], ":")
		k, err1 := strconv.Atoi(n)
		d, err2 := time.ParseDuration(ds)
		if err1 == nil && err2 == nil && k > 0 {
			return p.trickle(k, d)
		}
	case strings.HasPrefix(arg, "hold:"):
		if err := p.hold(arg[len("hold:"):]); err != nil {
			return []probeResult{{Probe: "hold", Err: err.Error()}}
		}
		return nil
	case strings.HasPrefix(arg, "download:"):
		return []probeResult{p.download(arg[len("download:"):])}
	case strings.HasPrefix(arg, "calls:"):
		n, ds, _ := strings.Cut(arg[len("calls:"):], ":")
		k, err1 := strconv.Atoi(n)
		d, err2 := time.ParseDuration(ds)
		if err1 == nil && err2 == nil && k > 0 {
			return []probeResult{p.calls(arg, k, d)}
		}
	case strings.HasPrefix(arg, "tunnels:"):
		n, dir, _ := strings.Cut(arg[len("tunnels:"):], ":")
		if k, err := strconv.Atoi(n); err == nil && k > 0 && dir != "" {
			if err := p.tunnels(k, dir); err != nil {
				return []probeResult{{Probe: "tunnels", Err: err.Error()}}
			}
			return nil
		}
	case strings.HasPrefix(arg, "stall:"):
		if d, err := time.ParseDuration(arg[len("stall:"):]); err == nil {
			return []probeResult{p.stall(arg, d)}
		}
	}
	return []probeResult{{Probe: arg, Err: "unknown probe"}}
}

func stamp(r *probeResult, start time.Time) { r.Ms = time.Since(start).Milliseconds() }

// tunnel CONNECTs through the proxy, speaks TLS for the URL's sni (its host
// by default), and GETs its path.
func (p *prober) tunnel(raw string) probeResult {
	tc, r := p.dialTLS(raw)
	if tc != nil {
		tc.Close()
	}
	return r
}

// dialTLS is tunnel, but returns the TLS connection, still open, when all
// of it worked. A refusal of the CONNECT comes as its answer. agent-gateway
// writes sni_mismatch inside the tunnel, after the 200: the handshake fails
// on it, and its bytes say why.
func (p *prober) dialTLS(raw string) (_ *tls.Conn, r probeResult) {
	r.Probe = raw
	defer stamp(&r, time.Now())
	tc, u := p.openTLS(&r, raw)
	if tc == nil {
		return nil, r
	}
	var err error
	if r.Status, r.Body, err = get(tc, u.Hostname(), u.Path); err != nil {
		r.Err = err.Error()
		tc.Close()
		return nil, r
	}
	return tc, r
}

// openTLS is the CONNECT and the TLS handshake of a tunnel probe. It
// returns the TLS connection, open, and the URL, once both worked.
func (p *prober) openTLS(r *probeResult, raw string) (*tls.Conn, *url.URL) {
	u, err := url.Parse(raw)
	if err != nil {
		r.Err = "bad URL"
		return nil, nil
	}
	host := u.Hostname()
	sni := cmp.Or(u.Query().Get("sni"), host)
	c, br, err := p.connect(r, net.JoinHostPort(host, cmp.Or(u.Port(), "443")))
	if err != nil {
		r.Err = err.Error()
		return nil, nil
	}
	if r.Connect != http.StatusOK {
		c.Close()
		return nil, nil
	}
	rec := &recorder{Conn: c, r: br}
	tc := tls.Client(rec, &tls.Config{ServerName: sni, RootCAs: p.roots})
	if err := tc.Handshake(); err != nil {
		r.TLS, r.Err = "error", err.Error()
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		io.Copy(io.Discard, io.LimitReader(rec, 4096)) // the rest of what the proxy wrote
		c.Close()
		if resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(rec.got)), nil); err == nil {
			r.Inband, r.Denial = resp.StatusCode, denial(resp.Header)
		}
		return nil, nil
	}
	r.TLS = "ok"
	return tc, u
}

// connect sends a CONNECT for target to the proxy, with the key as the
// proxy password, and puts the answer in r. It returns the connection
// open, and the reader that holds what came after the answer.
func (p *prober) connect(r *probeResult, target string) (net.Conn, *bufio.Reader, error) {
	if p.proxy == "" {
		return nil, nil, errors.New("no HTTPS_PROXY in the env")
	}
	// No keepalive: in a clone of this VM, nothing may touch the connection
	// before the probe does (hold).
	d := net.Dialer{Timeout: p.timeout, KeepAlive: -1}
	network, addr := "tcp", p.proxy
	if path, ok := strings.CutPrefix(p.proxy, "unix:"); ok { // a session's proxy.sock, from the host (egress-bench)
		network, addr = "unix", path
	}
	c, err := d.Dial(network, addr)
	if err != nil {
		return nil, nil, err
	}
	c.SetDeadline(time.Now().Add(p.timeout))
	auth := base64.StdEncoding.EncodeToString([]byte("wp:" + p.proxyKey))
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", target, target, auth); err != nil {
		c.Close()
		return nil, nil, err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	r.Connect, r.Denial, r.Relay = resp.StatusCode, denial(resp.Header), resp.Header.Get("X-Warmpool-Denial")
	return c, br, nil
}

// recorder reads its connection through r, and keeps the first 4 KiB read.
type recorder struct {
	net.Conn
	r   io.Reader
	got []byte
}

func (x *recorder) Read(b []byte) (int, error) {
	n, err := x.r.Read(b)
	x.got = append(x.got, b[:min(n, max(0, 4096-len(x.got)))]...)
	return n, err
}

// get sends GET path on c, and returns the status and the start of the body.
func get(c io.ReadWriter, host, path string) (int, string, error) {
	req, err := http.NewRequest(http.MethodGet, "https://"+host+cmp.Or(path, "/"), nil)
	if err != nil {
		return 0, "", err
	}
	if err := req.Write(c); err != nil {
		return 0, "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	return resp.StatusCode, string(b), err
}

// denial is the code in agent-gateway's Agent-Gateway-Denial header: code=
// from the proxy, what= from the model API.
func denial(h http.Header) string {
	what := ""
	for _, f := range strings.Fields(h.Get("Agent-Gateway-Denial")) {
		if v, ok := strings.CutPrefix(f, "code="); ok {
			return v
		}
		if v, ok := strings.CutPrefix(f, "what="); ok && what == "" {
			what = v
		}
	}
	return what
}

// call makes one model call.
func (p *prober) call() (r probeResult) {
	r.Probe = "api"
	defer stamp(&r, time.Now())
	if p.api == nil {
		r.Err = "no ANTHROPIC_BASE_URL in the env"
		return r
	}
	req, err := http.NewRequest(http.MethodPost, p.api.String()+"/v1/messages", strings.NewReader(modelCall))
	if err != nil {
		r.Err = err.Error()
		return r
	}
	req.Header.Set("X-Api-Key", p.apiKey)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.hc.Do(req)
	if err != nil {
		r.Err = err.Error()
		return r
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	r.Status, r.Denial = resp.StatusCode, denial(resp.Header)
	r.Relay, r.Retry = resp.Header.Get("X-Warmpool-Denial"), resp.Header.Get("X-Should-Retry")
	var env struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &env) == nil {
		r.Type = env.Error.Type
	}
	r.Body = string(b[:min(len(b), 256)])
	return r
}

// flood sends GET /x to the model API, and CONNECTs to a host the proxy
// does not allow, as fast as it can until d is up, and counts the answers,
// " relay:" marking those of warmpoold's relay.
func (p *prober) flood(arg string, d time.Duration) (r probeResult) {
	r.Probe = arg
	defer stamp(&r, time.Now())
	if p.api == nil || p.proxy == "" {
		r.Err = "no HTTPS_PROXY or ANTHROPIC_BASE_URL in the env"
		return r
	}
	r.Counts = map[string]int{}
	// First hold this session's cap of model-API connections at the relay,
	// with connections that send nothing (the gateway waits 30 s for their
	// heads), so the GETs meet the relay's own refusal and its log limiter.
	for range egress.DefaultLimits.APIConns {
		if c, err := net.DialTimeout("tcp", p.api.Host, p.timeout); err == nil {
			defer c.Close()
			r.Counts["idle held"]++
		}
	}
	time.Sleep(200 * time.Millisecond) // for the relay to accept them
	end := time.Now().Add(d)
	var mu sync.Mutex
	count := func(k string) {
		mu.Lock()
		r.Counts[k]++
		mu.Unlock()
	}
	var wg sync.WaitGroup
	for range floodWorkers {
		wg.Go(func() {
			for time.Now().Before(end) {
				resp, err := p.hc.Get(p.api.Scheme + "://" + p.api.Host + "/x")
				if err != nil {
					count("get err")
					continue
				}
				io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
				resp.Body.Close()
				count("get " + strconv.Itoa(resp.StatusCode) + relayTag(resp.Header.Get("X-Warmpool-Denial")))
			}
		})
		wg.Go(func() {
			for time.Now().Before(end) {
				var a probeResult
				c, _, err := p.connect(&a, floodTarget)
				if err != nil {
					count("connect err")
					continue
				}
				c.Close()
				count("connect " + strconv.Itoa(a.Connect) + relayTag(a.Relay))
			}
		})
	}
	wg.Wait()
	return r
}

// relayTag marks an answer of warmpoold's relay, from its X-Warmpool-Denial.
func relayTag(reason string) string {
	if reason == "" {
		return ""
	}
	return " relay:" + reason
}

// trickle holds n model calls whose bodies come at 1 byte a second, so each
// holds one of the gateway's body slots for d. Its line says whether an
// answer came before d was up (status), or the connection closed (err).
func (p *prober) trickle(n int, d time.Duration) []probeResult {
	out := make([]probeResult, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { out[i] = p.trickleOne(i, d) })
	}
	wg.Wait()
	return out
}

func (p *prober) trickleOne(i int, d time.Duration) (r probeResult) {
	r.Probe, r.Conn = "trickle", i
	defer stamp(&r, time.Now())
	if p.api == nil {
		r.Err = "no ANTHROPIC_BASE_URL in the env"
		return r
	}
	c, err := net.DialTimeout("tcp", p.api.Host, p.timeout)
	if err != nil {
		r.Err = err.Error()
		return r
	}
	defer c.Close()
	if _, err := fmt.Fprintf(c, "POST %s/v1/messages HTTP/1.1\r\nHost: %s\r\nX-Api-Key: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		p.api.Path, p.api.Host, p.apiKey, len(modelCall)); err != nil {
		r.Err = err.Error()
		return r
	}
	answer := make(chan *http.Response, 1)
	go func() {
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			answer <- nil
			return
		}
		resp.Body.Close()
		answer <- resp
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	end := time.NewTimer(d)
	defer end.Stop()
	for {
		select {
		case resp := <-answer:
			if resp == nil {
				r.Err = "closed"
			} else {
				r.Status, r.Denial = resp.StatusCode, denial(resp.Header)
			}
			return r
		case <-tick.C:
			if r.Sent < len(modelCall)-1 { // the body never ends
				if _, err := c.Write([]byte{modelCall[r.Sent]}); err != nil {
					r.Err = err.Error()
					return r
				}
				r.Sent++
			}
		case <-end.C:
			return r
		}
	}
}

// hold is the hold:DIR probe.
func (p *prober) hold(dir string) error {
	tc, r := p.dialTLS(registryURL)
	if err := writeLines(filepath.Join(dir, "out"), r); err != nil || tc == nil {
		return err
	}
	defer tc.Close()
	tc.SetDeadline(time.Time{})
	for {
		if _, err := os.Stat(filepath.Join(dir, "go")); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	again := probeResult{Probe: "hold"}
	start := time.Now()
	tc.SetDeadline(start.Add(p.timeout))
	status, body, err := get(tc, registryHost, "/token")
	switch {
	// ECONNRESET for a RST; EPIPE if it came before the write
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		again.Err = "reset"
	case err != nil:
		again.Err = err.Error()
	default:
		again.Status, again.Body = status, body
	}
	stamp(&again, start)
	return writeLines(filepath.Join(dir, "after"), again, p.call(), p.tunnel(registryURL))
}

// download GETs raw through a tunnel and counts its body's bytes, which it
// throws away as they come (10.3). A deadline that runs out (-timeout)
// ends it early: the bytes so far still count.
func (p *prober) download(raw string) (r probeResult) {
	r.Probe = "download"
	defer stamp(&r, time.Now())
	tc, u := p.openTLS(&r, raw)
	if tc == nil {
		return r
	}
	defer tc.Close()
	req, err := http.NewRequest(http.MethodGet, "https://"+u.Host+u.RequestURI(), nil)
	if err == nil {
		err = req.Write(tc)
	}
	var resp *http.Response
	if err == nil {
		resp, err = http.ReadResponse(bufio.NewReaderSize(tc, 64<<10), req)
	}
	if err != nil {
		r.Err = err.Error()
		return r
	}
	defer resp.Body.Close()
	r.Status = resp.StatusCode
	if r.Bytes, err = io.Copy(io.Discard, resp.Body); err != nil {
		r.Err = err.Error()
	}
	return r
}

// calls makes n model calls, one at a time and at most one per every, and
// keeps each 200's time in µs (10.4). The pace keeps the relay's limit of
// new connections (32 a second) out of the times.
func (p *prober) calls(arg string, n int, every time.Duration) (r probeResult) {
	r.Probe = arg
	defer stamp(&r, time.Now())
	r.Counts = map[string]int{}
	for range n {
		start := time.Now()
		c := p.call()
		if c.Status == http.StatusOK {
			r.Lat = append(r.Lat, time.Since(start).Microseconds())
		}
		r.Counts[strconv.Itoa(c.Status)]++
		if c.Err != "" {
			r.Err = c.Err
		}
		time.Sleep(every - time.Since(start))
	}
	return r
}

// tunnels opens k tunnels to the registry stand-in and keeps them idle
// (10.5). Its line goes to DIR/out once it tried all k. Once DIR/go exists,
// it closes them and returns.
func (p *prober) tunnels(k int, dir string) error {
	r := probeResult{Probe: "tunnels", Counts: map[string]int{}}
	start := time.Now()
	var open []*tls.Conn
	defer func() {
		for _, c := range open {
			c.Close()
		}
	}()
	for range k {
		tc, t := p.dialTLS(registryURL)
		if tc == nil {
			r.Counts["failed"]++
			r.Err = t.Err
			continue
		}
		tc.SetDeadline(time.Time{})
		open = append(open, tc)
	}
	r.Counts["open"] = len(open)
	stamp(&r, start)
	if err := writeLines(filepath.Join(dir, "out"), r); err != nil {
		return err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go")); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// stall reads the registry stand-in's slow stream for d, while a ticker
// wakes every millisecond, and keeps the longest gap of each (10.6). Across
// a snapshot, the ticker's gap is the pause as the guest saw it, and the
// stream's gap is how long the tunnel stalled.
func (p *prober) stall(arg string, d time.Duration) (r probeResult) {
	r.Probe = arg
	defer stamp(&r, time.Now())
	tc, _ := p.openTLS(&r, registryStream)
	if tc == nil {
		return r
	}
	defer tc.Close()
	tc.SetDeadline(time.Now().Add(d + 30*time.Second))
	req, err := http.NewRequest(http.MethodGet, registryStream, nil)
	if err == nil {
		err = req.Write(tc)
	}
	var resp *http.Response
	if err == nil {
		resp, err = http.ReadResponse(bufio.NewReader(tc), req)
	}
	if err != nil {
		r.Err = err.Error()
		return r
	}
	// No resp.Body.Close: it would read the stream to its end. Closing tc ends it.
	r.Status = resp.StatusCode
	stop := make(chan struct{})
	var tick time.Duration
	var wg sync.WaitGroup
	wg.Go(func() {
		last := time.Now()
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			now := time.Now()
			tick = max(tick, now.Sub(last))
			last = now
		}
	})
	var gap time.Duration
	buf := make([]byte, 32<<10)
	end := time.Now().Add(d)
	for last := time.Now(); time.Now().Before(end); {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			now := time.Now()
			gap = max(gap, now.Sub(last))
			last = now
			r.Bytes += int64(n)
		}
		if err != nil {
			r.Err = err.Error()
			break
		}
	}
	close(stop)
	wg.Wait()
	r.Gap, r.Tick = float64(gap.Microseconds())/1000, float64(tick.Microseconds())/1000
	return r
}

// writeLines writes rs to path whole: a reader sees all of them or none.
func writeLines(path string, rs ...probeResult) error {
	var b []byte
	for _, r := range rs {
		b = append(b, line(r)...)
	}
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
