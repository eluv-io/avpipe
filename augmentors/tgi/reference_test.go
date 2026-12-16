package tgi

import (
	"bytes"
	"fmt"
	"github.com/eluv-io/avpipe/augmentors"
	"strings"
	"testing"
)

func TestMADSReference(t *testing.T) {
	for _, spec := range []augmentors.TimeSpec{augmentors.FrameNumber, augmentors.FrameOffset} {
		t.Run(spec.String(), func(t *testing.T) {
			var data bytes.Buffer
			for _, indices := range [][]uint64{{100, 101}, {103, 104}} {
				w, err := NewWriterWithTimeSpec(&data, 0, spec)
				if err != nil {
					t.Fatal(err)
				}
				p := &Program{SchemaVersion: 1, ProcessingSize: &Size{Width: 2, Height: 2}, TimeRate: &Rational{Num: 60000, Den: 1001}}
				if err = w.WriteProgram(0, p); err != nil {
					t.Fatal(err)
				}
				for _, n := range indices {
					region, err := NewMaskRegion(0, 0, 2, 2, []byte{byte(n), 255, 255, 255}, MaskZlib)
					if err != nil {
						t.Fatal(err)
					}
					doc := []byte(fmt.Sprintf(`{"timecode":"00:00:00:00","frameHash":{"hashes":{}},"n":%d}`, n))
					if err = w.WriteFrame(n, &Frame{Document: doc, Mask: []*MaskRegion{region}}); err != nil {
						t.Fatal(err)
					}
				}
			}
			ref, err := ReadReference(bytes.NewReader(data.Bytes()), true)
			if err != nil {
				t.Fatal(err)
			}
			source := ref.Source()
			other := ref.Source()
			first, status, err := source.Query(augmentors.Request{Operation: augmentors.NextDocument})
			if err != nil || status != augmentors.Available || first.Frame != 100 || first.Mask != nil {
				t.Fatal(first, status, err)
			}
			independent, _, _ := other.Query(augmentors.Request{Operation: augmentors.NextDocument})
			if independent.Key != first.Key {
				t.Fatal("shared cursor")
			}
			identity, status, err := source.Query(augmentors.Request{Operation: augmentors.DocumentIdentityByKey, Key: "r2"})
			if err != nil || status != augmentors.Available || identity.Frame != 103 || identity.Mask != nil {
				t.Fatal("identity lookup inflated a mask or lost frame identity", identity, status, err)
			}
			for _, request := range []augmentors.Request{{Operation: augmentors.DocumentByKey, Key: "r2"}, {Operation: augmentors.DocumentByFrame, Frame: 103}} {
				m, status, err := source.Query(request)
				if err != nil || status != augmentors.Available || m.Frame != 103 || len(m.Mask) != 4 || m.Mask[0] != 103 {
					t.Fatal(m, status, err)
				}
			}
			if _, status, _ := source.Query(augmentors.Request{Operation: augmentors.DocumentByFrame, Frame: 102}); status != augmentors.Absent {
				t.Fatal("filled missing index")
			}
			if _, _, err = source.Query(augmentors.Request{Operation: augmentors.ResetDocuments}); err != nil {
				t.Fatal(err)
			}
			replayed, _, err := source.Query(augmentors.Request{Operation: augmentors.NextDocument})
			if err != nil || replayed.Key != first.Key {
				t.Fatal("reference did not rewind", err)
			}
			if err = source.Close(); err != nil {
				t.Fatal(err)
			}
			if _, _, err = source.Query(augmentors.Request{Operation: augmentors.NextDocument}); err == nil {
				t.Fatal("closed source available")
			}
			if _, err = ReadReference(bytes.NewReader(data.Bytes()[:data.Len()-1]), true); err == nil {
				t.Fatal("accepted truncation")
			}
		})
	}
}
func TestReferenceRejectsUnusableDocument(t *testing.T) {
	if err := ValidateSyncDocument([]byte(`{"timecode":"00:00:00:00"}`)); err == nil || !strings.Contains(err.Error(), "frameHash") {
		t.Fatal(err)
	}
}
