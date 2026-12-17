package wasm

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestMixedBatch(t *testing.T) {
	var replies Replies
	replies.Add(2, []byte(`{"n":1}`), 32)
	replies.Add(1, []byte(`true}},{"ok":{"id":"3","value":false`), 32)
	replies.Add(3, []byte("null"), 32)
	frame, err := replies.Request().encode()
	got := frame.tail
	const want = `{"resolve":[{"ok":{"id":"2","value":{"n":1}}},{"error":{"id":"1"}},{"ok":{"id":"3","value":null}}]}`
	if err != nil || string(got) != want {
		t.Fatalf("%s: %v", got, err)
	}
	replies.Add(4, nil, 32)
	frame, err = replies.Request().encode()
	got = frame.tail
	if err != nil || string(got) != `{"resolve":[{"error":{"id":"4"}}]}` {
		t.Fatalf("stale batch: %s, %v", got, err)
	}
}

func TestLargeMixedBatch(t *testing.T) {
	var replies Replies
	payload := append([]byte{'"'}, bytes.Repeat([]byte("x"), 128<<10)...)
	payload = append(payload, '"')
	replies.Add(1, []byte("true"), 32)
	replies.Add(2, payload, 32)
	replies.Add(3, nil, 32)
	replies.Add(4, payload, 32)
	if replies.Fits(FrameLimit - 2*len(payload)) {
		t.Fatal("ignored frame overhead")
	}
	frame, err := replies.Request().encode()
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, frame.size())
	if frame.copyTo(got) != len(got) {
		t.Fatal("incomplete frame")
	}
	want := `{"resolve":[{"ok":{"id":"1","value":true}},{"ok":{"id":"2","value":` + string(payload) + `}},{"error":{"id":"3"}},{"ok":{"id":"4","value":` + string(payload) + `}}]}`
	if string(got) != want {
		t.Fatal("segmented frame changed reply order or content")
	}
	replies.Add(5, []byte("1"), 32)
	next, err := replies.Request().encode()
	if err != nil || next.parts != nil || string(next.tail) != `{"resolve":[{"ok":{"id":"5","value":1}}]}` {
		t.Fatal("retained previous payload")
	}
}

func TestErrorMessages(t *testing.T) {
	var replies Replies
	replies.AddError(1, "", "", nil)
	replies.AddError(2, "", `boom "quoted"`, nil)
	replies.AddError(3, "Denied", "nope", []string{"try read"})
	frame, err := replies.Request().encode()
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, frame.size())
	frame.copyTo(got)
	const want = `{"resolve":[{"error":{"id":"1"}},{"error":{"id":"2","message":"boom \"quoted\""}},{"error":{"id":"3","kind":"Denied","message":"nope","suggestions":["try read"]}}]}`
	if string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestValidResult(t *testing.T) {
	var replies Replies
	for _, raw := range []string{
		`"\ud801"`, `"\udc01"`, `"\ud801\u0000"`, `1e1000`, `[[[]]]`,
		"", "\xff", "null null", "null !", `{"a":1,"a":2}`,
	} {
		if replies.validResult([]byte(raw), 2) {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, raw := range []string{
		`"\ud800\udc00"`, `{"a":[1,"\u1234",false]}`, "null", " 42 ", `"Infinity"`,
	} {
		if !replies.validResult([]byte(raw), 2) {
			t.Errorf("rejected %q", raw)
		}
	}
}

func FuzzHostResult(f *testing.F) {
	for _, raw := range []string{`"\ud800\udc00"`, `{"x":[1,2]}`, `null`, `1e500`} {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var replies Replies
		if replies.validResult(b, 32) && !json.Valid(b) {
			t.Fatal("accepted malformed host function result")
		}
	})
}
