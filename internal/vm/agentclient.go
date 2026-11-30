package vm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

// callAgent sends one request to the guest agent on a fresh connection
// through Firecracker's hybrid vsock: connect to the Unix socket, send
// "CONNECT <port>\n", expect "OK <hostport>\n", then the request. ctx
// bounds all of it, the handshake included: a frozen guest never answers
// the CONNECT, and Destroy cancels in-flight calls to get past them.
//
// A call cut short by ctx fails with ctx's error (context.DeadlineExceeded
// or context.Canceled), so callers can tell a timeout from a broken guest.
func callAgent(ctx context.Context, udsPath string, req *agentproto.Request) (*agentproto.Response, error) {
	resp, err := dialAndCall(ctx, udsPath, req)
	var re *agentproto.RemoteError
	if err == nil || errors.As(err, &re) {
		return resp, err
	}
	if cerr := ctx.Err(); cerr != nil {
		return nil, fmt.Errorf("%w: %w", cerr, err)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		// The conn deadline is ctx's, and it can fire just before ctx's timer.
		return nil, fmt.Errorf("%w: %w", context.DeadlineExceeded, err)
	}
	return nil, err
}

func dialAndCall(ctx context.Context, udsPath string, req *agentproto.Request) (*agentproto.Response, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", udsPath)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()
	if _, err := fmt.Fprintf(c, "CONNECT %d\n", agentproto.Port); err != nil {
		return nil, err
	}
	// Read byte by byte: a buffered reader could swallow the response that
	// follows the handshake line.
	var line []byte
	b := make([]byte, 1)
	for len(line) < 64 {
		if _, err := c.Read(b); err != nil {
			return nil, fmt.Errorf("vsock handshake: %w", err)
		}
		if b[0] == '\n' {
			break
		}
		line = append(line, b[0])
	}
	if !strings.HasPrefix(string(line), "OK ") {
		return nil, fmt.Errorf("vsock handshake: %q", line)
	}
	return agentproto.Call(c, req)
}

// waitAgent pings until the agent answers or ctx ends.
func waitAgent(ctx context.Context, udsPath string, every time.Duration) error {
	var last error
	for {
		pctx, cancel := context.WithTimeout(ctx, time.Second)
		_, err := callAgent(pctx, udsPath, &agentproto.Request{Op: agentproto.OpPing})
		cancel()
		if err == nil {
			return nil
		}
		last = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("agent not ready: %w (last error: %v)", ctx.Err(), last)
		case <-time.After(every):
		}
	}
}
