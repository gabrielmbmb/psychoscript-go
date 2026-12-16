package wasm

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
)

const FrameLimit = 1 << 20

var (
	ErrProtocol  = errors.New("invalid bridge protocol")
	ErrFrameSize = errors.New("input frame size limit exceeded")
)

// Limits are the budgets enforced by the interpreter, not by the Go owner.
type Limits struct {
	Steps  uint64 `json:"steps"`
	Heap   uint64 `json:"heap"`
	Source int    `json:"source"`
	Output int    `json:"output"`
	Logs   int    `json:"logs"`
	Depth  int    `json:"depth"`
	Calls  int    `json:"calls"`
}

type compileRequest struct {
	Source         string `json:"source"`
	MaxSourceBytes int    `json:"max_source_bytes"`
}

type Start struct {
	Source string `json:"source"`
	RunOptions
}

// Binding describes one host global or namespace entry. Namespace is nil for
// a callable function and non-nil for an object of nested bindings.
type Binding struct {
	Name      string    `json:"name"`
	Namespace []Binding `json:"namespace,omitempty"`
}

type RunOptions struct {
	Run     string    `json:"run"`
	Globals []Binding `json:"globals,omitempty"`
	Limits  Limits    `json:"limits"`
}

// Request represents one externally tagged message (see docs/abi.md).
// The zero value polls the existing program.
type Request struct {
	Start   *Start
	Run     *RunOptions
	compile *compileRequest
	replies inputFrame
}

// Most frames are contiguous. For large callback replies, keep the validated
// JSON in its original Go allocation and join the parts in guest memory.
type inputFrame struct {
	parts [][]byte
	tail  []byte
}

func (f inputFrame) size() int {
	n := len(f.tail)
	for _, part := range f.parts {
		n += len(part)
	}
	return n
}

func (f inputFrame) copyTo(dst []byte) int {
	n := 0
	for _, part := range f.parts {
		n += copy(dst[n:], part)
	}
	return n + copy(dst[n:], f.tail)
}

var poll = inputFrame{tail: []byte(`"poll"`)}

func (r Request) encode() (inputFrame, error) {
	if r.replies.tail != nil {
		return r.replies, nil
	}
	switch {
	case r.Start != nil:
		return encodeRequest(struct {
			Start *Start `json:"start"`
		}{r.Start})
	case r.Run != nil:
		return encodeRequest(struct {
			Run *RunOptions `json:"run"`
		}{r.Run})
	case r.compile != nil:
		return encodeRequest(struct {
			Compile *compileRequest `json:"compile"`
		}{r.compile})
	default:
		return poll, nil
	}
}

func encodeRequest(req any) (inputFrame, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return inputFrame{}, fmt.Errorf("%w: cannot encode request", ErrProtocol)
	}
	return inputFrame{tail: b}, nil
}

type Status string

const (
	compiled Status = "compiled"
	Ready    Status = "ready"
	Waiting  Status = "waiting"
	Done     Status = "done"
	Failed   Status = "failed"
)

type Call struct {
	ID   uint64         `json:"id,string"`
	Name string         `json:"name"`
	Arg  jsontext.Value `json:"arg"`
}

type Diagnostic struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Code    string `json:"code"`
	Line    uint32 `json:"line"`
	Column  uint32 `json:"column"`
}

type Response struct {
	Status    Status         `json:"status"`
	Calls     []Call         `json:"calls"`
	Value     jsontext.Value `json:"value"`
	Logs      []string       `json:"logs"`
	Truncated bool           `json:"truncated"`
	Error     *Diagnostic    `json:"error"`
}

var strictResponse = json.RejectUnknownMembers(true)

// Reuse only the destination struct. The decoded fields are transferred to
// the caller and must never be merged into a subsequent frame.
func (r *Response) decode(frame []byte) (Response, error) {
	*r = Response{}
	if len(frame) > FrameLimit || json.Unmarshal(frame, r, strictResponse) != nil || !r.valid() {
		// Never reflect untrusted frame bytes in an error.
		return Response{}, fmt.Errorf("%w: invalid response", ErrProtocol)
	}
	return *r, nil
}

func (r Response) valid() bool {
	switch r.Status {
	case compiled:
		return r.Value == nil && r.Error == nil && r.Calls == nil && r.Logs == nil && !r.Truncated
	case Done:
		return r.Value != nil && r.Error == nil && r.Calls == nil
	case Failed:
		if r.Value != nil || r.Error == nil || r.Calls != nil {
			return false
		}
		switch r.Error.Kind {
		case "protocol", "budget", "compile", "js", "host", "trap":
			return true
		}
	case Ready, Waiting:
		if r.Calls == nil || r.Value != nil || r.Error != nil || r.Logs != nil || r.Truncated {
			return false
		}
		for _, c := range r.Calls {
			if c.ID == 0 || c.Name == "" || c.Arg == nil {
				return false
			}
		}
		return true
	}
	return false
}
