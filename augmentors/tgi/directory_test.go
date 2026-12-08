package tgi

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/eluv-io/avpipe/augmentors"
)

func TestDirectoryExactFrameAndMissingMask(t *testing.T) {
	dir := t.TempDir()
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("1550.json", `{"processingWidth":2,"processingHeight":2,"hasMask":true}`)
	write("1550.raw", string([]byte{220, 255, 0, 255}))
	write("1552.json", `{"processingWidth":2,"processingHeight":2,"hasMask":true}`)
	s, err := NewDirectorySource(dir, augmentors.Timeline{Rate: augmentors.FrameRate{Num: 50, Den: 1}, RecordingInputPTS90k: 9000000, MetadataInputPTS90k: 8910000})
	if err != nil {
		t.Fatal(err)
	}
	m, status, err := s.At(augmentors.Position{PTS90k: 2700000})
	if err != nil || status != augmentors.Available || m.Mask[0] != 220 {
		t.Fatalf("%+v %d %v", m, status, err)
	}
	if _, status, err := s.At(augmentors.Position{PTS90k: 2701800}); err != nil || status != augmentors.Absent {
		t.Fatalf("gap reused frame: %d %v", status, err)
	}
	m, status, err = s.At(augmentors.Position{PTS90k: 2703600})
	if err != nil || status != augmentors.Available || m.Mask != nil {
		t.Fatalf("missing mask: %+v %d %v", m, status, err)
	}
	write("1552.raw", "bad")
	if _, _, err := s.At(augmentors.Position{PTS90k: 2703600}); err == nil {
		t.Fatal("accepted malformed mask")
	}
	s.Close()
	if _, _, err := s.At(augmentors.Position{}); err == nil {
		t.Fatal("closed source answered")
	}
}
