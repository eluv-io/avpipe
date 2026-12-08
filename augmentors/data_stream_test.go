package augmentors

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"testing"

	"testing/iotest"
)

func TestWireFormatAndFragmentedReads(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b, 0)
	if err := w.Write(PDU{Type: ProgramData, TimeSpec: TransportPTS, Time: 90000, Payload: []byte("abc")}); err != nil {
		t.Fatal(err)
	}
	golden, _ := hex.DecodeString("01010000000000015f9000000003616263")
	if !bytes.Equal(b.Bytes(), golden) {
		t.Fatalf("wire = %x", b.Bytes())
	}
	r := NewReader(iotest.OneByteReader(&b), 0)
	p, err := r.Read()
	if err != nil || p.Type != ProgramData || p.Time != 90000 || string(p.Payload) != "abc" {
		t.Fatalf("%+v: %v", p, err)
	}
	if _, err := r.Read(); err != io.EOF {
		t.Fatalf("end = %v", err)
	}
}

func TestSkipUnknownAndZeroLength(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b, 0)
	for _, p := range []PDU{
		{Type: 99, TimeSpec: 255, Time: math.MaxUint64, Payload: []byte("skip")},
		{Type: FrameData, TimeSpec: FrameOffset},
	} {
		if err := w.Write(p); err != nil {
			t.Fatal(err)
		}
	}
	p, err := NewReader(&b, 0).Read()
	if err != nil || p.Type != FrameData || len(p.Payload) != 0 {
		t.Fatalf("%+v: %v", p, err)
	}
}

func TestTruncationAndTerminalErrors(t *testing.T) {
	wire, _ := hex.DecodeString("01010000000000015f9000000003616263")
	for n := 1; n < len(wire); n++ {
		r := NewReader(bytes.NewReader(wire[:n]), 0)
		_, err := r.Read()
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("length %d: %v", n, err)
		}
		if _, again := r.Read(); again != err {
			t.Fatal("reader attempted to resume truncated stream")
		}
	}
}

func TestInvalidHeaders(t *testing.T) {
	for _, wire := range []string{
		"0001000000000000000000000000", // type zero
		"0100000000000000000000000000", // time spec zero
		"0101000000020000000000000000", // PTS 2^33
		"0101000000000000000000000005", // too long, before body allocation/read
		"ff00000000000000000000000005", // unknown PDUs also have length limits
	} {
		b, _ := hex.DecodeString(wire)
		if _, err := NewReader(bytes.NewReader(b), 4).Read(); err == nil {
			t.Fatalf("accepted %s", wire)
		}
	}
	// A valid first PDU pins the time spec for later known PDUs.
	b, _ := hex.DecodeString("01010000000000000000000000000202000000000000000000000000")
	r := NewReader(bytes.NewReader(b), 0)
	if _, err := r.Read(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(); err == nil {
		t.Fatal("accepted mixed time specs")
	}
}

type stalledWriter struct{ calls int }

func (w *stalledWriter) Write(p []byte) (int, error) { w.calls++; return 0, nil }

func TestWriterValidationAndFailure(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b, 1)
	for _, p := range []PDU{{}, {Type: FrameData, TimeSpec: FrameOffset, Payload: []byte("xx")}} {
		if err := w.Write(p); err == nil || b.Len() != 0 {
			t.Fatal("invalid PDU emitted bytes")
		}
	}
	p := PDU{Type: FrameData, TimeSpec: FrameOffset}
	if err := w.Write(p); err != nil {
		t.Fatal(err)
	}
	p.TimeSpec = UnwrappedPTS
	if err := w.Write(p); err == nil {
		t.Fatal("writer accepted mixed time specs")
	}
	s := new(stalledWriter)
	w = NewWriter(s, 0)
	p.TimeSpec = FrameOffset
	for i := 0; i < 2; i++ {
		if err := w.Write(p); err != io.ErrShortWrite {
			t.Fatal(err)
		}
	}
	if s.calls != 1 {
		t.Fatal("writer resumed after partial output")
	}
}

func TestFrameGrid(t *testing.T) {
	r := FrameRate{Num: 60000, Den: 1001}
	for _, n := range []uint64{0, 1, 2, 599, 60000, 1_000_000_000} {
		ns, err := r.Time(n)
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Frame(ns)
		if err != nil || got != n {
			t.Fatalf("%d -> %d -> %d: %v", n, ns, got, err)
		}
	}
	if ns, _ := r.Time(1); ns != 16683333 {
		t.Fatalf("frame 1 = %d", ns)
	}
	if ns, _ := r.Time(60000); ns != 1_001_000_000_000 {
		t.Fatalf("drift: %d", ns)
	}
	if _, err := r.Time(math.MaxUint64); err == nil {
		t.Fatal("missing overflow")
	}
	if _, err := (FrameRate{}).Time(0); err == nil {
		t.Fatal("accepted zero rate")
	}
}

func TestFrameNumberHeaderAndMixedSpecs(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b, 0)
	if err := w.Write(PDU{Type: FrameData, TimeSpec: FrameNumber, Time: 1}); err != nil {
		t.Fatal(err)
	}
	golden, _ := hex.DecodeString("0204000000000000000100000000")
	if !bytes.Equal(b.Bytes(), golden) {
		t.Fatalf("wire = %x", b.Bytes())
	}
	if err := w.Write(PDU{Type: FrameData, TimeSpec: FrameOffset}); err == nil {
		t.Fatal("accepted mixed frame modes")
	}
	oldMode, _ := hex.DecodeString("0203000000000000000100000000")
	r := NewReader(bytes.NewReader(append(golden, oldMode...)), 0)
	if p, err := r.Read(); err != nil || p.TimeSpec != FrameNumber || p.Time != 1 {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := r.Read(); err == nil {
		t.Fatal("reader accepted mixed frame modes")
	}
	for _, value := range []string{"frame_offset", "frame_number"} {
		spec, err := ParseFrameTimeSpec(value)
		if err != nil || spec.String() != value {
			t.Fatalf("%s: %v", value, err)
		}
	}
	if _, err := ParseFrameTimeSpec("unknown"); err == nil {
		t.Fatal("accepted invalid selector")
	}
}
