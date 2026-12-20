package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/tgi"
)

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	return b, err
}

// Pack converts canonical N.json/N.raw pairs to MADS. Numeric gaps are retained.
// Missing raw files mean no mask unless JSON explicitly claims otherwise.
// Documents are preserved byte-for-byte; invalid/inconsistent inputs fail.
func Pack(ctx context.Context, output io.Writer, directory string, rate augmentors.FrameRate) (int, error) {
	return PackWithOptions(ctx, output, directory, rate, DataStreamOptions{})
}

// DataStreamOptions controls wire identification. Zero TimeSpec preserves the
// default frame_offset mode. Frame rate remains required in both modes.
type DataStreamOptions struct{ TimeSpec augmentors.TimeSpec }

func PackWithOptions(ctx context.Context, output io.Writer, directory string, rate augmentors.FrameRate, options DataStreamOptions) (int, error) {
	return pack(ctx, output, directory, rate, nil, options)
}

func pack(ctx context.Context, output io.Writer, directory string, rate augmentors.FrameRate, beforeFrame func(uint64) error, options DataStreamOptions) (int, error) {
	if err := rate.Validate(); err != nil {
		return 0, err
	}
	if options.TimeSpec == 0 {
		options.TimeSpec = augmentors.FrameOffset
	}
	writer, err := tgi.NewWriterWithTimeSpec(output, 0, options.TimeSpec)
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return 0, err
	}
	var indices []uint64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		stem := strings.TrimSuffix(entry.Name(), ".json")
		n, err := strconv.ParseUint(stem, 10, 64)
		if err != nil {
			continue
		} // Non-frame documents are not part of the sequence.
		if strconv.FormatUint(n, 10) != stem {
			return 0, fmt.Errorf("noncanonical frame filename %s", entry.Name())
		}
		indices = append(indices, n)
	}
	if len(indices) == 0 {
		return 0, fmt.Errorf("no N.json frame documents in %s", directory)
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	var program *tgi.Program
	written := 0
	for _, index := range indices {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		base := filepath.Join(directory, strconv.FormatUint(index, 10))
		document, err := readLimited(base+".json", int64(augmentors.DefaultMaxPayload))
		if err != nil {
			return written, err
		}
		var fields struct {
			Width    uint32 `json:"processingWidth"`
			Height   uint32 `json:"processingHeight"`
			HasMask  *bool  `json:"hasMask"`
			UTC      int64  `json:"UTC-msec"`
			Timecode string `json:"timecode"`
		}
		if err := json.Unmarshal(document, &fields); err != nil {
			return written, fmt.Errorf("%s.json: %w", base, err)
		}
		if fields.Width == 0 || fields.Height == 0 || uint64(fields.Width)*uint64(fields.Height) > tgi.MaxMaskBytes {
			return written, fmt.Errorf("%s.json: invalid processing dimensions", base)
		}
		if program == nil {
			program = &tgi.Program{Producer: "avpipe-tgi-sample", SchemaVersion: 1, ProcessingSize: &tgi.Size{Width: fields.Width, Height: fields.Height}, TimeRate: &tgi.Rational{Num: rate.Num, Den: rate.Den}}
			if err := writer.WriteProgram(0, program); err != nil {
				return written, err
			}
		} else if program.ProcessingSize.Width != fields.Width || program.ProcessingSize.Height != fields.Height {
			return written, fmt.Errorf("%s.json: processing dimensions changed", base)
		}
		mask, err := readLimited(base+".raw", int64(tgi.MaxMaskBytes))
		hasMask := err == nil
		if err != nil && !os.IsNotExist(err) {
			return written, err
		}
		if fields.HasMask != nil && *fields.HasMask != hasMask {
			return written, fmt.Errorf("%s: hasMask disagrees with raw file presence", base)
		}
		frame := &tgi.Frame{Document: document, UtcMs: fields.UTC, Timecode: fields.Timecode}
		if hasMask {
			region, err := tgi.NewMaskRegion(0, 0, fields.Width, fields.Height, mask, tgi.MaskZlib)
			if err != nil {
				return written, fmt.Errorf("%s.raw: %w", base, err)
			}
			frame.Mask = []*tgi.MaskRegion{region}
		}
		if beforeFrame != nil {
			if err := beforeFrame(index); err != nil {
				return written, err
			}
		}
		if err := writer.WriteFrame(index, frame); err != nil {
			return written, err
		}
		written++
	}
	return written, nil
}

// WriteDataStream produces the same stream as Pack, optionally pacing each frame at its
// original index from frame zero. Gaps retain their duration. Deadlines are
// calculated independently to avoid accumulated drift. No output buffering is
// added: each complete PDU is immediately available to the reader.
// The caller closes output to interrupt a blocked write on cancellation.
func WriteDataStream(ctx context.Context, output io.Writer, directory string, rate augmentors.FrameRate, realtime bool) (int, error) {
	return WriteDataStreamWithOptions(ctx, output, directory, rate, realtime, DataStreamOptions{})
}

// WriteDataStreamWithOptions selects the wire time spec. Realtime pacing always
// uses the frame rate and original frame indices, independent of wire encoding.
func WriteDataStreamWithOptions(ctx context.Context, output io.Writer, directory string, rate augmentors.FrameRate, realtime bool, options DataStreamOptions) (int, error) {
	if !realtime {
		return PackWithOptions(ctx, output, directory, rate, options)
	}
	var origin time.Time
	return pack(ctx, output, directory, rate, func(index uint64) error {
		if origin.IsZero() {
			origin = time.Now()
		}
		ns, err := rate.Time(index)
		if err != nil {
			return err
		}
		if ns > math.MaxInt64 {
			return fmt.Errorf("frame %d exceeds realtime scheduling duration", index)
		}
		remaining := time.Until(origin.Add(time.Duration(ns)))
		if remaining <= 0 {
			return ctx.Err()
		}
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return ctx.Err()
		}
	}, options)
}
