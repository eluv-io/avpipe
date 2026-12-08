// Package augmentors provides payload-independent MADS stream framing and timing.
package augmentors

import (
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
)

const (
	HeaderSize = 14
	// DefaultMaxPayload limits allocation per PDU. Constructors accept an override;
	// zero selects this default. Limits apply to unknown PDUs too.
	DefaultMaxPayload uint32 = 16 << 20
)

type DataType uint8

const (
	ProgramData DataType = 1
	FrameData   DataType = 2
	ChangeData  DataType = 3
)

type TimeSpec uint8

const (
	TransportPTS TimeSpec = 1 // 90 kHz PTS modulo 2^33
	UnwrappedPTS TimeSpec = 2 // unwrapped 90 kHz PTS
	FrameOffset  TimeSpec = 3 // nanoseconds from the producer's origin
	FrameNumber  TimeSpec = 4 // zero-based frame index from the producer's origin
)

func (s TimeSpec) String() string {
	switch s {
	case TransportPTS:
		return "ts_pts"
	case UnwrappedPTS:
		return "uw_pts"
	case FrameOffset:
		return "frame_offset"
	case FrameNumber:
		return "frame_number"
	default:
		return fmt.Sprintf("unknown(%d)", uint8(s))
	}
}

// ParseFrameTimeSpec selects one of the two producer-frame identification modes.
func ParseFrameTimeSpec(value string) (TimeSpec, error) {
	switch value {
	case "frame_offset":
		return FrameOffset, nil
	case "frame_number":
		return FrameNumber, nil
	default:
		return 0, fmt.Errorf("time spec must be frame_offset or frame_number, got %q", value)
	}
}

// PDU is one complete MADS message. Payload is opaque to this package.
type PDU struct {
	Type     DataType
	TimeSpec TimeSpec
	Time     uint64
	Payload  []byte
}

func known(t DataType) bool { return t >= ProgramData && t <= ChangeData }

func validate(p PDU, spec TimeSpec) error {
	if p.Type == 0 {
		return fmt.Errorf("mads: type zero is invalid")
	}
	if !known(p.Type) {
		return nil // Reserved types have no defined time semantics.
	}
	if p.TimeSpec < TransportPTS || p.TimeSpec > FrameNumber {
		return fmt.Errorf("mads: invalid time spec %d", p.TimeSpec)
	}
	if spec != 0 && p.TimeSpec != spec {
		return fmt.Errorf("mads: mixed time specs %d and %d", spec, p.TimeSpec)
	}
	if p.TimeSpec == TransportPTS && p.Time >= 1<<33 {
		return fmt.Errorf("mads: transport PTS exceeds 33 bits")
	}
	return nil
}

// Reader reads concatenated PDUs and skips unknown nonzero types. It retains no
// payload buffers between calls. Framing/I/O errors are terminal; create a new
// reader for a new stream association. It is not safe for concurrent use.
// The caller owns the underlying reader and must arrange cancellation/closing.
type Reader struct {
	r    io.Reader
	max  uint32
	spec TimeSpec
	err  error
}

func NewReader(r io.Reader, maxPayload uint32) *Reader {
	if maxPayload == 0 {
		maxPayload = DefaultMaxPayload
	}
	return &Reader{r: r, max: maxPayload}
}

func (r *Reader) Read() (PDU, error) {
	if r.err != nil {
		return PDU{}, r.err
	}
	p, err := r.read()
	if err != nil {
		r.err = err
	}
	return p, err
}

func (r *Reader) read() (PDU, error) {
	for {
		var h [HeaderSize]byte
		if _, err := io.ReadFull(r.r, h[:]); err != nil {
			return PDU{}, err
		}
		p := PDU{Type: DataType(h[0]), TimeSpec: TimeSpec(h[1]), Time: binary.BigEndian.Uint64(h[2:10])}
		n := binary.BigEndian.Uint32(h[10:])
		if n > r.max || uint64(n) > uint64(^uint(0)>>1) {
			return PDU{}, fmt.Errorf("mads: payload length %d exceeds limit", n)
		}
		if err := validate(p, r.spec); err != nil {
			return PDU{}, err
		}
		if !known(p.Type) {
			if _, err := io.CopyN(io.Discard, r.r, int64(n)); err != nil {
				if err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				return PDU{}, err
			}
			continue
		}
		p.Payload = make([]byte, int(n))
		if _, err := io.ReadFull(r.r, p.Payload); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return PDU{}, err
		}
		r.spec = p.TimeSpec
		return p, nil
	}
}

// Writer emits the 14-byte big-endian header and payload. Validation errors emit
// nothing; an I/O error is terminal because part of a PDU may have been written.
// It neither closes nor flushes the caller's writer and is not concurrency-safe.
type Writer struct {
	w    io.Writer
	max  uint32
	spec TimeSpec
	err  error
}

func NewWriter(w io.Writer, maxPayload uint32) *Writer {
	if maxPayload == 0 {
		maxPayload = DefaultMaxPayload
	}
	return &Writer{w: w, max: maxPayload}
}

func (w *Writer) Write(p PDU) error {
	if w.err != nil {
		return w.err
	}
	if err := validate(p, w.spec); err != nil {
		return err
	}
	if uint64(len(p.Payload)) > uint64(w.max) {
		return fmt.Errorf("mads: payload length %d exceeds limit", len(p.Payload))
	}
	var h [HeaderSize]byte
	h[0], h[1] = byte(p.Type), byte(p.TimeSpec)
	binary.BigEndian.PutUint64(h[2:10], p.Time)
	binary.BigEndian.PutUint32(h[10:], uint32(len(p.Payload)))
	for _, b := range [][]byte{h[:], p.Payload} {
		for len(b) > 0 {
			n, err := w.w.Write(b)
			if n < 0 || n > len(b) {
				err = io.ErrShortWrite
				n = 0
			}
			if err != nil {
				w.err = err
				return err
			}
			if n == 0 {
				w.err = io.ErrShortWrite
				return w.err
			}
			b = b[n:]
		}
	}
	if known(p.Type) {
		w.spec = p.TimeSpec
	}
	return nil
}

// ParseFrameRate accepts an integer or a rational NUM/DEN, without float rounding.
func ParseFrameRate(value string) (FrameRate, error) {
	parts := strings.Split(value, "/")
	if len(parts) == 1 {
		parts = append(parts, "1")
	}
	if len(parts) != 2 {
		return FrameRate{}, fmt.Errorf("fps must be an integer or NUM/DEN")
	}
	n, err := strconv.ParseUint(parts[0], 10, 32)
	if err != nil {
		return FrameRate{}, fmt.Errorf("invalid fps: %w", err)
	}
	d, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil {
		return FrameRate{}, fmt.Errorf("invalid fps: %w", err)
	}
	r := FrameRate{Num: uint32(n), Den: uint32(d)}
	return r, r.Validate()
}

// FrameRate defines the producer's frame grid. Integer arithmetic rounds each
// timestamp independently (half upward), avoiding float drift and intermediate
// overflow. Frame zero maps to time zero. No media PTS mapping is implied.
type FrameRate struct{ Num, Den uint32 }

func (r FrameRate) Validate() error {
	if r.Num == 0 || r.Den == 0 || uint64(r.Num) > uint64(r.Den)*1_000_000_000 {
		return fmt.Errorf("mads: invalid frame rate %d/%d", r.Num, r.Den)
	}
	return nil
}

func rounded(value, mul, div uint64) (uint64, error) {
	n := new(big.Int).SetUint64(value)
	n.Mul(n, new(big.Int).SetUint64(mul))
	n.Add(n, new(big.Int).SetUint64(div/2))
	n.Quo(n, new(big.Int).SetUint64(div))
	if !n.IsUint64() {
		return 0, fmt.Errorf("mads: frame/time conversion overflow")
	}
	return n.Uint64(), nil
}

func (r FrameRate) Time(frame uint64) (uint64, error) {
	if err := r.Validate(); err != nil {
		return 0, err
	}
	return rounded(frame, uint64(r.Den)*1_000_000_000, uint64(r.Num))
}

func (r FrameRate) Frame(timeNS uint64) (uint64, error) {
	if err := r.Validate(); err != nil {
		return 0, err
	}
	return rounded(timeNS, uint64(r.Num), uint64(r.Den)*1_000_000_000)
}
