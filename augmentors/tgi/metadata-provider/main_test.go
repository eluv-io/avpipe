package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/eluv-io/avpipe/augmentors/tgi"
)

func TestExampleStream(t *testing.T) {
	var output, log bytes.Buffer
	if err := run(context.Background(), []string{"--metadata", "testdata", "--fps", "30"}, &output, &log); err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile("testdata/example.mads")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(output.Bytes(), golden) {
		t.Fatal("generated stream differs from fixture")
	}
	r := tgi.NewReader(&output, 0)
	p, err := r.Read()
	if err != nil || p.Program == nil || p.Program.TimeRate.Num != 30 {
		t.Fatalf("program: %+v %v", p, err)
	}
	for n := uint64(0); n < 2; n++ {
		frame, err := r.Read()
		if err != nil || frame.FrameNumber != n {
			t.Fatalf("frame: %+v %v", frame, err)
		}
		document, err := os.ReadFile(filepath.Join("testdata", string(rune('0'+n))+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(frame.Frame.Document, document) {
			t.Fatal("JSON bytes changed")
		}
		if n == 0 {
			mask, err := os.ReadFile("testdata/0.raw")
			if err != nil || !bytes.Equal(frame.Mask, mask) {
				t.Fatal("mask did not round trip")
			}
		} else if frame.Mask != nil {
			t.Fatal("unexpected mask")
		}
	}
	if _, err := r.Read(); err != io.EOF {
		t.Fatal(err)
	}
}

func TestFileOutputAndFailedPack(t *testing.T) {
	output := filepath.Join(t.TempDir(), "metadata.mads")
	var stdout, log bytes.Buffer
	if err := run(context.Background(), []string{"--metadata", "testdata", "--fps", "30", "--output", output}, &stdout, &log); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"--metadata", "missing-directory", "--fps", "30", "--output", output}, &stdout, &log); err == nil {
		t.Fatal("expected failure")
	}
	after, err := os.ReadFile(output)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("failed pack replaced output")
	}
}
