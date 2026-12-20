package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

func TestParseMode(t *testing.T) {
	var out, log bytes.Buffer
	if err := run(context.Background(), []string{"--parse", "testdata/example.mads"}, &out, &log); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("summaries: %s", out.String())
	}
	for _, want := range []string{"program time_ns=0", "fps=30/1", "processing=4x4"} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("program missing %q: %s", want, lines[0])
		}
	}
	for _, want := range []string{"frame=0 time_ns=0", "has_mask=true regions=1", "decoded_mask_bytes=16", `timecode="00:00:00:00"`} {
		if !strings.Contains(lines[1], want) {
			t.Fatalf("frame missing %q: %s", want, lines[1])
		}
	}
	if !strings.Contains(lines[2], "frame=1 time_ns=33333333 has_mask=false regions=0") {
		t.Fatal(lines[2])
	}
	if log.String() != "parsed 1 program records and 2 frames\n" {
		t.Fatal(log.String())
	}
}

func TestParseStdin(t *testing.T) {
	f, err := os.Open("testdata/example.mads")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	previous := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = previous }()
	var out, log bytes.Buffer
	if err := run(context.Background(), []string{"--parse", "-"}, &out, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "frame=1 ") {
		t.Fatal(out.String())
	}
}

func TestParseRejectsTruncationAndConflictingFlags(t *testing.T) {
	wire, err := os.ReadFile("testdata/example.mads")
	if err != nil {
		t.Fatal(err)
	}
	var out, log bytes.Buffer
	err = printStreamSummary(context.Background(), bytes.NewReader(wire[:len(wire)-1]), &out, &log)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncation: %v", err)
	}
	if !strings.Contains(out.String(), "frame=0 ") || strings.Contains(log.String(), "parsed ") {
		t.Fatal("incorrect partial summary")
	}
	if err := printStreamSummary(context.Background(), bytes.NewReader(nil), &out, &log); err == nil {
		t.Fatal("accepted empty stream")
	}
	for _, args := range [][]string{{"--parse", "testdata/example.mads", "--fps", "30"}, {"--parse", ""}} {
		if err := run(context.Background(), args, &out, &log); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestFrameNumberGenerationAndSummary(t *testing.T) {
	var wire, log, summary bytes.Buffer
	if err := run(context.Background(), []string{"--metadata", "testdata", "--fps", "50/1", "--time-spec", "frame_number"}, &wire, &log); err != nil {
		t.Fatal(err)
	}
	if err := printStreamSummary(context.Background(), &wire, &summary, &log); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"program time_frame=0", "frame=0 time_frame=0", "frame=1 time_frame=1", "time_spec=frame_number", "fps=50/1"} {
		if !strings.Contains(summary.String(), want) {
			t.Fatalf("missing %q: %s", want, summary.String())
		}
	}
	if strings.Contains(summary.String(), "time_ns=") {
		t.Fatal("frame number mislabeled as nanoseconds")
	}
	if err := run(context.Background(), []string{"--metadata", "testdata", "--fps", "50", "--time-spec", "invalid"}, &wire, &log); err == nil {
		t.Fatal("accepted invalid time spec")
	}
}
