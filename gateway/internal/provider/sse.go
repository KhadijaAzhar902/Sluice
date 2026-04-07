package provider

import (
	"bufio"
	"bytes"
	"io"
)

// sseEvent is one Server-Sent Event.
type sseEvent struct {
	Event string
	Data  []byte
}

// sseReader reads Server-Sent Events from a stream. It supports multi-line data
// fields and ignores comments and fields it does not use.
type sseReader struct {
	r *bufio.Reader
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{r: bufio.NewReaderSize(r, 64<<10)}
}

// Next returns the next event, or io.EOF when the stream ends cleanly.
func (s *sseReader) Next() (sseEvent, error) {
	var ev sseEvent
	var data [][]byte
	for {
		line, err := s.r.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			if err == io.EOF && (ev.Event != "" || len(data) > 0) {
				ev.Data = bytes.Join(data, []byte("\n"))
				return ev, nil
			}
			return sseEvent{}, err
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			if ev.Event == "" && len(data) == 0 {
				continue // blank lines between events
			}
			ev.Data = bytes.Join(data, []byte("\n"))
			return ev, nil
		}
		if line[0] == ':' {
			continue // comment / keep-alive
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			ev.Event = string(value)
		case "data":
			data = append(data, append([]byte(nil), value...))
		}
		if err != nil { // last line without trailing newline
			ev.Data = bytes.Join(data, []byte("\n"))
			return ev, nil
		}
	}
}
