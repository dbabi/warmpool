// Package agentproto is the wire protocol between warmpoold on the host and
// warmpool-agent inside a guest. One request and one response travel over
// one stream connection (a vsock connection in production), each as a single
// JSON object followed by a newline. A connection per request keeps the
// protocol stateless, which matters because snapshot restore breaks every
// open vsock connection.
package agentproto

import (
	"bufio"
	"encoding/base64"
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

// MaxError caps the error text Call keeps from a reply; the rest is cut.
// The agent's errors are short, but one can quote a request's argv[0] or
// path, and a subverted agent can send 48 MiB of bytes that are not UTF-8,
// which decode to 144 MiB of U+FFFD that the API would send back.
const MaxError = 64 << 10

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
	Path string  `json:"path,omitempty"`
	Data []byte  `json:"data,omitempty"`
	Mode *uint32 `json:"mode,omitempty"` // put: nil keeps an existing regular file's mode, else 0644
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

// Write encodes v as one line. It does not escape <, > and & (nothing here
// reaches a browser): escaped, each would take 6 bytes, and an exec request
// could outgrow the API body it came from (see api.MaxJSON).
func Write(w io.Writer, v any) error {
	if r, ok := v.(*Response); ok {
		return writeResponse(w, r)
	}
	enc := json.NewEncoder(maxWriter{w})
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// maxWriter refuses a write over MaxMessage. Encoder.Encode writes the
// whole line in one call, so nothing is sent when the line is too large.
type maxWriter struct{ w io.Writer }

func (m maxWriter) Write(p []byte) (int, error) {
	if len(p) > MaxMessage {
		return 0, ErrTooLarge
	}
	return m.w.Write(p)
}

// writeResponse streams the byte fields as base64 rather than building the
// line in memory. The agent is PID 1 of a small guest, and encoding/json's
// copies (a base64 temporary, a growing buffer, then the line) cost several
// times a 16 MiB get or 8+8 MiB of exec output there.
func writeResponse(w io.Writer, r *Response) error {
	rest := *r
	rest.Stdout, rest.Stderr, rest.Data = nil, nil, nil
	head, err := json.Marshal(&rest) // {"exit_code":...}
	if err != nil {
		return err
	}
	fields := []struct {
		name string
		b    []byte
	}{{"stdout", r.Stdout}, {"stderr", r.Stderr}, {"data", r.Data}}
	n := len(head) + 1
	for _, f := range fields {
		if len(f.b) > 0 {
			n += len(`"":"",`) + len(f.name) + base64.StdEncoding.EncodedLen(len(f.b))
		}
	}
	if n > MaxMessage {
		return ErrTooLarge
	}
	bw := bufio.NewWriterSize(w, 64<<10)
	_ = bw.WriteByte('{')
	for _, f := range fields {
		if len(f.b) == 0 {
			continue // omitempty, as in Response
		}
		_, _ = bw.WriteString(`"` + f.name + `":"`)
		enc := base64.NewEncoder(base64.StdEncoding, bw)
		_, _ = enc.Write(f.b)
		_ = enc.Close()
		_, _ = bw.WriteString(`",`)
	}
	_, _ = bw.Write(head[1:])
	_ = bw.WriteByte('\n')
	return bw.Flush() // bufio errors are sticky: Flush reports the first
}

// Read decodes one line into v. It never buffers past MaxMessage, and
// ReadBytes's copy into a right-sized slice peaks at 2x the line.
func Read(r io.Reader, v any) error {
	line, err := bufio.NewReaderSize(io.LimitReader(r, MaxMessage+1), 64<<10).ReadBytes('\n')
	switch {
	case len(line) > MaxMessage:
		return ErrTooLarge
	case errors.Is(err, io.EOF) && len(line) > 0:
		return fmt.Errorf("agentproto: truncated message: %w", io.ErrUnexpectedEOF)
	case err != nil:
		return err
	}
	return json.Unmarshal(line, v)
}

// Call sends req over rw and reads the response. A response over the
// agent's limits is an error: the guest is not trusted, and the host's
// copies of a reply grow with its size.
func Call(rw io.ReadWriter, req *Request) (*Response, error) {
	if err := Write(rw, req); err != nil {
		return nil, fmt.Errorf("send %s: %w", req.Op, err)
	}
	var resp Response
	if err := Read(rw, &resp); err != nil {
		return nil, fmt.Errorf("recv %s: %w", req.Op, err)
	}
	if len(resp.Stdout) > MaxOutput || len(resp.Stderr) > MaxOutput || len(resp.Data) > MaxFile {
		return nil, fmt.Errorf("recv %s: agentproto: reply over MaxOutput or MaxFile", req.Op)
	}
	if len(resp.Error) > MaxError {
		// The concatenation copies, so the cut text does not pin the rest.
		resp.Error = resp.Error[:MaxError] + " [truncated]"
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
