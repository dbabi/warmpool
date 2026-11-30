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

func TestMaxFileFits(t *testing.T) {
	// A full-size put request or get response, base64 and all, fits in one
	// message.
	data := bytes.Repeat([]byte{0xff}, MaxFile)
	for _, v := range []any{&Request{Op: OpPut, Path: "/x", Data: data, Mode: 0o644}, &Response{Data: data}} {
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
