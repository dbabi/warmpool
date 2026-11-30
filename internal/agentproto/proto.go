// Package agentproto is the wire protocol between warmpoold on the host and
// warmpool-agent inside a guest. One request and one response travel over
// one stream connection (a vsock connection in production), each as a single
// JSON object followed by a newline. A connection per request keeps the
// protocol stateless, which matters because snapshot restore breaks every
// open vsock connection.
package agentproto

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Port is the vsock port the guest agent listens on.
const Port = 52

// MaxMessage caps one encoded message. []byte fields are base64 in JSON, so
// the payload limit is about 3/4 of this.
const MaxMessage = 48 << 20

// MaxOutput caps captured stdout and stderr per stream.
const MaxOutput = 8 << 20

// MaxFile caps the data of one put or get. Base64 makes it 4/3 larger on
// the wire, which still fits in MaxMessage.
const MaxFile = 16 << 20

// Op names a request type.
type Op string

// Request operations.
const (
	OpPing Op = "ping"
	OpInit Op = "init"
	OpExec Op = "exec"
	OpPut  Op = "put"
	OpGet  Op = "get"
)

// Request is sent host -> guest.
type Request struct {
	Op Op `json:"op"`

	// init: wall clock to set and entropy to mix into the guest RNG. Clones
	// of one snapshot share RNG state and a stale clock until this runs.
	UnixNano int64  `json:"unix_nano,omitempty"`
	Entropy  []byte `json:"entropy,omitempty"`

	// exec
	Argv      []string `json:"argv,omitempty"`
	Env       []string `json:"env,omitempty"`
	Dir       string   `json:"dir,omitempty"`
	Stdin     []byte   `json:"stdin,omitempty"`
	TimeoutMS int      `json:"timeout_ms,omitempty"`

	// put, get
	Path string `json:"path,omitempty"`
	Data []byte `json:"data,omitempty"`
	Mode uint32 `json:"mode,omitempty"`
}

// Response is sent guest -> host.
type Response struct {
	Error string `json:"error,omitempty"`

	// exec
	ExitCode  int    `json:"exit_code"`
	Stdout    []byte `json:"stdout,omitempty"`
	Stderr    []byte `json:"stderr,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`

	// get
	Data []byte `json:"data,omitempty"`
}

// ErrTooLarge is returned when a message exceeds MaxMessage.
var ErrTooLarge = errors.New("agentproto: message too large")

// Write encodes v as one line.
func Write(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b)+1 > MaxMessage {
		return ErrTooLarge
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}

// Read decodes one line into v. It never buffers past MaxMessage.
func Read(r io.Reader, v any) error {
	br := bufio.NewReaderSize(io.LimitReader(r, MaxMessage+1), 64<<10)
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > MaxMessage {
			return ErrTooLarge
		}
		if err == nil {
			break
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(line) > 0 {
			return fmt.Errorf("agentproto: truncated message: %w", io.ErrUnexpectedEOF)
		}
		return err
	}
	return json.Unmarshal(line, v)
}

// Call sends req over rw and reads the response.
func Call(rw io.ReadWriter, req *Request) (*Response, error) {
	if err := Write(rw, req); err != nil {
		return nil, fmt.Errorf("send %s: %w", req.Op, err)
	}
	var resp Response
	if err := Read(rw, &resp); err != nil {
		return nil, fmt.Errorf("recv %s: %w", req.Op, err)
	}
	if resp.Error != "" {
		return &resp, &RemoteError{Op: req.Op, Msg: resp.Error}
	}
	return &resp, nil
}

// RemoteError is an error reported by the agent.
type RemoteError struct {
	Op  Op
	Msg string
}

func (e *RemoteError) Error() string { return fmt.Sprintf("agent %s: %s", e.Op, e.Msg) }
