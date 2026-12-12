package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"regexp"
)

// maxRequestBytes is the largest request line weir reads. A larger one is
// dropped and answered with an error; the session goes on.
const maxRequestBytes = 16 << 20

var errRequestTooLarge = errors.New("request too large")

// requestReader reads newline-delimited JSON-RPC requests of any length up to a
// limit. Unlike bufio.Scanner, a line over the limit is skipped, not fatal.
type requestReader struct {
	r     *bufio.Reader
	limit int
	buf   []byte
}

func newRequestReader(in io.Reader, limit int) *requestReader {
	return &requestReader{r: bufio.NewReaderSize(in, 64<<10), limit: limit}
}

// next returns the next line without its line ending. For a line over the
// limit it discards the rest of the line and returns errRequestTooLarge with
// the request id, when one could be read from the start of the line, so the
// caller can answer it. The returned slice is valid until the next call.
func (rr *requestReader) next() ([]byte, error) {
	rr.buf = rr.buf[:0]
	for {
		chunk, err := rr.r.ReadSlice('\n')
		if len(rr.buf)+len(chunk) > rr.limit {
			id := requestID(append(rr.buf, chunk...))
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = rr.r.ReadSlice('\n')
			}
			if err != nil && err != io.EOF {
				return nil, err
			}
			return id, errRequestTooLarge
		}
		rr.buf = append(rr.buf, chunk...)
		switch {
		case err == nil:
			return bytes.TrimRight(rr.buf, "\r\n"), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == io.EOF && len(rr.buf) > 0:
			return bytes.TrimRight(rr.buf, "\r\n"), nil
		default:
			return nil, err
		}
	}
}

// idPattern finds a request id near the start of a line. It is a best effort
// for answering a request too large to parse. Only text before "params" is
// searched, so an "id" inside the arguments is never mistaken for the request's.
var idPattern = regexp.MustCompile(`"id"\s*:\s*(-?[0-9]+|"(?:[^"\\]|\\.)*")`)

func requestID(line []byte) []byte {
	if len(line) > 4096 {
		line = line[:4096]
	}
	if i := bytes.Index(line, []byte(`"params"`)); i >= 0 {
		line = line[:i]
	}
	if m := idPattern.FindSubmatch(line); m != nil {
		return append([]byte(nil), m[1]...)
	}
	return nil
}
