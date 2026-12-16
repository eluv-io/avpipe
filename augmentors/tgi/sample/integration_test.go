//go:build cgo && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/tgi"
)

func command(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	output, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, output)
	}
	return output
}
func fixture(t *testing.T) (options, string) {
	t.Helper()
	for _, tool := range []string{"cc", "ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	dir := t.TempDir()
	video := filepath.Join(dir, "source.ts")
	command(t, "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=gray:s=64x48:r=25", "-frames:v", "30", "-c:v", "libx264", "-preset", "medium", "-g", "25", "-bf", "2", "-pix_fmt", "yuv420p", "-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709", "-f", "mpegts", video)
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewNRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	imagePath := filepath.Join(dir, "ad.png")
	if err := os.WriteFile(imagePath, pngData.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	for i, r := range [][2]int{{0, 10}, {10, 30}} {
		writePart(t, filepath.Join(dir, fmt.Sprintf("part%d", i)), r[0], r[1], false)
	}
	manifest := filepath.Join(dir, "metadata.txt")
	if err := os.WriteFile(manifest, []byte("part0\npart1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	o := options{Video: video, Manifest: manifest, Output: filepath.Join(dir, "output.mp4"), Library: compileSDK(t, dir), Creatives: creativeFlags{"CourtSide=" + imagePath}, CUDADevice: -1, VideoDelay: 200 * time.Millisecond, CacheWindow: time.Minute, CacheBytes: 4 << 20, Filter: "scale=32:24", Preset: "ultrafast", CRF: "0", Trace: filepath.Join(dir, "trace.csv")}
	return o, dir
}
func compileSDK(t *testing.T, dir string, defines ...string) string {
	t.Helper()
	shared := "-shared"
	if runtime.GOOS == "darwin" {
		shared = "-dynamiclib"
	}
	name := fmt.Sprintf("sdk-%d.so", len(defines))
	if len(defines) > 0 {
		name = strings.ReplaceAll(defines[0], "=", "-") + ".so"
	}
	library := filepath.Join(dir, name)
	args := []string{shared, "-fPIC", "-std=c11", "-Wall", "-Wextra", "-I" + filepath.Join("..", "sdk")}
	for _, define := range defines {
		args = append(args, "-D"+define)
	}
	args = append(args, filepath.Join("..", "testdata", "sync_renderer.c"), "-o", library, "-lpthread")
	command(t, "cc", args...)
	return library
}
func TestLiveSyncAndRender(t *testing.T) {
	o, _ := fixture(t)
	started := time.Now()
	var log bytes.Buffer
	stats, err := run(context.Background(), o, &log)
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	elapsed := time.Since(started)
	if elapsed < 1300*time.Millisecond {
		t.Fatalf("replay ran faster than live: %s", elapsed)
	}
	if stats.Native.Frames != 30 || stats.Native.Unsynced != 4 || stats.Native.Augmented != 25 || stats.Native.Missing != 1 || stats.Native.Offsets != 2 {
		t.Fatalf("stats %+v\n%s", stats, log.String())
	}
	if stats.Cache.Arrived != 30 || stats.Native.DocumentsUsed != 30 || stats.Native.FramesOutOfSequence != 0 {
		t.Fatalf("stats %+v", stats)
	}
	if stats.Cache.Bytes >= 30*1280*720 {
		t.Fatal("cache expanded mask images")
	}
	frames := command(t, "ffmpeg", "-v", "error", "-i", o.Output, "-f", "rawvideo", "-pix_fmt", "yuv420p", "-")
	size := 32 * 24 * 3 / 2
	if len(frames) != 30*size {
		t.Fatalf("output has %d bytes", len(frames))
	}
	if frames[0] == 184 {
		t.Fatal("acquisition frame was rendered")
	}
	if frames[4*size] != 184 {
		t.Fatalf("first matched frame pixel=%d", frames[4*size])
	}
	if frames[15*size] != 196 {
		t.Fatalf("offset change did not select next metadata: %d", frames[15*size])
	}
	if frames[4*size+6*32+6] == 184 {
		t.Fatal("render patch was not scaled by post-render filter")
	}
	if frames[29*size] == 209 {
		t.Fatal("missing document reused metadata")
	}
	traceFile, err := os.Open(o.Trace)
	if err != nil {
		t.Fatal(err)
	}
	defer traceFile.Close()
	rows, err := csv.NewReader(traceFile).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 31 {
		t.Fatalf("trace rows %d", len(rows))
	}
	if rows[5][7] != "p0-r4" || rows[16][7] != "p1-r6" || rows[16][10] != "347052" {
		t.Fatalf("trace did not use opaque keys and independent timestamps: %v / %v", rows[5], rows[16])
	}
	probe := command(t, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "frame=pts_time", "-of", "csv=p=0", o.Output)
	if !bytes.HasPrefix(probe, []byte("0.000000")) {
		t.Fatalf("output was not rebased: %s", probe)
	}
}
func TestLiveSampleFailureAndCancellation(t *testing.T) {
	o, dir := fixture(t)
	sentinel := []byte("preserve existing output")
	if err := os.WriteFile(o.Output, sentinel, 0600); err != nil {
		t.Fatal(err)
	}
	t.Run("ABI", func(t *testing.T) {
		bad := o
		bad.Library = compileSDK(t, dir, "TEST_ABI=1")
		if _, err := run(context.Background(), bad, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "expected 2") {
			t.Fatal(err)
		}
		data, err := os.ReadFile(o.Output)
		if err != nil || !bytes.Equal(data, sentinel) {
			t.Fatal("ABI failure touched output before initialization", err)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		delayed := o
		delayed.VideoDelay = 2 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		began := time.Now()
		_, err := run(ctx, delayed, &bytes.Buffer{})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > time.Second {
			t.Fatalf("cancel: %v after %s", err, time.Since(began))
		}
	})
	t.Run("metadata error interrupts pacing", func(t *testing.T) {
		part := filepath.Join(dir, "truncated")
		writePart(t, part, 0, 2, false)
		data, err := os.ReadFile(part)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(part, data[:len(data)-1], 0600); err != nil {
			t.Fatal(err)
		}
		manifest := filepath.Join(dir, "truncated.txt")
		if err = os.WriteFile(manifest, []byte(part+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		bad := o
		bad.Manifest = manifest
		bad.VideoDelay = 2 * time.Second
		began := time.Now()
		_, err = run(context.Background(), bad, &bytes.Buffer{})
		if !errors.Is(err, io.ErrUnexpectedEOF) || time.Since(began) > time.Second {
			t.Fatalf("metadata error: %v after %s", err, time.Since(began))
		}
	})
	t.Run("damaged", func(t *testing.T) {
		part := filepath.Join(dir, "damaged")
		writePart(t, part, 0, 30, true)
		manifest := filepath.Join(dir, "damaged.txt")
		if err := os.WriteFile(manifest, []byte(part+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		damaged := o
		damaged.Manifest = manifest
		if _, err := run(context.Background(), damaged, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "status 5") {
			t.Fatal(err)
		}
	})
	data, err := os.ReadFile(o.Output)
	if err != nil || !bytes.Contains(data, []byte("moov")) {
		t.Fatal("failed job did not retain initialized fragmented output", err)
	}
}
func TestNeverSyncStillProducesLiveOutput(t *testing.T) {
	o, dir := fixture(t)
	o.Library = compileSDK(t, dir, "TEST_NEVER_SYNC=1")
	stats, err := run(context.Background(), o, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Native.Frames != 30 || stats.Native.Unsynced != 30 || stats.Native.Augmented != 0 {
		t.Fatalf("%+v", stats)
	}
	count := strings.TrimSpace(string(command(t, "ffprobe", "-v", "error", "-count_frames", "-select_streams", "v:0", "-show_entries", "stream=nb_read_frames", "-of", "default=noprint_wrappers=1:nokey=1", o.Output)))
	if n, _ := strconv.Atoi(count); n != 30 {
		t.Fatalf("pass-through frames %q", count)
	}
}

// A snapshot taken before run returns must already contain decodable video.
func TestFragmentedOutputReadableDuringRun(t *testing.T) {
	o, dir := fixture(t)
	os.Remove(o.Video)
	command(t, "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=gray:s=64x48:r=25", "-frames:v", "100", "-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-bf", "0", "-pix_fmt", "yuv420p", "-f", "mpegts", o.Video)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := run(ctx, o, &bytes.Buffer{})
		done <- err
	}()
	defer func() {
		cancel()
		<-done
	}()
	deadline := time.Now().Add(8 * time.Second)
	var snapshot []byte
	for time.Now().Before(deadline) {
		data, _ := os.ReadFile(o.Output)
		if bytes.Contains(data, []byte("moof")) && bytes.Contains(data, []byte("mdat")) {
			snapshot = data
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if snapshot == nil {
		t.Fatal("no fragment published while processing")
	}
	select {
	case err := <-done:
		done <- err // Keep deferred cleanup balanced.
		t.Fatalf("processing ended before live snapshot: %v", err)
	default:
	}
	path := filepath.Join(dir, "snapshot.mp4")
	if err := os.WriteFile(path, snapshot, 0600); err != nil {
		t.Fatal(err)
	}
	decoded := command(t, "ffmpeg", "-v", "error", "-i", path, "-f", "rawvideo", "-pix_fmt", "yuv420p", "-")
	if len(decoded) == 0 {
		t.Fatal("live fragment contains no decodable frames")
	}
	cancel()
	// Let cleanup close the file before checking that cancellation retained it.
	err := <-done
	done <- err
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	data, err := os.ReadFile(o.Output)
	if err != nil || len(data) < len(snapshot) {
		t.Fatal("cancellation discarded published fragments", err)
	}
}

func TestSyncOnceUsesMetadataIndex(t *testing.T) {
	for _, spec := range []augmentors.TimeSpec{augmentors.FrameNumber, augmentors.FrameOffset} {
		t.Run(spec.String(), func(t *testing.T) {
			o, dir := fixture(t)
			o.SyncMode = "once"
			// Any syncer call after acquisition fails: fixed lookup must bypass it.
			o.Library = compileSDK(t, dir, "TEST_FAIL_AFTER_ACQUISITION=1")
			var manifest strings.Builder
			for i, bounds := range [][2]int{{0, 10}, {10, 30}} {
				path := filepath.Join(dir, fmt.Sprintf("indexed-%d", i))
				var data bytes.Buffer
				w, err := tgi.NewWriterWithTimeSpec(&data, 0, spec)
				if err != nil {
					t.Fatal(err)
				}
				p := &tgi.Program{SchemaVersion: 1, ProcessingSize: &tgi.Size{Width: 2, Height: 2}, TimeRate: &tgi.Rational{Num: 25, Den: 1}}
				if err := w.WriteProgram(0, p); err != nil {
					t.Fatal(err)
				}
				for n := bounds[0]; n < bounds[1]; n++ {
					if n == 12 {
						continue
					} // Missing record must not shift later matches.
					stamp := uint64(347052 + n)
					mask, err := tgi.NewMaskRegion(0, 0, 2, 2, []byte{byte(180 + n), 255, 255, 255}, tgi.MaskZlib)
					if err != nil {
						t.Fatal(err)
					}
					if err = w.WriteFrame(stamp, &tgi.Frame{Document: []byte(fmtJSON(n, false)), Mask: []*tgi.MaskRegion{mask}}); err != nil {
						t.Fatal(err)
					}
				}
				if err = os.WriteFile(path, data.Bytes(), 0600); err != nil {
					t.Fatal(err)
				}
				fmt.Fprintln(&manifest, path)
			}
			o.Manifest = filepath.Join(dir, "indexed.txt")
			if err := os.WriteFile(o.Manifest, []byte(manifest.String()), 0600); err != nil {
				t.Fatal(err)
			}
			stats, err := run(context.Background(), o, &bytes.Buffer{})
			if err != nil {
				t.Fatal(err)
			}
			if stats.Native.Frames != 30 || stats.Native.Unsynced != 4 || stats.Native.Offsets != 1 || stats.Native.Missing != 1 || stats.Native.Augmented != 25 {
				t.Fatalf("%+v", stats)
			}
			frames := command(t, "ffmpeg", "-v", "error", "-i", o.Output, "-f", "rawvideo", "-pix_fmt", "yuv420p", "-")
			size := 32 * 24 * 3 / 2
			if len(frames) != 30*size || frames[15*size] != 195 || frames[29*size] != 209 {
				t.Fatal("fixed mapping followed SDK offset change or lost final metadata")
			}
			file, err := os.Open(o.Trace)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			rows, err := csv.NewReader(file).ReadAll()
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 31 || rows[5][5] != "NEW_OFFSET" {
				t.Fatal("missing acquisition trace")
			}
			for _, row := range rows[6:] {
				if row[5] != "FIXED_OFFSET" || row[13] != "0" {
					t.Fatalf("SDK used after acquisition: %v", row)
				}
			}
			if rows[13][8] != "false" || rows[14][8] != "true" {
				t.Fatal("metadata gap shifted subsequent lookup")
			}
		})
	}
}
