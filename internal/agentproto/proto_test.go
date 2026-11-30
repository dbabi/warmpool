package agentproto

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	in := Request{Op: OpExec, Argv: []string{"echo", "hi"}, Stdin: []byte{0, 1, 2, '\n'}, TimeoutMS: 5}
	if err := Write(&buf, &in); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(buf.Bytes(), []byte("\n")) || bytes.Count(buf.Bytes(), []byte("\n")) != 1 {
		t.Fatalf("want one line, got %q", buf.String())
	}
	var out Request
	if err := Read(&buf, &out); err != nil {
		t.Fatal(err)
	}
	if out.Op != in.Op || strings.Join(out.Argv, " ") != "echo hi" || !bytes.Equal(out.Stdin, in.Stdin) || out.TimeoutMS != 5 {
		t.Fatalf("mismatch: %+v", out)
	}
}

func TestReadLongLine(t *testing.T) {
	// Larger than the bufio buffer, smaller than MaxMessage.
	data := bytes.Repeat([]byte("x"), 300<<10)
	var buf bytes.Buffer
	if err := Write(&buf, &Request{Op: OpPut, Data: data}); err != nil {
		t.Fatal(err)
	}
	var out Request
	if err := Read(&buf, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Data, data) {
		t.Fatal("data mismatch")
	}
}

func TestReadTooLarge(t *testing.T) {
	r := io.MultiReader(strings.NewReader(`{"op":"`), bytes.NewReader(bytes.Repeat([]byte("a"), MaxMessage+10)))
	var out Request
	if err := Read(r, &out); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
}

func TestWriteTooLarge(t *testing.T) {
	err := Write(io.Discard, &Request{Op: OpPut, Data: make([]byte, MaxMessage)})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
}

func TestResponseRoundTrip(t *testing.T) {
	// writeResponse streams the byte fields; the result must decode to the
	// same Response, whichever fields are set.
	big := bytes.Repeat([]byte{0, 0xff, 'x', '"'}, 100<<10)
	for _, in := range []Response{
		{},
		{ExitCode: 3, Stdout: []byte("out"), Stderr: []byte{0xff, '\n'}, Truncated: true, TimedOut: true},
		{Data: big},
		{Error: `nope <&> "x"`, ExitCode: -1, Stderr: big},
		{Stdout: big, Stderr: []byte{}, Data: []byte("d")},
	} {
		var buf bytes.Buffer
		if err := Write(&buf, &in); err != nil {
			t.Fatal(err)
		}
		if bytes.Count(buf.Bytes(), []byte("\n")) != 1 {
			t.Fatalf("want one line, got %.100q", buf.String())
		}
		var out Response
		if err := Read(&buf, &out); err != nil {
			t.Fatal(err)
		}
		if out.Error != in.Error || out.ExitCode != in.ExitCode || out.Truncated != in.Truncated || out.TimedOut != in.TimedOut ||
			!bytes.Equal(out.Stdout, in.Stdout) || !bytes.Equal(out.Stderr, in.Stderr) || !bytes.Equal(out.Data, in.Data) {
			t.Fatalf("round trip of %.100v gave %.100v", in, out)
		}
	}
}

func TestWriteResponseTooLarge(t *testing.T) {
	var buf bytes.Buffer
	err := Write(&buf, &Response{Stdout: make([]byte, MaxMessage/4*3)})
	if !errors.Is(err, ErrTooLarge) || buf.Len() != 0 {
		t.Fatalf("want ErrTooLarge and nothing written, got %v and %d bytes", err, buf.Len())
	}
}

func TestWriteKeepsHTML(t *testing.T) {
	// The API's size arithmetic (api.MaxJSON) assumes <, > and & stay one
	// byte each.
	var buf bytes.Buffer
	if err := Write(&buf, &Request{Op: OpExec, Argv: []string{"<&>"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"<&>"`) {
		t.Fatalf("escaped: %s", buf.String())
	}
}

func TestCallRejectsOversizedReply(t *testing.T) {
	for _, resp := range []Response{
		{Stdout: make([]byte, MaxOutput+1)},
		{Stderr: make([]byte, MaxOutput+1)},
		{Data: make([]byte, MaxFile+1)},
	} {
		c, s := net.Pipe()
		go func() {
			defer s.Close()
			var req Request
			if Read(s, &req) == nil {
				_ = Write(s, &resp)
			}
		}()
		if _, err := Call(c, &Request{Op: OpGet}); err == nil || !strings.Contains(err.Error(), "MaxOutput or MaxFile") {
			t.Fatalf("want a limits error, got %v", err)
		}
		c.Close()
	}
}

func TestCallCutsLongError(t *testing.T) {
	// A subverted agent's raw 0xFF bytes decode to three times as much
	// U+FFFD. Call keeps MaxError bytes of the error.
	c, s := net.Pipe()
	defer c.Close()
	go func() {
		defer s.Close()
		var req Request
		if Read(s, &req) == nil {
			_, _ = io.WriteString(s, `{"error":"`+strings.Repeat("\xff", 1<<20)+`","exit_code":0}`+"\n")
		}
	}()
	_, err := Call(c, &Request{Op: OpGet})
	var re *RemoteError
	if !errors.As(err, &re) {
		t.Fatalf("want a RemoteError, got %.100v", err)
	}
	if len(re.Msg) != MaxError+len(" [truncated]") || !strings.HasSuffix(re.Msg, " [truncated]") {
		t.Fatalf("kept %d bytes of the error: %.100q", len(re.Msg), re.Msg)
	}
}

func TestMaxFileFits(t *testing.T) {
	// A full-size put request or get response, base64 and all, fits in one
	// message.
	data := bytes.Repeat([]byte{0xff}, MaxFile)
	mode := uint32(0o644)
	for _, v := range []any{&Request{Op: OpPut, Path: "/x", Data: data, Mode: &mode}, &Response{Data: data}} {
		if err := Write(io.Discard, v); err != nil {
			t.Fatalf("%T: %v", v, err)
		}
	}
}

func TestReadTruncated(t *testing.T) {
	var out Request
	if err := Read(strings.NewReader(`{"op":"ping"`), &out); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("want ErrUnexpectedEOF, got %v", err)
	}
	if err := Read(strings.NewReader(""), &out); !errors.Is(err, io.EOF) {
		t.Fatalf("want EOF, got %v", err)
	}
}

func TestCallRemoteError(t *testing.T) {
	c, s := net.Pipe()
	defer c.Close()
	go func() {
		defer s.Close()
		var req Request
		if err := Read(s, &req); err != nil {
			return
		}
		_ = Write(s, &Response{Error: "nope " + string(req.Op)})
	}()
	resp, err := Call(c, &Request{Op: OpGet, Path: "/x"})
	var re *RemoteError
	if !errors.As(err, &re) || re.Msg != "nope get" || resp == nil {
		t.Fatalf("want RemoteError, got %v %v", resp, err)
	}
}

func TestPutModeZeroSurvivesTheWire(t *testing.T) {
	zero := uint32(0)
	var buf bytes.Buffer
	if err := Write(&buf, &Request{Op: OpPut, Path: "/x", Mode: &zero}); err != nil {
		t.Fatal(err)
	}
	var got Request
	if err := Read(&buf, &got); err != nil {
		t.Fatal(err)
	}
	if got.Mode == nil || *got.Mode != 0 {
		t.Fatalf("mode 0 lost on the wire: %v", got.Mode)
	}
	buf.Reset()
	_ = Write(&buf, &Request{Op: OpPut, Path: "/x"})
	got = Request{}
	_ = Read(&buf, &got)
	if got.Mode != nil {
		t.Fatalf("no mode came back as %v", *got.Mode)
	}
}
