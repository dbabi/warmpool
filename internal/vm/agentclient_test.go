package vm

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

// fakeVsock mimics Firecracker's hybrid vsock UDS: it answers the CONNECT
// line, then serves one agentproto request per connection. Before ready is
// closed it drops connections like Firecracker does when nothing listens.
func fakeVsock(t *testing.T, ready chan struct{}) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "warmpool-vs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	p := filepath.Join(dir, "v.sock")
	l, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 64)
				n, _ := c.Read(buf)
				if string(buf[:n]) != "CONNECT 52\n" {
					return
				}
				select {
				case <-ready:
				default:
					return
				}
				_, _ = c.Write([]byte("OK 1073741824\n"))
				var req agentproto.Request
				if agentproto.Read(c, &req) != nil {
					return
				}
				_ = agentproto.Write(c, &agentproto.Response{Stdout: []byte(string(req.Op))})
			}(c)
		}
	}()
	return p
}

func TestCallAgent(t *testing.T) {
	ready := make(chan struct{})
	close(ready)
	p := fakeVsock(t, ready)
	resp, err := callAgent(context.Background(), p, &agentproto.Request{Op: agentproto.OpExec})
	if err != nil || string(resp.Stdout) != "exec" {
		t.Fatalf("%v %+v", err, resp)
	}
}

func TestWaitAgent(t *testing.T) {
	ready := make(chan struct{})
	p := fakeVsock(t, ready)
	go func() { time.Sleep(30 * time.Millisecond); close(ready) }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := waitAgent(ctx, p, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	if err := waitAgent(ctx2, filepath.Join(t.TempDir(), "missing"), time.Millisecond); err == nil {
		t.Fatal("want timeout")
	}
}

// silentVsock accepts connections and reads from them but never writes:
// a frozen guest (ok false) never completes the handshake, and a stuck
// agent (ok true) answers it but never replies to the request.
func silentVsock(t *testing.T, ok bool) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "v.sock")
	l, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			if ok {
				_, _ = c.Write([]byte("OK 1073741824\n"))
			}
			go func() { defer c.Close(); _, _ = io.Copy(io.Discard, c) }()
		}
	}()
	return p
}

// deadlineOnly reports a deadline but never ends, like a ctx whose timer
// has not fired yet when the conn deadline (the same instant) does.
type deadlineOnly struct {
	context.Context
	dl time.Time
}

func (d deadlineOnly) Deadline() (time.Time, bool) { return d.dl, true }

func TestCallAgentEndsWithCtx(t *testing.T) {
	for _, answer := range []bool{false, true} {
		p := silentVsock(t, answer)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		time.AfterFunc(50*time.Millisecond, cancel)
		start := time.Now()
		_, err := callAgent(ctx, p, &agentproto.Request{Op: agentproto.OpPing})
		if !errors.Is(err, context.Canceled) || time.Since(start) > 10*time.Second {
			t.Fatalf("handshake answered=%v: cancel gave %v after %v", answer, err, time.Since(start))
		}

		ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
		_, err = callAgent(ctx, p, &agentproto.Request{Op: agentproto.OpPing})
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("handshake answered=%v: deadline gave %v", answer, err)
		}

		dctx := deadlineOnly{context.Background(), time.Now().Add(50 * time.Millisecond)}
		if _, err = callAgent(dctx, p, &agentproto.Request{Op: agentproto.OpPing}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("handshake answered=%v: conn deadline before ctx gave %v", answer, err)
		}
	}
}
