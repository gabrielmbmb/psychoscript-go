package wasm

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"strconv"
)

// Replies belongs to one scheduler. Reuse its JSON decoder and frame storage
// across exchanges; no callback gets access to either.
type Replies struct {
	frame   []byte
	parts   [][]byte
	input   bytes.Buffer
	decoder jsontext.Decoder
}

// Add appends one completion. IDs are decimal strings checked on receipt.
// Validation permits copying raw JSON without a second parse by the encoder.
// A nil or malformed value rejects only this promise, not the whole batch.
func (r *Replies) Add(id uint64, value jsontext.Value, maxDepth int) {
	if value == nil || !r.validResult(value, maxDepth) {
		r.AddError(id, "", "", nil)
		return
	}
	if len(r.frame) == 0 {
		r.frame = append(r.frame, `{"resolve":[`...)
	} else {
		r.frame = append(r.frame, ',')
	}
	r.frame = append(r.frame, `{"ok":{"id":"`...)
	r.frame = strconv.AppendUint(r.frame, id, 10)
	r.frame = append(r.frame, `","value":`...)
	// Small values are cheaper to append inline. Large ones go directly
	// from the callback's transferred slice into the guest input slot.
	if len(value) >= 4096 {
		r.parts = append(r.parts, r.frame, value)
		r.frame = nil
	} else {
		r.frame = append(r.frame, value...)
	}
	r.frame = append(r.frame, '}', '}')
}

// AddError appends one failed completion. Empty kind and message fields use
// the binding's generic rejection.
func (r *Replies) AddError(id uint64, kind, message string, suggestions []string) {
	if len(r.frame) == 0 {
		r.frame = append(r.frame, `{"resolve":[`...)
	} else {
		r.frame = append(r.frame, ',')
	}
	r.frame = append(r.frame, `{"error":{"id":"`...)
	r.frame = strconv.AppendUint(r.frame, id, 10)
	r.frame = append(r.frame, '"')
	if kind != "" {
		if encoded, err := json.Marshal(kind); err == nil {
			r.frame = append(r.frame, `,"kind":`...)
			r.frame = append(r.frame, encoded...)
		}
	}
	if message != "" {
		if encoded, err := json.Marshal(message); err == nil {
			r.frame = append(r.frame, `,"message":`...)
			r.frame = append(r.frame, encoded...)
		}
	}
	if len(suggestions) > 0 {
		if encoded, err := json.Marshal(suggestions); err == nil {
			r.frame = append(r.frame, `,"suggestions":`...)
			r.frame = append(r.frame, encoded...)
		}
	}
	r.frame = append(r.frame, `}}`...)
}

// Fits leaves room for a 20-digit ID, the envelope and final delimiters.
// An individually oversized reply is still rejected by Instance.transfer.
func (r *Replies) Fits(n int) bool {
	frame := inputFrame{parts: r.parts, tail: r.frame}
	return n <= FrameLimit-frame.size()-64
}

// Request finishes the batch. The returned bytes are valid until the next Add.
func (r *Replies) Request() Request {
	frame := inputFrame{parts: r.parts, tail: append(r.frame, ']', '}')}
	r.parts = nil
	r.frame = frame.tail[:0]
	return Request{replies: frame}
}

// validResult accepts one well-formed JSON value representable by the guest.
// The token decoder checks Unicode and duplicate names without materializing
// a potentially large object tree. Stop as soon as the depth limit is crossed.
func (r *Replies) validResult(value jsontext.Value, maxDepth int) bool {
	// jsontext reads a bytes.Buffer directly instead of copying each token.
	r.input = *bytes.NewBuffer(value)
	decoder := &r.decoder
	decoder.Reset(&r.input)
	// Do not retain potentially large backing arrays returned by callbacks.
	defer func() {
		r.input = bytes.Buffer{}
		decoder.Reset(&r.input)
	}()
	for {
		token, err := decoder.ReadToken()
		if err != nil || decoder.StackDepth() > maxDepth {
			return false
		}
		if token.Kind() == jsontext.KindNumber {
			if _, err := token.Float(); err != nil {
				return false
			}
		}
		if decoder.StackDepth() == 0 {
			_, err := decoder.ReadToken()
			return err == io.EOF
		}
	}
}
