// Package client is a small Go client for the warmpoold API.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dbabi/warmpool/internal/egress"
	"github.com/dbabi/warmpool/internal/service"
)

// Client talks to warmpoold.
type Client struct {
	hc   *http.Client
	base string
}

// New dials addr: a Unix socket path, or host:port for the TCP listener.
func New(addr string) *Client {
	if strings.HasPrefix(addr, "/") {
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", addr)
			},
			MaxIdleConnsPerHost: 64,
		}
		return &Client{hc: &http.Client{Transport: tr}, base: "http://localhost"}
	}
	return &Client{hc: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}, base: "http://" + addr}
}

// Error is a non-2xx API answer.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return fmt.Sprintf("warmpoold: %d: %s", e.Status, e.Msg) }

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return &Error{resp.StatusCode, e.Error}
	}
	switch o := out.(type) {
	case nil:
	case *[]byte:
		*o = data
	default:
		return json.Unmarshal(data, out)
	}
	return nil
}

func jsonBody(v any) io.Reader {
	b, _ := json.Marshal(v)
	return bytes.NewReader(b)
}

// Create starts a session.
func (c *Client) Create(ctx context.Context, template string, mode service.Mode) (*service.Session, error) {
	var s service.Session
	err := c.do(ctx, "POST", "/v1/sessions", jsonBody(map[string]any{"template": template, "mode": mode}), &s)
	return &s, err
}

// Get returns a session with current machine info.
func (c *Client) Get(ctx context.Context, id string) (*service.Session, error) {
	var s service.Session
	err := c.do(ctx, "GET", "/v1/sessions/"+url.PathEscape(id), nil, &s)
	return &s, err
}

// Exec runs argv in a session. Stdin, stdout and stderr keep their exact
// bytes: whatever is not UTF-8 travels base64-encoded in stdin_b64,
// stdout_b64 and stderr_b64, since a JSON string carries only UTF-8.
func (c *Client) Exec(ctx context.Context, id string, r service.ExecRequest) (*service.ExecResult, error) {
	// json.Marshal would turn bytes that are not UTF-8 into U+FFFD; only stdin
	// has an exact form (stdin_b64), so refuse the rest instead.
	for _, f := range [][]string{r.Argv, r.Env, {r.Dir}} {
		for _, v := range f {
			if !utf8.ValidString(v) {
				return nil, fmt.Errorf("exec: argv, env and dir must be UTF-8, got %q", v)
			}
		}
	}
	req := struct {
		service.ExecRequest
		StdinB64 []byte `json:"stdin_b64,omitempty"`
	}{ExecRequest: r}
	if !utf8.ValidString(r.Stdin) {
		req.Stdin, req.StdinB64 = "", []byte(r.Stdin)
	}
	var res struct {
		service.ExecResult
		StdoutB64 []byte `json:"stdout_b64"`
		StderrB64 []byte `json:"stderr_b64"`
	}
	err := c.do(ctx, "POST", "/v1/sessions/"+url.PathEscape(id)+"/exec", jsonBody(req), &res)
	if res.StdoutB64 != nil {
		res.Stdout = string(res.StdoutB64)
	}
	if res.StderrB64 != nil {
		res.Stderr = string(res.StderrB64)
	}
	return &res.ExecResult, err
}

// Sh runs a shell command and returns stdout, failing on a nonzero exit.
func (c *Client) Sh(ctx context.Context, id, script string) (string, error) {
	r, err := c.Exec(ctx, id, service.ExecRequest{Argv: []string{"sh", "-c", script}, TimeoutMS: 120000})
	if err != nil {
		return "", err
	}
	if r.ExitCode != 0 {
		return r.Stdout, fmt.Errorf("exit %d: %s", r.ExitCode, strings.TrimSpace(r.Stderr))
	}
	return r.Stdout, nil
}

// PutFile writes a file.
func (c *Client) PutFile(ctx context.Context, id, path string, data []byte) error {
	return c.do(ctx, "PUT", "/v1/sessions/"+url.PathEscape(id)+"/files?path="+url.QueryEscape(path), bytes.NewReader(data), nil)
}

// GetFile reads a file.
func (c *Client) GetFile(ctx context.Context, id, path string) ([]byte, error) {
	var b []byte
	err := c.do(ctx, "GET", "/v1/sessions/"+url.PathEscape(id)+"/files?path="+url.QueryEscape(path), nil, &b)
	return b, err
}

// Snapshot saves a session as a template.
func (c *Client) Snapshot(ctx context.Context, id, template string) error {
	return c.do(ctx, "POST", "/v1/sessions/"+url.PathEscape(id)+"/snapshot", jsonBody(map[string]string{"template": template}), nil)
}

// Destroy tears a session down.
func (c *Client) Destroy(ctx context.Context, id string) error {
	return c.do(ctx, "DELETE", "/v1/sessions/"+url.PathEscape(id), nil, nil)
}

// PoolStats is one template's warm pool in GET /v1/stats.
type PoolStats struct {
	Target, Ready, Inflight int
	Hits, Misses            uint64
}

// Stats is GET /v1/stats. Pool is the default template's pool; Pools has
// every template's (absent from a daemon older than #8).
type Stats struct {
	Pool     PoolStats            `json:"pool"`
	Pools    map[string]PoolStats `json:"pools"`
	VMs      VMStats              `json:"vms"`
	Sessions int                  `json:"sessions"`
	Egress   *EgressStats         `json:"egress"` // with -egress-gateway only
}

// EgressStats is the egress block of GET /v1/stats.
type EgressStats struct {
	Gateway egress.Status `json:"gateway"`
	Relay   egress.Stats  `json:"relay"`
}

// VMStats is the daemon's VM budget in GET /v1/stats.
type VMStats struct {
	Budget, Free, Waiting int
}

// Stats returns daemon counters.
func (c *Client) Stats(ctx context.Context) (*Stats, error) {
	var s Stats
	return &s, c.do(ctx, "GET", "/v1/stats", nil, &s)
}

// WaitPoolFull polls until the warm pool is at target.
func (c *Client) WaitPoolFull(ctx context.Context) error {
	for {
		s, err := c.Stats(ctx)
		if err != nil {
			return err
		}
		if s.Pool.Ready >= s.Pool.Target {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}
