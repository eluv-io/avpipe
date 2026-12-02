package stamp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	"github.com/eluv-io/avpipe/goavpipe"
)

// The JSON lines form of a key stream: a header line, one line per record, and an end line once the stream is
// final.
//
//	{"keys_format": 1, "timescale": 90000, "video_start_pts": 900000, "kinds": {"home": "string", "clock": "timer"}}
//	{"pts": 900000, "full": true, "keys": {"home": "HOME", "clock": {"ms": 720000, "running": false}}}
//	{"pts": 1083600, "keys": {"clock": {"ms": 720000, "running": true}, "home": null}}
//	{"end": 97200000}
//
// "keys" is a merge patch: a key with a value is set, a key with null is unset. A timer is its goavpipe.ClockState
// at the record's pts.

const keyLinesFormat = 1

// keyLinesMaxLine bounds one line. A full record of a feed with a few dozen keys is under 2 kB.
const keyLinesMaxLine = 1 << 20

type keyHeaderLine struct {
	Format        int               `json:"keys_format"`
	Timescale     int64             `json:"timescale"`
	VideoStartPts int64             `json:"video_start_pts"`
	Kinds         map[string]string `json:"kinds"`
}

type keyRecordLine struct {
	Pts  int64          `json:"pts"`
	Full bool           `json:"full,omitempty"`
	Keys map[string]any `json:"keys"`
}

type keyEndLine struct {
	End int64 `json:"end"`
}

// KeyLineWriter writes a key stream as JSON lines. It is a KeyWriter. Not safe for concurrent use.
type KeyLineWriter struct {
	w       io.Writer
	h       KeyHeader
	last    int64
	written bool
	ended   bool
}

// NewKeyLineWriter writes h's header line to w and returns the writer of the stream's records. The header needs
// a timescale above 0.
func NewKeyLineWriter(w io.Writer, h KeyHeader) (*KeyLineWriter, error) {
	if h.Timescale <= 0 {
		return nil, fmt.Errorf("stamp: key stream without a timescale")
	}
	line := keyHeaderLine{Format: keyLinesFormat, Timescale: h.Timescale, VideoStartPts: h.VideoStartPts,
		Kinds: map[string]string{}}
	for name, kind := range h.Kinds {
		if _, err := ParseKeyKind(kind.String()); err != nil {
			return nil, fmt.Errorf("stamp: key %q: %w", name, err)
		}
		line.Kinds[name] = kind.String()
	}
	kw := &KeyLineWriter{w: w, h: h}
	return kw, kw.writeLine(line)
}

func (w *KeyLineWriter) writeLine(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.w.Write(append(b, '\n'))
	return err
}

// Write adds a record's line. See KeyWriter.
func (w *KeyLineWriter) Write(rec KeyRecord) error {
	switch {
	case w.ended:
		return fmt.Errorf("stamp: key record at pts %d after the stream's end", rec.Pts)
	case w.written && rec.Pts < w.last:
		return fmt.Errorf("stamp: key record at pts %d after one at %d", rec.Pts, w.last)
	}
	line := keyRecordLine{Pts: rec.Pts, Full: rec.Full, Keys: make(map[string]any, len(rec.Set)+len(rec.Unset))}
	for name, v := range rec.Set {
		kind, ok := w.h.Kinds[name]
		if !ok {
			return fmt.Errorf("stamp: key %q is not in the stream's header", name)
		}
		if !checkKeyValue(kind, v) {
			return fmt.Errorf("stamp: key %q: %T is not a %s", name, v, kind)
		}
		if t, ok := v.(Timer); ok {
			v = t.ClockState
		}
		line.Keys[name] = v
	}
	for _, name := range rec.Unset {
		if _, ok := w.h.Kinds[name]; !ok {
			return fmt.Errorf("stamp: key %q is not in the stream's header", name)
		}
		if _, ok := line.Keys[name]; ok {
			return fmt.Errorf("stamp: key %q is set and unset in one record", name)
		}
		line.Keys[name] = nil
	}
	if err := w.writeLine(line); err != nil {
		return err
	}
	w.last, w.written = rec.Pts, true
	return nil
}

// End writes the stream's end line. See KeyWriter.
func (w *KeyLineWriter) End(pts int64) error {
	switch {
	case w.ended:
		return fmt.Errorf("stamp: key stream ended twice")
	case w.written && pts < w.last:
		return fmt.Errorf("stamp: key stream's end at pts %d is before its last record at %d", pts, w.last)
	}
	if err := w.writeLine(keyEndLine{End: pts}); err != nil {
		return err
	}
	w.ended = true
	return nil
}

// KeyLineReader reads a key stream written as JSON lines. It is a KeyReader. Not safe for concurrent use.
type KeyLineReader struct {
	sc     *bufio.Scanner
	h      KeyHeader
	line   int
	last   int64
	read   bool
	end    int64
	ended  bool
	failed error
}

// NewKeyLineReader reads the header line of r and returns the reader of the stream's records. A stream of
// another format version is an error.
func NewKeyLineReader(r io.Reader) (*KeyLineReader, error) {
	kr := &KeyLineReader{sc: bufio.NewScanner(r)}
	kr.sc.Buffer(make([]byte, 0, 64<<10), keyLinesMaxLine)
	b, err := kr.scan()
	if err == io.EOF {
		return nil, fmt.Errorf("stamp: key stream without a header")
	}
	if err != nil {
		return nil, err
	}
	var line keyHeaderLine
	if err := json.Unmarshal(b, &line); err != nil {
		return nil, kr.errorf("header: %v", err)
	}
	switch {
	case line.Format != keyLinesFormat:
		return nil, kr.errorf("keys_format %d, this reader takes %d", line.Format, keyLinesFormat)
	case line.Timescale <= 0:
		return nil, kr.errorf("header without a timescale")
	}
	kr.h = KeyHeader{Timescale: line.Timescale, VideoStartPts: line.VideoStartPts, Kinds: map[string]KeyKind{}}
	for name, kind := range line.Kinds {
		k, err := ParseKeyKind(kind)
		if err != nil {
			return nil, kr.errorf("key %q: %v", name, err)
		}
		kr.h.Kinds[name] = k
	}
	return kr, nil
}

// scan returns the next line that is not blank, io.EOF at the end.
func (r *KeyLineReader) scan() ([]byte, error) {
	for r.sc.Scan() {
		r.line++
		if b := bytes.TrimSpace(r.sc.Bytes()); len(b) > 0 {
			return b, nil
		}
	}
	if err := r.sc.Err(); err != nil {
		return nil, r.errorf("%v", err)
	}
	return nil, io.EOF
}

func (r *KeyLineReader) errorf(format string, args ...any) error {
	return fmt.Errorf("stamp: key stream line %d: %s", r.line, fmt.Sprintf(format, args...))
}

// Header returns the stream's header.
func (r *KeyLineReader) Header() KeyHeader { return r.h }

// End returns the pts the stream is final up to, once Next has returned io.EOF. ok is false for a stream without
// an end line: one that is still being written, or one cut short.
func (r *KeyLineReader) End() (pts int64, ok bool) { return r.end, r.ended }

// Next returns the next record. See KeyReader. A line that does not parse, names a key the header does not
// have, gives a value that does not fit its key's kind, or goes back in pts is an error, and so is every call
// after it.
func (r *KeyLineReader) Next() (KeyRecord, error) {
	if r.failed != nil {
		return KeyRecord{}, r.failed
	}
	rec, err := r.next()
	if err != nil && err != io.EOF {
		r.failed = err
	}
	return rec, err
}

func (r *KeyLineReader) next() (KeyRecord, error) {
	if r.ended {
		return KeyRecord{}, io.EOF
	}
	b, err := r.scan()
	if err != nil {
		return KeyRecord{}, err
	}
	var line struct {
		Pts  *int64                     `json:"pts"`
		Full bool                       `json:"full"`
		Keys map[string]json.RawMessage `json:"keys"`
		End  *int64                     `json:"end"`
	}
	if err := json.Unmarshal(b, &line); err != nil {
		return KeyRecord{}, r.errorf("%v", err)
	}
	if line.End != nil {
		r.end, r.ended = *line.End, true
		return KeyRecord{}, io.EOF
	}
	switch {
	case line.Pts == nil:
		return KeyRecord{}, r.errorf("a record without pts")
	case r.read && *line.Pts < r.last:
		return KeyRecord{}, r.errorf("pts %d after %d", *line.Pts, r.last)
	}
	rec := KeyRecord{Pts: *line.Pts, Full: line.Full, Set: Keys{}}
	for name, raw := range line.Keys {
		kind, ok := r.h.Kinds[name]
		if !ok {
			return KeyRecord{}, r.errorf("key %q is not in the header", name)
		}
		if string(bytes.TrimSpace(raw)) == "null" {
			rec.Unset = append(rec.Unset, name)
			continue
		}
		v, err := decodeKeyValue(kind, raw, rec.Pts)
		if err != nil {
			return KeyRecord{}, r.errorf("key %q: %v", name, err)
		}
		rec.Set[name] = v
	}
	sort.Strings(rec.Unset)
	r.last, r.read = rec.Pts, true
	return rec, nil
}

// decodeKeyValue reads a value of the kind. A number is an int, as a feed publishes it; a timer is at pts.
func decodeKeyValue(kind KeyKind, raw json.RawMessage, pts int64) (any, error) {
	var err error
	switch kind {
	case KeyString:
		var s string
		if err = json.Unmarshal(raw, &s); err == nil {
			return s, nil
		}
	case KeyNumber:
		var n int64
		if err = json.Unmarshal(raw, &n); err == nil {
			return int(n), nil
		}
	case KeyBool:
		var b bool
		if err = json.Unmarshal(raw, &b); err == nil {
			return b, nil
		}
	case KeyTimer:
		var c goavpipe.ClockState
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err = dec.Decode(&c); err == nil {
			return Timer{ClockState: c, Pts: pts}, nil
		}
	}
	return nil, fmt.Errorf("not a %s: %s", kind, raw)
}
