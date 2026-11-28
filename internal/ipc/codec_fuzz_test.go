package ipc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/akamstar/durastate/pkg/api"
)

// FuzzDecodeRequest checks that any input is either rejected cleanly or
// survives an encode and decode round trip unchanged.
func FuzzDecodeRequest(f *testing.F) {
	for _, s := range []string{
		`{"id":1,"method":"hello","params":{"protocol_version":1}}`,
		`{"id":2,"method":"logs.follow","params":{"target":"api:1"}}`,
		`{"id":3,"method":"status","params":null}`,
		`{"id":1e3,"method":"x"}`,
		`{"id":9223372036854775807,"method":"x"}`,
		`{"id":1,"method":"\u0000","params":{"a":[1,{"b":"\ud800"}]}}`,
		`{"id":1,"method":"x","params":[]}`,
		`{"ID":1,"METHOD":"x"}`,
		``, `null`, `{}`, `[`, `"\xff"`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		req, aerr := decodeRequest(line)
		if aerr != nil {
			if aerr.Code != api.CodeBadRequest {
				t.Fatalf("error code %q", aerr.Code)
			}
			return
		}
		if req.ID <= 0 || req.Method == "" {
			t.Fatalf("accepted invalid request %+v", req)
		}
		b, err := encode(req)
		if err != nil {
			t.Fatalf("encode accepted request: %v", err)
		}
		again, aerr := decodeRequest(bytes.TrimSuffix(b, []byte("\n")))
		if aerr != nil {
			t.Fatalf("round trip rejected: %v (%s)", aerr, b)
		}
		if again.ID != req.ID || again.Method != req.Method || !sameJSON(again.Params, req.Params) {
			t.Fatalf("round trip changed the request: %+v -> %+v", req, again)
		}
	})
}

// FuzzLineReader checks the size limit and the line splitting on any input.
func FuzzLineReader(f *testing.F) {
	f.Add([]byte("a\nb\r\n\n"), 4)
	f.Add([]byte("toolong\n"), 3)
	f.Add([]byte("no newline"), 64)
	f.Fuzz(func(t *testing.T, data []byte, max int) {
		if max < 1 || max > 1<<16 {
			return
		}
		lr := newLineReader(bytes.NewReader(data), max)
		for {
			line, err := lr.next()
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, ErrLineTooLong) {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			if len(line) == 0 || len(line) >= max || bytes.IndexByte(line, '\n') >= 0 {
				t.Fatalf("bad line %q (max %d)", line, max)
			}
		}
	})
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	ea, eb := json.Unmarshal(orNull(a), &x), json.Unmarshal(orNull(b), &y)
	if ea != nil || eb != nil {
		return ea != nil && eb != nil
	}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return bytes.Equal(ja, jb)
}

func orNull(raw json.RawMessage) []byte {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []byte("null")
	}
	return raw
}
