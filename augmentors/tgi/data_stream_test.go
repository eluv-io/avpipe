package tgi

import (
	"bytes"
	"encoding/hex"
	"io"
	"testing"

	"github.com/eluv-io/avpipe/augmentors"
	"google.golang.org/protobuf/proto"
)

func testProgram() *Program {
	return &Program{SchemaVersion: 1, ProcessingSize: &Size{Width: 4, Height: 3}, TimeRate: &Rational{Num: 60000, Den: 1001}}
}

func TestFrameNumberStream(t *testing.T) {
	var wire bytes.Buffer
	w, err := NewWriterWithTimeSpec(&wire, 0, augmentors.FrameNumber)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteProgram(7, testProgram()); err != nil {
		t.Fatal(err)
	}
	for _, n := range []uint64{7, 9, ^uint64(0)} {
		if err := w.WriteFrame(n, &Frame{Document: []byte("{}")}); err != nil {
			t.Fatal(err)
		}
	}
	r := NewReader(&wire, 0)
	p, err := r.Read()
	if err != nil || p.TimeSpec != augmentors.FrameNumber || p.Time != 7 {
		t.Fatalf("program: %+v %v", p, err)
	}
	for _, n := range []uint64{7, 9, ^uint64(0)} {
		frame, err := r.Read()
		if err != nil || frame.TimeSpec != augmentors.FrameNumber || frame.Time != n || frame.FrameNumber != n {
			t.Fatalf("frame %d: %+v %v", n, frame, err)
		}
	}
	if _, err := NewWriterWithTimeSpec(io.Discard, 0, augmentors.TransportPTS); err == nil {
		t.Fatal("accepted unsupported TGI time spec")
	}
}

func TestProgramWireFormat(t *testing.T) {
	// Check the field numbers declared in mads_tgi.proto independently of
	// the stream writer.
	wire, _ := hex.DecodeString("1801220408041003320708e0d40310e907")
	program := new(Program)
	if err := proto.Unmarshal(wire, program); err != nil {
		t.Fatal(err)
	}
	if program.SchemaVersion != 1 || program.ProcessingSize.Width != 4 || program.TimeRate.Num != 60000 || program.TimeRate.Den != 1001 {
		t.Fatalf("decoded %v", program)
	}
	encoded, err := proto.Marshal(program)
	if err != nil || !bytes.Equal(encoded, wire) {
		t.Fatalf("wire = %x: %v", encoded, err)
	}
}

func TestStreamRoundTrip(t *testing.T) {
	for _, encoding := range []MaskEncoding{MaskRaw, MaskZlib} {
		t.Run(encoding.String(), func(t *testing.T) {
			var b bytes.Buffer
			w := NewWriter(&b, 0)
			p := testProgram()
			if err := w.WriteProgram(0, p); err != nil {
				t.Fatal(err)
			}
			region, err := NewMaskRegion(1, 1, 2, 1, []byte{255, 80}, encoding)
			if err != nil {
				t.Fatal(err)
			}
			f := &Frame{Document: []byte("{\n  \"isLive\": true\n}"), Mask: []*MaskRegion{region}}
			if err := w.WriteFrame(0, f); err != nil {
				t.Fatal(err)
			}
			if err := w.WriteFrame(2, &Frame{Document: []byte("{}")}); err != nil {
				t.Fatal(err)
			}
			r := NewReader(&b, 0)
			announcement, err := r.Read()
			if err != nil || !proto.Equal(announcement.Program, p) {
				t.Fatalf("%+v: %v", announcement, err)
			}
			// Returned program mutations cannot alter the reader's active state.
			announcement.Program.ProcessingSize.Width = 999
			got, err := r.Read()
			if err != nil {
				t.Fatal(err)
			}
			if got.FrameNumber != 0 || !proto.Equal(got.Frame, f) || !bytes.Equal(got.Mask, []byte{0, 0, 0, 0, 0, 255, 80, 0, 0, 0, 0, 0}) {
				t.Fatalf("%+v mask=%v", got, got.Mask)
			}
			got, err = r.Read()
			if err != nil || got.FrameNumber != 2 || got.Time != 33366667 || got.Mask != nil {
				t.Fatalf("%+v: %v", got, err)
			}
			if _, err := r.Read(); err != io.EOF {
				t.Fatal(err)
			}
		})
	}
}

func TestMaskValidationAndOverlap(t *testing.T) {
	p := testProgram()
	a, _ := NewMaskRegion(0, 0, 2, 1, []byte{255, 255}, MaskRaw)
	b, _ := NewMaskRegion(1, 0, 1, 1, []byte{12}, MaskZlib)
	f := &Frame{Mask: []*MaskRegion{a, b}}
	m, err := DecodeMask(p, f)
	if err != nil || m[0] != 255 || m[1] != 12 || m[2] != 0 {
		t.Fatalf("%v: %v", m, err)
	}
	bad := []*Frame{
		{Mask: []*MaskRegion{nil}},
		{Mask: []*MaskRegion{{Width: 5, Height: 1, Encoding: MaskRaw, Data: make([]byte, 5)}}},
		{Mask: []*MaskRegion{{X: ^uint32(0), Width: 2, Height: 1, Encoding: MaskRaw, Data: []byte{1, 2}}}},
		{Mask: []*MaskRegion{{Width: 1, Height: 1, Encoding: MaskRaw, Data: []byte{1, 2}}}},
		{Mask: []*MaskRegion{{Width: 1, Height: 1, Encoding: MaskZlib, Data: []byte("bad")}}},
		{Mask: []*MaskRegion{{Width: 1, Height: 1, Encoding: 3}}},
	}
	for i, f := range bad {
		if _, err := DecodeMask(p, f); err == nil {
			t.Fatalf("accepted bad mask %d", i)
		}
	}
	// Limit output to the declared region, verify checksums, and reject trailing data.
	region, _ := NewMaskRegion(0, 0, 2, 1, []byte{1, 2}, MaskZlib)
	region.Width = 1
	if _, err := DecodeMask(p, &Frame{Mask: []*MaskRegion{region}}); err == nil {
		t.Fatal("accepted excessive output")
	}
	region.Width = 2
	region.Data[len(region.Data)-1] ^= 1
	if _, err := DecodeMask(p, &Frame{Mask: []*MaskRegion{region}}); err == nil {
		t.Fatal("accepted bad checksum")
	}
	region, _ = NewMaskRegion(0, 0, 1, 1, []byte{1}, MaskZlib)
	region.Data = append(region.Data, 0)
	if _, err := DecodeMask(p, &Frame{Mask: []*MaskRegion{region}}); err == nil {
		t.Fatal("accepted trailing compressed data")
	}
}

func TestPayloadErrorRecoveryAndPreProgramFrames(t *testing.T) {
	var b bytes.Buffer
	w := augmentors.NewWriter(&b, 0)
	write := func(kind augmentors.DataType, payload []byte) {
		t.Helper()
		if err := w.Write(augmentors.PDU{Type: kind, TimeSpec: augmentors.FrameOffset, Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	write(augmentors.FrameData, []byte{0xff}) // ignored before program
	p, _ := proto.Marshal(testProgram())
	write(augmentors.ProgramData, p)
	write(augmentors.ChangeData, []byte{0xff}) // skipped in schema v1
	write(augmentors.FrameData, []byte{0xff})  // malformed payload, framing intact
	f, _ := proto.Marshal(&Frame{Document: []byte("{}")})
	write(augmentors.FrameData, f)
	r := NewReader(&b, 0)
	if _, err := r.Read(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(); err == nil {
		t.Fatal("accepted malformed payload")
	}
	if got, err := r.Read(); err != nil || got.Frame == nil {
		t.Fatalf("%+v: %v", got, err)
	}
}

func TestProgramValidationAndCopy(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b, 0)
	if err := w.WriteFrame(0, &Frame{}); err == nil {
		t.Fatal("accepted frame before program")
	}
	for _, p := range []*Program{nil, {}, {SchemaVersion: 1}, {SchemaVersion: 2, ProcessingSize: &Size{Width: 4, Height: 3}, TimeRate: &Rational{Num: 30, Den: 1}}} {
		if err := w.WriteProgram(0, p); err == nil {
			t.Fatal("accepted invalid program")
		}
	}
	p := testProgram()
	if err := w.WriteProgram(0, p); err != nil {
		t.Fatal(err)
	}
	p.TimeRate.Num = 1
	if err := w.WriteProgram(0, p); err == nil {
		t.Fatal("accepted changed timeline rate")
	}
	if err := w.WriteFrame(1, &Frame{}); err != nil {
		t.Fatal(err)
	}
	r := NewReader(&b, 0)
	if _, err := r.Read(); err != nil {
		t.Fatal(err)
	}
	got, err := r.Read()
	if err != nil || got.Time != 16683333 {
		t.Fatalf("%+v: %v", got, err)
	}
}

func TestFrameWireFormat(t *testing.T) {
	// document=1, mask=2, utc_ms=3, timecode=4, independently of the writer.
	wire, _ := hex.DecodeString("0a027b7d120e080110021802200128013202ff001807220174")
	frame := new(Frame)
	if err := proto.Unmarshal(wire, frame); err != nil {
		t.Fatal(err)
	}
	if string(frame.Document) != "{}" || len(frame.Mask) != 1 || frame.Mask[0].Width != 2 || frame.UtcMs != 7 || frame.Timecode != "t" {
		t.Fatalf("decoded %v", frame)
	}
	encoded, err := proto.Marshal(frame)
	if err != nil || !bytes.Equal(encoded, wire) {
		t.Fatalf("wire = %x: %v", encoded, err)
	}
}

func TestEmptyAndBlackMasks(t *testing.T) {
	p := testProgram()
	// JSON remains opaque: only the region list determines the transport mask.
	mask, err := DecodeMask(p, &Frame{Document: []byte(`{"hasMask":true}`)})
	if err != nil || mask != nil {
		t.Fatalf("empty mask: %v %v", mask, err)
	}
	region, err := NewMaskRegion(0, 0, 1, 1, []byte{0}, MaskZlib)
	if err != nil {
		t.Fatal(err)
	}
	mask, err = DecodeMask(p, &Frame{Mask: []*MaskRegion{region}})
	if err != nil || len(mask) != 12 || !bytes.Equal(mask, make([]byte, 12)) {
		t.Fatalf("black mask: %v %v", mask, err)
	}
}
