package ipc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/akamstar/durastate/pkg/api"
)

func readAll(t *testing.T, lr *lineReader) ([]string, error) {
	t.Helper()
	var out []string
	for {
		line, err := lr.next()
		if err != nil {
			return out, err
		}
		out = append(out, string(line))
	}
}

func TestLineReaderSplits(t *testing.T) {
	in := "a\n\nbb\r\n\r\nccc\n"
	// One byte per Read: lines cut anywhere must come back whole.
	lr := newLineReader(iotest.OneByteReader(strings.NewReader(in)), 100)
	got, err := readAll(t, lr)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v, want EOF", err)
	}
	if strings.Join(got, "|") != "a|bb|ccc" {
		t.Errorf("lines = %q", got)
	}
}

func TestLineReaderUnexpectedEOF(t *testing.T) {
	lr := newLineReader(strings.NewReader("a\npartial"), 100)
	got, err := readAll(t, lr)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want ErrUnexpectedEOF", err)
	}
	if len(got) != 1 || got[0] != "a" {
		t.Errorf("lines = %q", got)
	}
}

func TestLineReaderLimit(t *testing.T) {
	const max = 200 << 10 // larger than the bufio buffer
	exact := strings.Repeat("x", max-1) + "\n"
	lr := newLineReader(strings.NewReader(exact+exact), max)
	for i := range 2 {
		line, err := lr.next()
		if err != nil || len(line) != max-1 {
			t.Fatalf("line %d: len %d, err %v", i, len(line), err)
		}
	}

	lr = newLineReader(strings.NewReader("ok\n"+strings.Repeat("x", max)+"\n"), max)
	if line, err := lr.next(); err != nil || string(line) != "ok" {
		t.Fatalf("first line = %q, %v", line, err)
	}
	if _, err := lr.next(); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("err = %v, want ErrLineTooLong", err)
	}
}

func TestLineReaderOwnsLines(t *testing.T) {
	lr := newLineReader(strings.NewReader("first\nsecond\n"), 100)
	a, _ := lr.next()
	b, _ := lr.next()
	if string(a) != "first" || string(b) != "second" {
		t.Errorf("lines overwritten: %q %q", a, b)
	}
}

func TestDecodeRequest(t *testing.T) {
	cases := []struct {
		line    string
		id      int64
		method  string
		errText string // empty when valid
	}{
		{`{"id":1,"method":"status"}`, 1, "status", ""},
		{`{"id":2,"method":"status","params":{"service":"api"}}`, 2, "status", ""},
		{`{"id":3,"method":"status","params":null}`, 3, "status", ""},
		{` {"id":4,"method":"status","unknown":true} `, 4, "status", ""},
		{`not json`, 0, "", "invalid request"},
		{`[1,2]`, 0, "", "invalid request"},
		{`{"id":"1","method":"status"}`, 0, "", "invalid request"},
		{`{"id":1,"method":"status"} trailing`, 0, "", "invalid request"},
		{`null`, 0, "", "positive integer"},
		{`{"id":0,"method":"status"}`, 0, "status", "positive integer"},
		{`{"id":-5,"method":"status"}`, -5, "status", "positive integer"},
		{`{"id":7}`, 7, "", "missing method"},
		{`{"id":8,"method":"status","params":[1]}`, 8, "status", "params must be an object"},
		{`{"id":9,"method":"status","params":"x"}`, 9, "status", "params must be an object"},
	}
	for _, c := range cases {
		req, aerr := decodeRequest([]byte(c.line))
		if req.ID != c.id || req.Method != c.method {
			t.Errorf("%s: got id %d method %q", c.line, req.ID, req.Method)
		}
		switch {
		case c.errText == "" && aerr != nil:
			t.Errorf("%s: unexpected error %v", c.line, aerr)
		case c.errText != "" && aerr == nil:
			t.Errorf("%s: no error", c.line)
		case c.errText != "":
			if aerr.Code != api.CodeBadRequest || !strings.Contains(aerr.Message, c.errText) {
				t.Errorf("%s: error %v, want bad_request containing %q", c.line, aerr, c.errText)
			}
		}
	}
}

func TestDecodeParams(t *testing.T) {
	var p api.ServiceParams
	for _, raw := range []string{"", "null", " null "} {
		p = api.ServiceParams{Name: "kept"}
		if err := decodeParams([]byte(raw), &p); err != nil || p.Name != "kept" {
			t.Errorf("%q: err %v, params %+v", raw, err, p)
		}
	}
	if err := decodeParams([]byte(`{"name":"api","all":true,"new":1}`), &p); err != nil || p.Name != "api" || !p.All {
		t.Errorf("valid params: err %v, params %+v", err, p)
	}
	err := decodeParams([]byte(`{"name":3}`), &p)
	if err == nil || err.Code != api.CodeBadRequest {
		t.Errorf("wrong type: err %v", err)
	}
}

func TestEncode(t *testing.T) {
	b, err := encode(api.LogLine{Instance: "a<b>", Line: "x&y\xff"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(b, []byte("\n")) || bytes.Count(b, []byte("\n")) != 1 {
		t.Fatalf("not one line: %q", b)
	}
	// No HTML escaping; the UTF-8 replacement may be escaped or not,
	// depending on the Go version: check the decoded value.
	s := string(b)
	var back api.LogLine
	if !strings.Contains(s, `"instance":"a<b>"`) || json.Unmarshal(b, &back) != nil || back.Line != "x&y\ufffd" {
		t.Errorf("encoded = %s", s)
	}

	raw, err := marshal(api.OK{OK: true})
	if err != nil || string(raw) != `{"ok":true}` {
		t.Errorf("marshal = %s, %v", raw, err)
	}
	if _, err := encode(func() {}); err == nil {
		t.Error("encoding a func should fail")
	}
	if _, err := marshal(make(chan int)); err == nil {
		t.Error("marshal of a channel should fail")
	}
}

func TestDecodeResponse(t *testing.T) {
	resp, err := decodeResponse([]byte(`{"id":3,"stream":{"line":"x"},"dropped":2}`))
	if err != nil || resp.ID != 3 || string(resp.Stream) != `{"line":"x"}` || resp.Dropped != 2 {
		t.Errorf("resp = %+v, %v", resp, err)
	}
	if _, err := decodeResponse([]byte(`{`)); err == nil {
		t.Error("invalid JSON accepted")
	}
}
