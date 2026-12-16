package main

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/tgi"
	"github.com/eluv-io/avpipe/augmentors/tgi/sample/native"
)

type summary struct {
	Native  native.Stats
	Cache   cacheStats
	Elapsed time.Duration
}
type callbacks struct {
	cache           *metadataCache
	start           time.Time
	trace           *csv.Writer
	log             io.Writer
	lastArrived     string
	chosen          *metadataDocument
	lastProgress    time.Time
	frames, matched uint64
	anchor          augmentors.Anchor
}

func (c *callbacks) ResetDocuments() error {
	c.cache.mu.Lock()
	defer c.cache.mu.Unlock()
	c.cache.prune(time.Now())
	c.cache.pending = c.cache.head
	return nil
}

func (c *callbacks) NextDocument() (native.Document, bool, error) {
	d, ok, err := c.cache.next(time.Now())
	if err != nil || !ok {
		return native.Document{}, false, err
	}
	c.lastArrived = d.Key
	return native.Document{Key: d.Key, JSON: d.Frame.Document}, true, nil
}
func (c *callbacks) Metadata(key string, videoFrame int64, fixed bool) (native.Metadata, bool, error) {
	var d *metadataDocument
	var ok bool
	if fixed {
		if index, valid := c.anchor.Frame(videoFrame); valid {
			d, ok = c.cache.getIndex(index, time.Now())
		}
	} else {
		d, ok = c.cache.get(key, time.Now())
		if ok {
			c.anchor = augmentors.Anchor{Video: videoFrame, Metadata: d.Index}
			if c.cache.indexed && c.log != nil {
				fmt.Fprintf(c.log, "fixed mapping anchor video_frame=%d metadata_frame=%d document=%q\n", videoFrame, d.Index, d.Key)
			}
		}
	}
	c.chosen = nil
	if !ok {
		return native.Metadata{}, false, nil
	}
	mask, err := tgi.DecodeMask(d.Program, d.Frame)
	if err != nil {
		return native.Metadata{}, false, fmt.Errorf("metadata %s: %w", key, err)
	}
	c.chosen = d
	return native.Metadata{FrameIndex: d.Index, HasFrame: c.cache.indexed, Key: d.Key, JSON: d.Frame.Document, Mask: mask, Width: int(d.Program.ProcessingSize.Width), Height: int(d.Program.ProcessingSize.Height)}, true, nil
}
func (c *callbacks) Trace(r native.Result) error {
	now := time.Now()
	c.frames++
	if r.MetadataFound {
		c.matched++
	}
	if r.SyncStatus == native.NewOffset {
		fmt.Fprintf(c.log, "sync at frame=%d pts90k=%d offset_pictures=%d document=%q\n", r.FrameNumber, r.PTS90k, r.OffsetPictures, r.Key)
	}
	if c.trace != nil {
		spec, stamp := "", ""
		if r.MetadataFound && c.chosen != nil {
			spec = c.chosen.TimeSpec.String()
			stamp = strconv.FormatUint(c.chosen.Time, 10)
		}
		snapshot := c.cache.snapshot(now)
		row := []string{fmt.Sprintf("%.6f", now.Sub(c.start).Seconds()), strconv.FormatInt(r.PTS90k, 10), strconv.FormatInt(r.FrameNumber, 10), c.lastArrived, strconv.FormatUint(snapshot.Arrived, 10), native.StatusName(r.SyncStatus), strconv.FormatInt(r.OffsetPictures, 10), r.Key, strconv.FormatBool(r.MetadataFound), spec, stamp, native.StatusName(r.AugmentStatus), strconv.FormatUint(r.PlacementsDrawn, 10), strconv.FormatInt(r.SyncUS, 10), strconv.FormatInt(r.AugmentUS, 10)}
		if err := c.trace.Write(row); err != nil {
			return err
		}
	}
	if now.Sub(c.lastProgress) >= time.Second {
		s := c.cache.snapshot(now)
		fmt.Fprintf(c.log, "live elapsed=%s frames=%d matched=%d metadata_arrived=%d cache_records=%d cache_bytes=%d evicted=%d\n", now.Sub(c.start).Round(time.Millisecond), c.frames, c.matched, s.Arrived, s.Resident, s.Bytes, s.Evicted)
		c.lastProgress = now
		if c.trace != nil {
			c.trace.Flush()
			if err := c.trace.Error(); err != nil {
				return err
			}
		}
	}
	c.lastArrived = ""
	c.chosen = nil
	return nil
}
func sameFile(a, b string) bool {
	aa, _ := filepath.Abs(a)
	bb, _ := filepath.Abs(b)
	if aa == bb {
		return true
	}
	ai, ae := os.Stat(a)
	bi, be := os.Stat(b)
	return ae == nil && be == nil && os.SameFile(ai, bi)
}
func checkDestinations(o options, inputs []string) error {
	for _, destination := range []string{o.Output, o.Trace} {
		if destination == "" {
			continue
		}
		for _, input := range inputs {
			if sameFile(destination, input) {
				return fmt.Errorf("output/trace path would overwrite input %s", input)
			}
		}
	}
	if o.Trace != "" && sameFile(o.Output, o.Trace) {
		return fmt.Errorf("video output and trace must be different files")
	}
	return nil
}
func ticksDuration(ticks int64) time.Duration {
	return time.Duration(ticks/90000)*time.Second + time.Duration(ticks%90000)*time.Second/90000
}
func run(ctx context.Context, o options, log io.Writer) (result summary, runErr error) {
	if o.SyncMode == "" {
		o.SyncMode = "continuous"
	}
	if o.SyncMode != "continuous" && o.SyncMode != "once" {
		return result, fmt.Errorf("sync-mode must be continuous or once")
	}
	if o.Video == "" || o.Manifest == "" || o.Output == "" || o.Library == "" || len(o.Creatives) == 0 {
		return result, fmt.Errorf("requires --video, --metadata-manifest, --output, and --creative")
	}
	if o.VideoDelay < 0 || o.MetadataDelay < 0 || o.VideoDelay > time.Hour || o.MetadataDelay > time.Hour {
		return result, fmt.Errorf("replay delays must be between 0 and 1h")
	}
	if o.CacheWindow <= 0 || o.CacheWindow > 30*time.Minute || o.CacheBytes <= 0 || o.Duration < 0 {
		return result, fmt.Errorf("metadata cache must be positive (window <=30m); duration must be nonnegative")
	}
	if o.Filter == "" || o.Preset == "" || o.CRF == "" {
		return result, fmt.Errorf("filter, preset, and crf must not be empty")
	}
	for _, value := range []string{o.Video, o.Output, o.Library, o.Filter, o.Preset, o.CRF} {
		if strings.ContainsRune(value, 0) {
			return result, fmt.Errorf("native options must not contain NUL bytes")
		}
	}
	paths, err := readManifest(o.Manifest)
	if err != nil {
		return result, err
	}
	inputs := append([]string{o.Video, o.Manifest}, paths...)
	config := native.Config{SyncOnce: o.SyncMode == "once", Input: o.Video, Library: o.Library, Filter: o.Filter, Preset: o.Preset, CRF: o.CRF, CUDADevice: o.CUDADevice, Duration90k: int64(o.Duration/time.Second)*90000 + int64(o.Duration%time.Second)*90000/int64(time.Second)}
	for _, spec := range o.Creatives {
		name, path, ok := strings.Cut(spec, "=")
		if !ok || name == "" || path == "" || strings.ContainsRune(name, 0) {
			return result, fmt.Errorf("creative must be Placement=image.png")
		}
		image, err := tgi.LoadCreative(name, path)
		if err != nil {
			return result, err
		}
		config.Creatives = append(config.Creatives, image)
		inputs = append(inputs, path)
	}
	if err = checkDestinations(o, inputs); err != nil {
		return result, err
	}
	source, err := openMetadata(paths)
	if err != nil {
		return result, err
	}
	defer source.Close()
	first, err := source.Next(ctx)
	if err != nil {
		return result, fmt.Errorf("read first metadata frame: %w", err)
	}
	rate := source.rate
	var traceFile *os.File
	var trace *csv.Writer
	if o.Trace != "" {
		traceFile, err = os.Create(o.Trace)
		if err != nil {
			return result, err
		}
		trace = csv.NewWriter(traceFile)
		defer func() {
			trace.Flush()
			if err := trace.Error(); runErr == nil && err != nil {
				runErr = err
			}
			if err := traceFile.Close(); runErr == nil && err != nil {
				runErr = err
			}
		}()
		if err = trace.Write([]string{"elapsed_sec", "input_pts90k", "frame_number", "document_arrived", "documents_arrived", "sync_status", "offset_pictures", "document_used", "metadata_found", "metadata_time_spec", "metadata_time", "augment_status", "placements_drawn", "sync_us", "augment_us"}); err != nil {
			return result, err
		}
	}
	config.Output = o.Output
	cache := newCache(o.CacheWindow, o.CacheBytes)
	cache.indexed = o.SyncMode == "once"
	replayCtx, cancelReplay := context.WithCancel(ctx)
	defer cancelReplay()
	defer func() {
		if err := cache.failure(); err != nil {
			runErr = err
		}
	}()
	bridge := &callbacks{cache: cache, trace: trace, log: log}
	// Keep decoder, SDK calls, GPU context, encoder, and destruction on this worker.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pipeline, info, err := native.Open(replayCtx, config, bridge)
	if err != nil {
		return result, err
	}
	defer pipeline.Close()
	if uint64(info.FPSNum)*uint64(rate.Den) != uint64(rate.Num)*uint64(info.FPSDen) {
		return result, fmt.Errorf("video fps %d/%d does not match metadata %d/%d", info.FPSNum, info.FPSDen, rate.Num, rate.Den)
	}
	fmt.Fprintf(log, "%s\nsource=%dx%d fps=%d/%d metadata_parts=%d first_header=%s:%d video_delay=%s metadata_delay=%s\n", info.Build, info.Width, info.Height, info.FPSNum, info.FPSDen, len(paths), first.TimeSpec, first.Time, o.VideoDelay, o.MetadataDelay)
	fmt.Fprintf(log, "output=%s sync_mode=%s (fragmented MP4; completed fragments remain on cancellation/error)\n", o.Output, o.SyncMode)
	start := time.Now()
	bridge.start = start
	bridge.lastProgress = start
	metadataCtx, cancelMetadata := context.WithCancel(replayCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		err := replayMetadata(metadataCtx, source, first, cache, start, o.MetadataDelay)
		if errors.Is(err, context.Canceled) && metadataCtx.Err() != nil {
			err = nil
		}
		cache.finish(err)
		if err != nil {
			cancelReplay()
		}
	}()
	stopped := false
	stopMetadata := func() {
		if !stopped {
			cancelMetadata()
			<-done
			stopped = true
		}
	}
	defer stopMetadata()
	for {
		if err = replayCtx.Err(); err != nil {
			return result, err
		}
		if err = cache.failure(); err != nil {
			return result, err
		}
		dts, ok, err := pipeline.Next()
		if err != nil {
			return result, err
		}
		if !ok {
			break
		}
		if o.Duration > 0 && ticksDuration(dts) >= o.Duration {
			break
		}
		if err = waitUntil(replayCtx, start.Add(o.VideoDelay+ticksDuration(dts))); err != nil {
			return result, err
		}
		if err = pipeline.Process(); err != nil {
			return result, err
		}
	}
	if err = pipeline.Finish(); err != nil {
		return result, err
	}
	stopMetadata()
	if err = cache.failure(); err != nil {
		return result, err
	}
	result = summary{Native: pipeline.Stats(), Cache: cache.snapshot(time.Now()), Elapsed: time.Since(start)}
	if result.Native.Frames == 0 {
		return result, fmt.Errorf("no video frames decoded")
	}
	if trace != nil {
		trace.Flush()
		if err = trace.Error(); err != nil {
			return result, err
		}
	}
	pipeline.Close()
	return result, nil
}
