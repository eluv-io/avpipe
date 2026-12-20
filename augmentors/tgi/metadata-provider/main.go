// Command tgi-metadata-provider converts zero-based TGI JSON/raw frame files to
// a MADS stream, and replays binary MADS to an HTTP endpoint.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/eluv-io/avpipe/augmentors"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("tgi-metadata-provider", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("metadata", "", "directory containing N.json and optional N.raw")
	fps := flags.String("fps", "", "producer frame rate, e.g. 60000/1001")
	timeSpec := flags.String("time-spec", "frame_offset", "frame_offset (nanoseconds) or frame_number (0, 1, ...)")
	output := flags.String("output", "-", "output MADS file, or - for stdout")
	realtime := flags.Bool("realtime", false, "pace generation or HTTP replay on the original frame grid")
	parse := flags.String("parse", "", "parse a MADS file (or - for stdin) and print frame summaries")
	input := flags.String("input", "", "existing binary MADS file to POST")
	url := flags.String("url", "", "data-stream append endpoint (HTTPS, or HTTP for local testing)")
	token := flags.String("token", "", "bearer token (defaults to TGI_METADATA_TOKEN)")
	lead := flags.Duration("lead", 10*time.Second, "maximum metadata lead over replay time with --realtime")
	batchDuration := flags.Duration("batch-duration", 2*time.Second, "maximum metadata duration per POST")
	maxPost := flags.Int64("max-post-bytes", 64<<20, "maximum POST bytes including repeated program header (must be below 2 GB)")
	timeout := flags.Duration("request-timeout", 2*time.Minute, "timeout for each POST")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	parseMode, generationFlags := false, false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "parse" {
			parseMode = true
		} else {
			generationFlags = true
		}
	})
	if parseMode {
		if *parse == "" || generationFlags || flags.NArg() != 0 {
			return fmt.Errorf("usage: tgi-metadata-provider --parse FILE|- (without generation flags)")
		}
		return parseCommand(ctx, *parse, stdout, stderr)
	}
	uploadFlags := map[string]bool{"input": true, "url": true, "token": true, "lead": true, "batch-duration": true, "max-post-bytes": true, "request-timeout": true}
	uploadMode, tokenExplicit := false, false
	flags.Visit(func(f *flag.Flag) {
		if uploadFlags[f.Name] {
			uploadMode = true
		}
		if f.Name == "token" {
			tokenExplicit = true
		}
	})
	if uploadMode {
		invalid := flags.NArg() != 0 || *input == "" || *url == ""
		flags.Visit(func(f *flag.Flag) {
			if !uploadFlags[f.Name] && f.Name != "realtime" {
				invalid = true
			}
		})
		if invalid {
			return fmt.Errorf("usage: tgi-metadata-provider --input FILE --url URL [--token TOKEN] [--realtime] [--lead 10s] [--batch-duration 2s] [--max-post-bytes 67108864]")
		}
		if !tokenExplicit {
			*token = os.Getenv("TGI_METADATA_TOKEN")
		}
		return replayCommand(ctx, *input, replayOptions{URL: *url, Token: *token, Realtime: *realtime, Lead: *lead, BatchDuration: *batchDuration, MaxPostBytes: *maxPost, RequestTimeout: *timeout}, stderr)
	}
	if flags.NArg() != 0 || *dir == "" || *fps == "" || *output == "" {
		return fmt.Errorf("usage: tgi-metadata-provider --metadata DIR --fps NUM/DEN [--time-spec frame_offset|frame_number] [--output FILE|-] [--realtime]")
	}
	rate, err := augmentors.ParseFrameRate(*fps)
	if err != nil {
		return err
	}
	spec, err := augmentors.ParseFrameTimeSpec(*timeSpec)
	if err != nil {
		return err
	}
	if *realtime && *output != "-" {
		return fmt.Errorf("--realtime is for stdout streaming; omit it when writing a file")
	}
	destination := stdout
	var file *os.File
	if *output != "-" {
		file, err = os.CreateTemp(filepath.Dir(*output), ".tgi-mads-*")
		if err != nil {
			return err
		}
		defer os.Remove(file.Name())
		defer file.Close()
		destination = file
	}
	finished := make(chan struct{})
	defer close(finished)
	if closer, ok := destination.(io.Closer); ok {
		go func() {
			select {
			case <-ctx.Done():
				closer.Close()
			case <-finished:
			}
		}()
	}
	count, err := WriteDataStreamWithOptions(ctx, destination, *dir, rate, *realtime, DataStreamOptions{TimeSpec: spec})
	if err != nil {
		return err
	}
	if file != nil {
		if err := file.Close(); err != nil {
			return err
		}
		if err := os.Rename(file.Name(), *output); err != nil {
			return err
		}
	}
	fmt.Fprintf(stderr, "wrote %d metadata frames\n", count)
	return nil
}
