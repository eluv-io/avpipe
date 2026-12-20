package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/tgi"
)

func parseCommand(ctx context.Context, path string, output, log io.Writer) error {
	input := os.Stdin
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		input = file
	}
	// Closing input interrupts a blocked stdin/pipe read on cancellation.
	stop := context.AfterFunc(ctx, func() { input.Close() })
	defer stop()
	err := printStreamSummary(ctx, input, output, log)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func printStreamSummary(ctx context.Context, input io.Reader, output, log io.Writer) error {
	reader := tgi.NewReader(input, 0)
	var program *tgi.Program
	frames, programs := uint64(0), uint64(0)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		record, err := reader.Read()
		if err == io.EOF {
			if program == nil {
				return fmt.Errorf("MADS stream contains no program data")
			}
			_, err = fmt.Fprintf(log, "parsed %d program records and %d frames\n", programs, frames)
			return err
		}
		if err != nil {
			return fmt.Errorf("parse metadata after %d frames: %w", frames, err)
		}
		timeField := "time_ns"
		if record.TimeSpec == augmentors.FrameNumber {
			timeField = "time_frame"
		}
		if record.Program != nil {
			program = record.Program
			programs++
			_, err = fmt.Fprintf(output, "program %s=%d producer=%q schema=%d fps=%d/%d processing=%dx%d time_spec=%s\n",
				timeField, record.Time, program.Producer, program.SchemaVersion, program.TimeRate.Num,
				program.TimeRate.Den, program.ProcessingSize.Width, program.ProcessingSize.Height,
				record.TimeSpec)
		} else {
			frame := record.Frame
			encodedBytes := 0
			for _, region := range frame.Mask {
				encodedBytes += len(region.Data)
			}
			_, err = fmt.Fprintf(output, "frame=%d %s=%d has_mask=%t regions=%d encoded_mask_bytes=%d decoded_mask_bytes=%d document_bytes=%d timecode=%q time_spec=%s\n",
				record.FrameNumber, timeField, record.Time, len(frame.Mask) != 0, len(frame.Mask),
				encodedBytes, len(record.Mask), len(frame.Document), frame.Timecode, record.TimeSpec)
			frames++
		}
		if err != nil {
			return err
		}
	}
}
