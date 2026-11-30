package vm

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

// dialAgent opens a stream to the guest agent through Firecracker's hybrid
// vsock: connect to the Unix socket, send "CONNECT <port>\n", expect
// "OK <hostport>\n".
func dialAgent(ctx context.Context, udsPath string) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", udsPath)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	if _, err := fmt.Fprintf(c, "CONNECT %d\n", agentproto.Port); err != nil {
		c.Close()
		return nil, err
	}
	// Read byte by byte: a buffered reader could swallow the response that
	// follows the handshake line.
	var line []byte
	b := make([]byte, 1)
	for len(line) < 64 {
		if _, err := c.Read(b); err != nil {
			c.Close()
			return nil, fmt.Errorf("vsock handshake: %w", err)
		}
		if b[0] == '\n' {
			break
		}
		line = append(line, b[0])
	}
	if !strings.HasPrefix(string(line), "OK ") {
		c.Close()
		return nil, fmt.Errorf("vsock handshake: %q", line)
	}
	_ = c.SetDeadline(time.Time{})
	return c, nil
}

// callAgent sends one request on a fresh connection.
func callAgent(ctx context.Context, udsPath string, req *agentproto.Request) (*agentproto.Response, error) {
	c, err := dialAgent(ctx, udsPath)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()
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

