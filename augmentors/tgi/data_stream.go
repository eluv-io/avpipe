// Package tgi encodes and decodes SmartFeed metadata carried in MADS. It does not
// load the renderer, decode video, or establish a mapping to media PTS.
package tgi

//go:generate protoc --proto_path=. --go_out=../.. --go_opt=module=github.com/eluv-io/avpipe mads_tgi.proto

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"io"

	"github.com/eluv-io/avpipe/augmentors"
	tgiv1 "github.com/eluv-io/avpipe/augmentors/tgi/v1"
	"google.golang.org/protobuf/proto"
)

// These aliases expose the schema's standard generated protobuf messages. JSON
// bytes in Frame.Document are preserved, not interpreted by the transport.
type (
	Program      = tgiv1.Program
	Frame        = tgiv1.Frame
	Rational     = tgiv1.Rational
	Size         = tgiv1.Size
	SourceFormat = tgiv1.SourceFormat
	PtsAnchor    = tgiv1.PtsAnchor
	MaskRegion   = tgiv1.MaskRegion
	MaskEncoding = tgiv1.MaskEncoding
)

const (
	MaskRaw  = tgiv1.MaskEncoding_MASK_ENCODING_GRAY8_RAW
	MaskZlib = tgiv1.MaskEncoding_MASK_ENCODING_GRAY8_ZLIB
	// MaxMaskBytes bounds the full reconstructed mask and the total decoded region
	// bytes per frame. PNG masks are optional in the protocol and unsupported here.
	MaxMaskBytes = 64 << 20
)

// Record contains either Program or Frame. FrameNumber is meaningful only for
// Frame records. Mask is the reconstructed GRAY8 processing-size mask, or nil
// when HasMask is false. Time is the raw header value in TimeSpec units, not
// necessarily nanoseconds. Every record owns its returned buffers.
type Record struct {
	TimeSpec    augmentors.TimeSpec
	Time        uint64
	FrameNumber uint64
	Program     *Program
	Frame       *Frame
	Mask        []byte
}

func rate(p *Program) augmentors.FrameRate {
	return augmentors.FrameRate{Num: p.GetTimeRate().GetNum(), Den: p.GetTimeRate().GetDen()}
}

func maskSize(s *Size) (int, error) {
	w, h := s.GetWidth(), s.GetHeight()
	n := uint64(w) * uint64(h)
	if w == 0 || h == 0 || n > MaxMaskBytes {
		return 0, fmt.Errorf("tgi: invalid processing/mask size %dx%d (limit %d bytes)", w, h, MaxMaskBytes)
	}
	return int(n), nil
}

func validateProgram(p *Program) error {
	if p == nil || p.SchemaVersion != 1 {
		return fmt.Errorf("tgi: expected schema version 1")
	}
	if err := rate(p).Validate(); err != nil {
		return err
	}
	_, err := maskSize(p.ProcessingSize)
	return err
}

// Writer writes program and exact-frame data. WriteProgram must succeed before
// WriteFrame. Frame indices start at zero; gaps are allowed and do not imply held
// frame data. Repeat program data when a receiver may join. The writer retains a
// copy of the active program and never closes the underlying stream.
type Writer struct {
	stream   *augmentors.Writer
	program  *Program
	timeSpec augmentors.TimeSpec
}

func NewWriter(w io.Writer, maxPayload uint32) *Writer {
	return &Writer{stream: augmentors.NewWriter(w, maxPayload), timeSpec: augmentors.FrameOffset}
}

// NewWriterWithTimeSpec selects nanosecond offsets or direct zero-based frame
// numbers. The selection applies to every PDU and cannot change within a stream.
func NewWriterWithTimeSpec(w io.Writer, maxPayload uint32, spec augmentors.TimeSpec) (*Writer, error) {
	if spec != augmentors.FrameOffset && spec != augmentors.FrameNumber {
		return nil, fmt.Errorf("tgi: expected frame_offset or frame_number time spec")
	}
	return &Writer{stream: augmentors.NewWriter(w, maxPayload), timeSpec: spec}, nil
}

func (w *Writer) frameTime(p *Program, n uint64) (uint64, error) {
	if w.timeSpec == augmentors.FrameNumber {
		return n, nil
	}
	return rate(p).Time(n)
}

// WriteProgram timestamps the announcement at nextFrame on the producer grid;
// the program applies to the whole association, not just frames after that time.
func (w *Writer) WriteProgram(nextFrame uint64, p *Program) error {
	if err := validateProgram(p); err != nil {
		return err
	}
	if w.program != nil && rate(w.program) != rate(p) {
		return fmt.Errorf("tgi: time rate changed; start a new stream association")
	}
	t, err := w.frameTime(p, nextFrame)
	if err != nil {
		return err
	}
	if err := w.write(augmentors.ProgramData, t, p); err != nil {
		return err
	}
	w.program = proto.Clone(p).(*Program)
	return nil
}

func (w *Writer) WriteFrame(frameNumber uint64, f *Frame) error {
	if w.program == nil {
		return fmt.Errorf("tgi: write program data before frames")
	}
	if _, err := DecodeMask(w.program, f); err != nil {
		return err
	}
	t, err := w.frameTime(w.program, frameNumber)
	if err != nil {
		return err
	}
	return w.write(augmentors.FrameData, t, f)
}

func (w *Writer) write(kind augmentors.DataType, t uint64, msg proto.Message) error {
	b, err := proto.Marshal(msg)
	if err != nil {
		return fmt.Errorf("tgi: encode payload: %w", err)
	}
	return w.stream.Write(augmentors.PDU{Type: kind, TimeSpec: w.timeSpec, Time: t, Payload: b})
}

// Reader returns program announcements and frame records in wire order. Frames
// before the first valid program and schema-v1 change PDUs are skipped. Payload
// errors consume only that PDU: callers may call Read again. Framing errors from
// the underlying MADS reader are terminal. No previous frame payload is reused.
type Reader struct {
	stream  *augmentors.Reader
	program *Program
}

func NewReader(r io.Reader, maxPayload uint32) *Reader {
	return &Reader{stream: augmentors.NewReader(r, maxPayload)}
}

func (r *Reader) Read() (*Record, error) {
	for {
		p, err := r.stream.Read()
		if err != nil {
			return nil, err
		}
		if p.TimeSpec != augmentors.FrameOffset && p.TimeSpec != augmentors.FrameNumber {
			return nil, fmt.Errorf("tgi: expected frame_offset or frame_number time spec, got %d", p.TimeSpec)
		}
		switch p.Type {
		case augmentors.ProgramData:
			program := new(Program)
			if err := proto.Unmarshal(p.Payload, program); err != nil {
				return nil, fmt.Errorf("tgi: decode program: %w", err)
			}
			if err := validateProgram(program); err != nil {
				return nil, err
			}
			if r.program != nil && rate(r.program) != rate(program) {
				return nil, fmt.Errorf("tgi: time rate changed; start a new stream association")
			}
			r.program = proto.Clone(program).(*Program)
			return &Record{TimeSpec: p.TimeSpec, Time: p.Time, Program: program}, nil
		case augmentors.FrameData:
			if r.program == nil {
				continue
			}
			frame := new(Frame)
			if err := proto.Unmarshal(p.Payload, frame); err != nil {
				return nil, fmt.Errorf("tgi: decode frame: %w", err)
			}
			mask, err := DecodeMask(r.program, frame)
			if err != nil {
				return nil, err
			}
			n := p.Time
			if p.TimeSpec == augmentors.FrameOffset {
				n, err = rate(r.program).Frame(p.Time)
				if err != nil {
					return nil, err
				}
			}
			return &Record{TimeSpec: p.TimeSpec, Time: p.Time, FrameNumber: n, Frame: frame, Mask: mask}, nil
		case augmentors.ChangeData:
			continue
		}
	}
}

// NewMaskRegion copies tightly packed GRAY8 pixels into a raw or zlib region.
// A full mask is one region at (0,0); callers may instead supply cropped regions.
func NewMaskRegion(x, y, width, height uint32, pixels []byte, encoding MaskEncoding) (*MaskRegion, error) {
	n, err := maskSize(&Size{Width: width, Height: height})
	if err != nil {
		return nil, err
	}
	if len(pixels) != n {
		return nil, fmt.Errorf("tgi: mask region has %d bytes, expected %d", len(pixels), n)
	}
	var data []byte
	switch encoding {
	case MaskRaw:
		data = bytes.Clone(pixels)
	case MaskZlib:
		var b bytes.Buffer
		w := zlib.NewWriter(&b)
		if _, err := w.Write(pixels); err != nil {
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		data = b.Bytes()
	default:
		return nil, fmt.Errorf("tgi: unsupported mask encoding %d", encoding)
	}
	return &MaskRegion{X: x, Y: y, Width: width, Height: height, Encoding: encoding, Data: data}, nil
}

// DecodeMask starts with black and copies regions in order; later overlapping
// regions win. White draws and black occludes. Malformed regions and excessive
// decompressed data fail before the mask is returned.
func DecodeMask(program *Program, frame *Frame) ([]byte, error) {
	if program == nil || frame == nil {
		return nil, fmt.Errorf("tgi: program and frame are required")
	}
	n, err := maskSize(program.ProcessingSize)
	if err != nil {
		return nil, err
	}
	if !frame.HasMask {
		if len(frame.Mask) != 0 {
			return nil, fmt.Errorf("tgi: regions supplied with has_mask=false")
		}
		return nil, nil
	}
	mask := make([]byte, n)
	w, h := program.ProcessingSize.Width, program.ProcessingSize.Height
	decodedBytes := uint64(0)
	for i, region := range frame.Mask {
		if region == nil {
			return nil, fmt.Errorf("tgi: nil mask region %d", i)
		}
		rw, rh := region.Width, region.Height
		if rw == 0 || rh == 0 || uint64(region.X)+uint64(rw) > uint64(w) || uint64(region.Y)+uint64(rh) > uint64(h) {
			return nil, fmt.Errorf("tgi: mask region %d is outside processing space", i)
		}
		want := int(uint64(rw) * uint64(rh))
		decodedBytes += uint64(want)
		if decodedBytes > MaxMaskBytes {
			return nil, fmt.Errorf("tgi: total decoded regions exceed %d bytes", MaxMaskBytes)
		}
		pixels := region.Data
		switch region.Encoding {
		case MaskRaw:
		case MaskZlib:
			compressed := bytes.NewReader(region.Data)
			z, err := zlib.NewReader(compressed)
			if err != nil {
				return nil, fmt.Errorf("tgi: region %d zlib: %w", i, err)
			}
			pixels, err = io.ReadAll(io.LimitReader(z, int64(want)+1))
			closeErr := z.Close()
			if err != nil {
				return nil, fmt.Errorf("tgi: region %d zlib: %w", i, err)
			}
			if closeErr != nil {
				return nil, closeErr
			}
			if compressed.Len() != 0 {
				return nil, fmt.Errorf("tgi: region %d has trailing compressed data", i)
			}
		default:
			return nil, fmt.Errorf("tgi: unsupported mask encoding %d", region.Encoding)
		}
		if len(pixels) != want {
			return nil, fmt.Errorf("tgi: region %d has %d bytes, expected %d", i, len(pixels), want)
		}
		for row := uint32(0); row < rh; row++ {
			dst := int(uint64(region.Y+row)*uint64(w) + uint64(region.X))
			src := int(uint64(row) * uint64(rw))
			copy(mask[dst:dst+int(rw)], pixels[src:src+int(rw)])
		}
	}
	return mask, nil
}
