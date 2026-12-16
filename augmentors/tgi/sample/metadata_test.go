package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/tgi"
)

func writePart(t *testing.T, path string, from, to int, damage bool) {
	t.Helper()
	var data bytes.Buffer
	writer, err := tgi.NewWriterWithTimeSpec(&data, 0, augmentors.FrameNumber)
	if err != nil {
		t.Fatal(err)
	}
	p := &tgi.Program{SchemaVersion: 1, ProcessingSize: &tgi.Size{Width: 2, Height: 2}, TimeRate: &tgi.Rational{Num: 25, Den: 1}}
	if err = writer.WriteProgram(347052, p); err != nil {
		t.Fatal(err)
	}
	for n := from; n < to; n++ {
		// Deliberately repeated MADS frame numbers cannot be used for pairing/pacing.
		json := []byte(fmtJSON(n, damage))
		region, err := tgi.NewMaskRegion(0, 0, 2, 2, []byte{byte(180 + n), 255, 255, 255}, tgi.MaskZlib)
		if err != nil {
			t.Fatal(err)
		}
		if err = writer.WriteFrame(347052, &tgi.Frame{Document: json, Mask: []*tgi.MaskRegion{region}}); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}
func fmtJSON(n int, damage bool) string {
	// These hashes are fixture labels, not perceptual hashes of the synthetic video.
	return `{"timecode":"00:00:00:00","frameHash":{"hashes":{"DHash":"1","PHash":"2"}},"test_frame":` + strconv.Itoa(n) + `,"test_damage":` + strconv.FormatBool(damage) + `}`
}
func TestManifestAndPartSequence(t *testing.T) {
	dir := t.TempDir()
	parts := filepath.Join(dir, "parts with spaces")
	if err := os.Mkdir(parts, 0700); err != nil {
		t.Fatal(err)
	}
	writePart(t, filepath.Join(parts, "hqt_first"), 0, 2, false)
	writePart(t, filepath.Join(parts, "second.bin"), 2, 4, false)
	manifest := filepath.Join(dir, "manifest.txt")
	if err := os.WriteFile(manifest, []byte("# chronological order\r\n\nparts with spaces/hqt_first\n"+filepath.Join(parts, "second.bin")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	paths, err := readManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	source, err := openMetadata(paths)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	keys := map[string]bool{}
	for i := 0; i < 4; i++ {
		d, err := source.Next(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if d.Ordinal != uint64(i) || d.Time != 347052 || keys[d.Key] {
			t.Fatalf("record: %+v", d)
		}
		keys[d.Key] = true
	}
	if _, err = source.Next(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
}
func TestTruncatedPart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "part")
	writePart(t, path, 0, 1, false)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, b[:len(b)-1], 0600); err != nil {
		t.Fatal(err)
	}
	s, err := openMetadata([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Next(context.Background()); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected truncation: %v", err)
	}
}
func TestCacheEvictsPendingAndRetainsCompressedMasks(t *testing.T) {
	c := newCache(time.Second, 25)
	now := time.Now()
	for i := 0; i < 4; i++ {
		if err := c.add(&metadataDocument{Key: strconv.Itoa(i), Bytes: 10}, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := c.get("0", now); ok {
		t.Fatal("old record retained")
	}
	d, ok, err := c.next(now)
	if err != nil || !ok || d.Key != "2" {
		t.Fatal(d, ok, err)
	}
	s := c.snapshot(now)
	if s.Bytes != 20 || s.Evicted != 2 || s.Pending != 1 {
		t.Fatal(s)
	}
	s = c.snapshot(now.Add(2 * time.Second))
	if s.Resident != 0 || s.Pending != 0 || s.Bytes != 0 {
		t.Fatal(s)
	}
	if err = c.add(&metadataDocument{Key: "large", Bytes: 26}, now); err == nil {
		t.Fatal("accepted oversized record")
	}
}
func TestHelpAndRequiredManifest(t *testing.T) {
	var out bytes.Buffer
	if err := execute(context.Background(), []string{"--help"}, &out, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "metadata-manifest") {
		t.Fatal(out.String())
	}
	if err := execute(context.Background(), nil, io.Discard, io.Discard); err == nil {
		t.Fatal("accepted absent inputs")
	}
}

func TestIndexedMetadataCache(t *testing.T) {
	for _, spec := range []augmentors.TimeSpec{augmentors.FrameNumber, augmentors.FrameOffset} {
		t.Run(spec.String(), func(t *testing.T) {
			c := newCache(time.Second, 20)
			c.indexed = true
			now := time.Now()
			rate := augmentors.FrameRate{Num: 60000, Den: 1001}
			for _, index := range []uint64{347052, 347054, 347055} {
				stamp := index
				if spec == augmentors.FrameOffset {
					stamp, _ = rate.Time(index)
				}
				d := &metadataDocument{Key: strconv.FormatUint(index, 10), TimeSpec: spec, Time: stamp, Bytes: 10, Program: &tgi.Program{TimeRate: &tgi.Rational{Num: rate.Num, Den: rate.Den}}}
				if err := c.add(d, now); err != nil {
					t.Fatal(err)
				}
			}
			for _, index := range []uint64{347052, 347053} {
				if _, ok := c.getIndex(index, now); ok {
					t.Fatalf("found evicted/missing index %d", index)
				}
			}
			if d, ok := c.getIndex(347054, now); !ok || d.Key != "347054" {
				t.Fatal(d, ok)
			}
			if err := c.add(&metadataDocument{TimeSpec: augmentors.FrameNumber, Time: 347054, Bytes: 1}, now); err == nil {
				t.Fatal("accepted repeated/backward index")
			}
			if _, ok := c.getIndex(347055, now.Add(2*time.Second)); ok {
				t.Fatal("expired index retained")
			}
		})
	}
}
