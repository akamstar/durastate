// Package ipc implements the dstate protocol (pkg/api) over a local
// transport: named pipe on Windows, Unix socket elsewhere.
package ipc

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"github.com/akamstar/durastate/pkg/api"
)

// MaxResponseSize bounds a response line read by a client, so that a
// broken daemon cannot make it allocate without limit.
const MaxResponseSize = 16 << 20

// ErrLineTooLong is returned when a line exceeds the reader limit. The
// stream cannot be resynchronized: the connection must be closed.
var ErrLineTooLong = errors.New("ipc: line too long")

// lineReader reads newline-delimited messages of bounded size.
type lineReader struct {
	r   *bufio.Reader
	max int // newline included
}

func newLineReader(r io.Reader, max int) *lineReader {
	return &lineReader{r: bufio.NewReaderSize(r, 64<<10), max: max}
}

// next returns the next non-empty line, without its line ending. The
// returned slice is owned by the caller.
func (lr *lineReader) next() ([]byte, error) {
	for {
		line, err := lr.read()
		if err != nil {
			return nil, err
		}
		if len(line) > 0 {
			return line, nil
		}
	}
}

func (lr *lineReader) read() ([]byte, error) {
	var buf []byte
	for {
		chunk, err := lr.r.ReadSlice('\n')
		if len(buf)+len(chunk) > lr.max {
			return nil, ErrLineTooLong
		}
		buf = append(buf, chunk...)
		switch {
		case err == nil:
			buf = bytes.TrimSuffix(buf[:len(buf)-1], []byte{'\r'})
			return buf, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(buf) > 0:
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

// decodeRequest parses and checks a request line. On failure it returns
// the request id when it could be read, so that the error can be routed.
func decodeRequest(line []byte) (api.Request, *api.Error) {
	var req api.Request
	if err := json.Unmarshal(line, &req); err != nil {
		return api.Request{}, api.Errorf(api.CodeBadRequest, "invalid request: %v", err)
	}
	if req.ID <= 0 {
		return req, api.Errorf(api.CodeBadRequest, "request id must be a positive integer")
	}
	if req.Method == "" {
		return req, api.Errorf(api.CodeBadRequest, "missing method")
	}
	if !isObjectOrNull(req.Params) {
		return req, api.Errorf(api.CodeBadRequest, "params must be an object")
	}
	return req, nil
}

// decodeParams fills v from raw params; absent or null params leave v as is.
func decodeParams(raw json.RawMessage, v any) *api.Error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return api.Errorf(api.CodeBadRequest, "invalid params: %v", err)
	}
	return nil
}

func isObjectOrNull(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || t[0] == '{' || bytes.Equal(t, []byte("null"))
}

// decodeResponse parses a response line.
func decodeResponse(line []byte) (api.Response, error) {
	var resp api.Response
	if err := json.Unmarshal(line, &resp); err != nil {
		return api.Response{}, err
	}
	return resp, nil
}

// encode returns v as one JSON line. HTML characters are kept as is: the
// output is read by programs and terminals, not browsers.
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil { // Encode appends the newline
		return nil, err
	}
	return b.Bytes(), nil
}

// marshal encodes a result or stream item.
func marshal(v any) (json.RawMessage, error) {
	b, err := encode(v)
	if err != nil {
		return nil, err
	}
	return b[:len(b)-1], nil
}
