package wasm

import (
	"encoding/json/jsontext"
	"errors"
	"strings"
	"testing"
)

func resolve(id uint64, v jsontext.Value) Request {
	var replies Replies
	replies.Add(id, v, 32)
	return replies.Request()
}

func TestEncode(t *testing.T) {
	for _, tc := range []struct {
		req  Request
		want string
	}{
		{Request{}, `"poll"`},
		{resolve(1, nil), `{"resolve":[{"error":{"id":"1"}}]}`},
		{resolve(2, jsontext.Value("null")), `{"resolve":[{"ok":{"id":"2","value":null}}]}`},
	} {
		frame, err := tc.req.encode()
		got := make([]byte, frame.size())
		frame.copyTo(got)
		if err != nil || string(got) != tc.want {
			t.Errorf("encode: got %s, %v; want %s", got, err, tc.want)
		}
	}
}

func TestEncodeGlobals(t *testing.T) {
	opts := RunOptions{
		Run: "7",
		Globals: []Binding{
			{Name: "f"},
			{Name: "tools", Namespace: []Binding{{Name: "read"}, {Name: "nested", Namespace: []Binding{{Name: "write"}}}}},
		},
		Limits: Limits{Steps: 1, Heap: 1, Source: 1, Output: 1, Logs: 1, Depth: 1, Calls: 1},
	}
	req := Request{Start: &Start{
		Source:     "return 1",
		RunOptions: opts,
	}}
	frame, err := req.encode()
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"start":{"source":"return 1","typescript":false,"run":"7","globals":[{"name":"f"},{"name":"tools","namespace":[{"name":"read"},{"name":"nested","namespace":[{"name":"write"}]}]}],"limits":{"steps":1,"heap":1,"source":1,"output":1,"logs":1,"depth":1,"calls":1}}}`
	got := make([]byte, frame.size())
	frame.copyTo(got)
	if string(got) != want {
		t.Fatalf("encode globals: got %s, want %s", got, want)
	}
}

func TestEncodeResumeAndSuspend(t *testing.T) {
	opts := RunOptions{
		Run:      "run",
		Bindings: map[string]jsontext.Value{"answer": jsontext.Value("42")},
		Limits:   Limits{Steps: 1, Heap: 1, Source: 1, Output: 1, Logs: 1, Depth: 1, Calls: 1},
	}
	start := Request{Start: &Start{Source: "return answer", TypeScript: true, RunOptions: opts}}
	frame, err := start.encode()
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, frame.size())
	frame.copyTo(got)
	const wantStart = `{"start":{"source":"return answer","typescript":true,"run":"run","bindings":{"answer":42},"limits":{"steps":1,"heap":1,"source":1,"output":1,"logs":1,"depth":1,"calls":1}}}`
	if string(got) != wantStart {
		t.Fatalf("start encode = %s, want %s", got, wantStart)
	}

	resume := Request{Resume: &ResumeOptions{
		State:   `{"format":4}`,
		Globals: []Binding{{Name: "f", Kind: "durable"}},
		Limits:  Limits{Steps: 1, Heap: 1, Source: 1, Output: 1, Logs: 1, Depth: 1, Calls: 1},
	}}
	frame, err = resume.encode()
	if err != nil {
		t.Fatal(err)
	}
	got = make([]byte, frame.size())
	frame.copyTo(got)
	const wantResume = `{"resume":{"state":"{\"format\":4}","globals":[{"name":"f","kind":"durable"}],"limits":{"steps":1,"heap":1,"source":1,"output":1,"logs":1,"depth":1,"calls":1}}}`
	if string(got) != wantResume {
		t.Fatalf("resume encode = %s, want %s", got, wantResume)
	}

	maxBytes := 4096
	suspend := Request{Suspend: &SuspendOptions{MaxBytes: &maxBytes}}
	frame, err = suspend.encode()
	if err != nil {
		t.Fatal(err)
	}
	got = make([]byte, frame.size())
	frame.copyTo(got)
	if string(got) != `{"suspend":{"max_bytes":4096}}` {
		t.Fatalf("suspend encode = %s", got)
	}
}

func TestDecodeOwnsResponse(t *testing.T) {
	// The guest may overwrite the entire frame as soon as decode returns.
	pending := []byte(`{"status":"waiting","calls":[{"id":"12","name":"read","key":"test:1","phase":"call","arg":{"key":"text"}}]}`)
	done := []byte(`{"status":"done","value":[42],"logs":["hello"]}`)
	var scratch Response
	p, err := scratch.decode(pending)
	if err != nil {
		t.Fatal(err)
	}
	d, err := scratch.decode(done)
	if err != nil {
		t.Fatal(err)
	}
	// A second terminal frame must neither overwrite d's raw bytes nor
	// inherit omitted fields from it.
	next, err := scratch.decode([]byte(`{"status":"done","value":[13]}`))
	if err != nil || string(next.Value) != "[13]" || next.Logs != nil {
		t.Fatalf("stale response: %+v, %v", next, err)
	}
	clear(pending)
	clear(done)
	c := p.Calls[0]
	if p.Status != Waiting || c.ID != 12 || c.Name != "read" || string(c.Arg) != `{"key":"text"}` ||
		d.Status != Done || string(d.Value) != "[42]" || d.Logs[0] != "hello" {
		t.Fatal("decoded response aliases guest memory")
	}
}

func TestDecodeSuspendedAndSuspendError(t *testing.T) {
	var scratch Response
	res, err := scratch.decode([]byte(`{"status":"suspended","state":"{\"format\":4}"}`))
	if err != nil || res.Status != Suspended || res.State != `{"format":4}` {
		t.Fatalf("suspended decode = %+v, %v", res, err)
	}
	res, err = scratch.decode([]byte(`{"status":"waiting","calls":[],"suspend_error":{"message":"blocked","running":[{"key":"run:1","path":"f"}]}}`))
	if err != nil || res.SuspendError == nil || res.SuspendError.Message != "blocked" || len(res.SuspendError.Running) != 1 {
		t.Fatalf("suspend_error decode = %+v, %v", res, err)
	}
}

func TestInvalidResponse(t *testing.T) {
	var scratch Response
	for _, input := range []string{
		"", "{}", `{"status":"other"}`,
		`{"status":"failed","error":{"kind":"fake"}}`,
		`{"status":"compiled","calls":[]}`, `{"status":"compiled","value":42}`,
		`{"status":"waiting","calls":[{"id":"1","name":"x"}]}`,
		`{"status":"waiting","calls":[{"id":"0","name":"x","arg":1}]}`,
		`{"status":"waiting","calls":[{"id":"-1","name":"x","arg":1}]}`,
		`{"status":"waiting","calls":[{"id":"2\"","name":"x","arg":1}]}`,
		`{"status":"done"}`,
		`{"status":"ready","calls":[],"value":null}`,
		`{"status":"done","value":2}{}`,
		`{"status":"done","value":2,"value":3}`,
		`{"status":"done","value":1,"unknown":true}`,
		`{"status":"suspended"}`,
		`{"status":"suspended","state":""}`,
		`{"status":"suspended","state":"state","calls":[]}`,
		`{"status":"waiting","calls":[{"id":"1","name":"x","key":"k","phase":"call","arg":1,"state":1}]}`,
		`{"status":"waiting","calls":[{"id":"1","name":"x","key":"k","phase":"wait","arg":1}]}`,
		`{"status":"waiting","calls":[{"id":"1","name":"x","key":"k","phase":"other","arg":1}]}`,
		`{"status":"waiting","calls":[],"suspend_error":{"message":"x","running":[{"key":"","path":"f"}]}}`,
		`{"Status":"done","value":1}`,
		strings.Repeat("x", FrameLimit+1),
	} {
		if _, err := scratch.decode([]byte(input)); !errors.Is(err, ErrProtocol) {
			t.Errorf("expected protocol error for %.80q, got %v", input, err)
		}
	}
}

func FuzzDecode(f *testing.F) {
	for _, frame := range []string{
		`{"status":"done","value":null}`,
		`{"status":"waiting","calls":[{"name":"f","id":"1","key":"run:1","phase":"call","arg":1}]}`,
		`{"status":"waiting","calls":[],"suspend_error":{"message":"no","running":[]}}`,
		`{"status":"suspended","state":"state"}`,
		`{"status":"failed","error":{"kind":"trap"}}`,
		`"\ud800\udc00"`, `null`,
	} {
		f.Add([]byte(frame))
	}
	f.Fuzz(func(t *testing.T, frame []byte) {
		var scratch Response
		res, err := scratch.decode(frame)
		if err == nil && (!jsontext.Value(frame).IsValid() || res.Status == "") {
			t.Fatal("accepted malformed frame")
		}
	})
}
