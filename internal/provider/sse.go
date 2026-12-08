package provider

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

// SSEReader reads server-sent events: lines up to "\n" (a trailing "\r" is
// dropped), "event:" and "data:" fields (one leading space removed), ":" comments
// ignored, an empty line ends an event that has data. Events without data are
// skipped. Several data lines are joined with "\n".
type SSEReader struct {
	r *bufio.Reader
}

// NewSSEReader reads events from r.
func NewSSEReader(r io.Reader) *SSEReader { return &SSEReader{r: bufio.NewReaderSize(r, 64<<10)} }

// Next returns the next event. At the end of the stream it returns the pending
// event if it has data, then io.EOF. Read errors other than EOF are returned as is.
func (s *SSEReader) Next() (event, data string, err error) {
	var (
		ev    string
		lines []string
	)
	for {
		raw, rerr := s.r.ReadBytes('\n')
		if len(raw) > 0 {
			line := strings.TrimRight(decodeUTF8(raw), "\r\n")
			if line == "" {
				if len(lines) > 0 {
					return ev, strings.Join(lines, "\n"), nil
				}
				ev, lines = "", nil
			} else if !strings.HasPrefix(line, ":") {
				field, value, _ := strings.Cut(line, ":")
				value = strings.TrimPrefix(value, " ")
				switch field {
				case "event":
					ev = value
				case "data":
					lines = append(lines, value)
				}
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				if len(lines) > 0 {
					return ev, strings.Join(lines, "\n"), nil
				}
				return "", "", io.EOF
			}
			return "", "", rerr
		}
	}
}

// decodeUTF8 replaces invalid UTF-8 with U+FFFD.
func decodeUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return string(bytes.ToValidUTF8(b, []byte("�")))
}
