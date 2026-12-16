// Command sample replays a TS file and MADS metadata as live inputs, synchronizes
// them with SmartFeed, and renders a video MP4 through an in-process C pipeline.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

type creativeFlags []string

func (c *creativeFlags) String() string         { return strings.Join(*c, ",") }
func (c *creativeFlags) Set(value string) error { *c = append(*c, value); return nil }

type options struct {
	Video, Manifest, Output, Library, Filter, Preset, CRF, Trace, SyncMode string
	Creatives                                                              creativeFlags
	CUDADevice                                                             int
	VideoDelay, MetadataDelay, CacheWindow, Duration                       time.Duration
	CacheBytes                                                             int64
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := execute(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func execute(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	o := options{}
	f := flag.NewFlagSet("tgi-sample", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.StringVar(&o.Video, "video", "", "TS source file")
	f.StringVar(&o.Manifest, "metadata-manifest", "", "text file: one metadata-part path per line, in arrival order")
	f.StringVar(&o.Output, "output", "", "output fragmented MP4 (written during processing; overwrites existing file)")
	f.StringVar(&o.Library, "library", "augmentors/tgi/libsfa_node.so", "SmartFeed ABI 2 library with syncer and renderer")
	f.Var(&o.Creatives, "creative", "Placement=image.png (repeatable)")
	f.StringVar(&o.Filter, "filter", "null", "FFmpeg video filters applied after augmentation")
	f.StringVar(&o.Preset, "preset", "medium", "libx264 preset")
	f.StringVar(&o.CRF, "crf", "18", "libx264 CRF")
	f.StringVar(&o.SyncMode, "sync-mode", "continuous", "synchronization mode: continuous or once")
	f.StringVar(&o.Trace, "trace", "", "per-frame CSV trace path")
	f.IntVar(&o.CUDADevice, "cuda-device", -1, "TGI CUDA device (-1 selects current)")
	f.DurationVar(&o.VideoDelay, "video-delay", time.Second, "initial video holdback relative to metadata")
	f.DurationVar(&o.MetadataDelay, "metadata-delay", 0, "initial metadata delivery delay")
	f.DurationVar(&o.CacheWindow, "metadata-cache", time.Minute, "metadata retention window (at most 30m)")
	mib := f.Int64("metadata-cache-mib", 256, "maximum compressed metadata cache in MiB")
	f.DurationVar(&o.Duration, "duration", 0, "maximum source duration (0 means to EOF)")
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	if *mib <= 0 || *mib > (1<<63-1)/(1<<20) {
		return fmt.Errorf("metadata-cache-mib must be positive and fit int64 bytes")
	}
	o.CacheBytes = *mib * (1 << 20)
	summary, err := run(ctx, o, stderr)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "frames=%d augmented=%d unmodified=%d unsynced=%d missing_metadata=%d offsets=%d documents_arrived=%d documents_used=%d documents_unusable=%d cache_evicted=%d elapsed=%s\n",
		summary.Native.Frames, summary.Native.Augmented, summary.Native.Unmodified, summary.Native.Unsynced, summary.Native.Missing, summary.Native.Offsets, summary.Cache.Arrived, summary.Native.DocumentsUsed, summary.Native.DocumentsUnusable, summary.Cache.Evicted, summary.Elapsed.Round(time.Millisecond))
	return err
}
func trimLine(s string) string { return strings.TrimSpace(strings.TrimPrefix(s, "\ufeff")) }
func waitUntil(ctx context.Context, deadline time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
