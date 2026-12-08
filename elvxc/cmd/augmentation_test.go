package cmd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eluv-io/avpipe"
	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/goavpipe"
	"github.com/spf13/cobra"
)

var augmentationNoop = flag.Bool("noop", false, "use the CPU-only no-op SmartFeed library in the ABR integration test")

func augmentationCommand(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	output, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, output)
	}
	return output
}

// A real 30-second fragmented MP4 part, rebased to PTS zero, becomes 15 ABR
// segments at recording time 30..60 s. The test renderer exercises callbacks and
// pixel ordering without requiring CUDA; it does not model SmartFeed geometry.
func TestAugmentationLivePartABR(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe", "cc"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s unavailable", tool)
		}
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	library := filepath.Join(dir, "test-renderer.so")
	shared := "-shared"
	if runtime.GOOS == "darwin" {
		shared = "-dynamiclib"
	}
	rendererSource := filepath.Join(root, "augmentors/tgi/sample/native/testdata/fake_sfa.c")
	if *augmentationNoop {
		rendererSource = filepath.Join(root, "augmentors/tgi/noop/smartfeed_noop.c")
	}
	augmentationCommand(t, "cc", shared, "-fPIC", "-I"+filepath.Join(root, "augmentors/tgi"), rendererSource, "-o", library)
	part := filepath.Join(dir, "live-part.mp4")
	augmentationCommand(t, "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=gray:s=64x48:r=50", "-t", "30", "-c:v", "libx264", "-preset", "ultrafast", "-crf", "0", "-g", "100", "-bf", "0", "-pix_fmt", "yuv420p", "-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709", "-video_track_timescale", "90000", "-movflags", "+frag_keyframe+empty_moov+default_base_moof", part)
	metadata := filepath.Join(dir, "metadata")
	if err := os.Mkdir(metadata, 0700); err != nil {
		t.Fatal(err)
	}
	for n := 1550; n < 3050; n++ {
		if n == 1553 {
			continue
		} // A missing document must not reuse frame 1552.
		base := filepath.Join(metadata, strconv.Itoa(n))
		if err := os.WriteFile(base+".json", []byte(`{"processingWidth":2,"processingHeight":2,"isLive":true,"hasMask":true}`), 0600); err != nil {
			t.Fatal(err)
		}
		if n != 1552 {
			if err := os.WriteFile(base+".raw", []byte{byte(180 + n%20), 255, 255, 255}, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	creative := filepath.Join(dir, "ad.png")
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(creative, pngBytes.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	command := &cobra.Command{Use: "elvxc", SilenceUsage: true}
	if err := InitTranscode(command); err != nil {
		t.Fatal(err)
	}
	cliArgs := []string{"transcode", "--copy-packaging", "ats_ts", "--filename", part, "--format", "dash", "--xc-type", "video", "--encoder", "libx264", "--preset", "ultrafast", "--profile", "high444", "--crf", "0", "--enc-width", "32", "--enc-height", "24", "--video-time-base", "90000", "--video-frame-duration-ts", "1800", "--video-seg-duration-ts", "180000", "--seg-duration", "2", "--force-keyint", "100", "--start-pts", "2700000", "--start-segment", "16", "--start-frag-index", "151", "--fade", "in", "--fade-start-frame", "0", "--fade-end-frame", "1", "--augmentor", "tgi", "--augment-metadata", metadata, "--augment-fps", "50/1", "--augment-library", library, "--augment-recording-input-pts", "9000000", "--augment-metadata-input-pts", "8910000", "--augment-creative", "CourtSide=" + creative}
	command.SetArgs(cliArgs)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	segments, err := filepath.Glob(filepath.Join(dir, "O", "O*", "chunk-stream0-*.m4s"))
	if err != nil || len(segments) != 15 {
		t.Fatalf("expected 15 ABR segments, got %d: %v", len(segments), err)
	}
	sort.Strings(segments)
	if !strings.HasSuffix(segments[0], "00016.m4s") || !strings.HasSuffix(segments[14], "00030.m4s") {
		t.Fatalf("segment numbering changed: %v", segments)
	}
	materialize := func(segment string) string {
		t.Helper()
		init, err := os.ReadFile(filepath.Join(filepath.Dir(segment), "init-stream0.m4s"))
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(segment)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, filepath.Base(segment)+".mp4")
		if err := os.WriteFile(path, append(init, data...), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	media := make([]string, len(segments))
	for i, segment := range segments {
		media[i] = materialize(segment)
	}
	firstPTS := strings.TrimSpace(string(augmentationCommand(t, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=pts", "-of", "csv=p=0", media[0])))
	if strings.Split(firstPTS, "\n")[0] != "2700000" {
		t.Fatalf("first output PTS: %s", firstPTS)
	}
	for i, segment := range media {
		packets := strings.Fields(string(augmentationCommand(t, "ffprobe", "-v", "error", "-select_streams", "v:0", "-count_packets", "-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", segment)))
		if len(packets) != 1 || packets[0] != "100" {
			t.Fatalf("segment %d packets: %v", i, packets)
		}
	}
	data, err := os.ReadFile(segments[0])
	if err != nil {
		t.Fatal(err)
	}
	mfhd := bytes.Index(data, []byte("mfhd"))
	if mfhd < 0 || mfhd+12 > len(data) || binary.BigEndian.Uint32(data[mfhd+8:mfhd+12]) != 151 {
		t.Fatal("start fragment index not preserved")
	}
	decode := func(path string) []byte {
		return augmentationCommand(t, "ffmpeg", "-hide_banner", "-loglevel", "error", "-i", path, "-f", "rawvideo", "-pix_fmt", "yuv420p", "-")
	}
	first, last := decode(media[0]), decode(media[14])
	frameSize := 32 * 24 * 3 / 2
	if len(first) != 100*frameSize || len(last) != 100*frameSize {
		t.Fatal("unexpected decoded frame counts")
	}
	if first[0] > 20 {
		t.Fatalf("augmentation ran after fade: first luma=%d", first[0])
	}
	if *augmentationNoop {
		// Compare the complete decoded output with the ordinary, augmentation-off
		// job. Every Y/U/V byte must agree across all 15 segments.
		baseline := &cobra.Command{Use: "elvxc", SilenceUsage: true}
		if err := InitTranscode(baseline); err != nil {
			t.Fatal(err)
		}
		end := 0
		for i, arg := range cliArgs {
			if arg == "--augmentor" {
				end = i
				break
			}
		}
		if end == 0 {
			t.Fatal("missing augmentation options")
		}
		baseline.SetArgs(append([]string(nil), cliArgs[:end]...))
		if err := baseline.Execute(); err != nil {
			t.Fatal(err)
		}
		all, err := filepath.Glob(filepath.Join(dir, "O", "O*", "chunk-stream0-*.m4s"))
		if err != nil {
			t.Fatal(err)
		}
		original := map[string]bool{}
		for _, segment := range segments {
			original[segment] = true
		}
		var baselineSegments []string
		for _, segment := range all {
			if !original[segment] {
				baselineSegments = append(baselineSegments, segment)
			}
		}
		sort.Strings(baselineSegments)
		if len(baselineSegments) != 15 {
			t.Fatalf("baseline produced %d segments", len(baselineSegments))
		}
		for i, segment := range baselineSegments {
			// materialize uses basenames, so decode the augmented file before
			// materializing the corresponding baseline segment at that name.
			got := decode(media[i])
			want := decode(materialize(segment))
			if !bytes.Equal(got, want) {
				t.Fatalf("no-op changed decoded Y/U/V bytes in segment %d", i)
			}
		}
		t.Log("NO-OP: 30 s, 1500 frames, 15 ABR segments match augmentation-disabled output")
	} else {
		if first[frameSize] != byte(180+1551%20) {
			t.Fatalf("wrong frame metadata: second luma=%d", first[frameSize])
		}
		for _, n := range []int{2, 3} {
			if first[n*frameSize] != first[n*frameSize+10*32+10] {
				t.Fatalf("missing metadata/mask reused prior frame at %d", n)
			}
		}
		if last[99*frameSize] != byte(180+3049%20) {
			t.Fatalf("last frame/decoder drain not augmented: %d", last[99*frameSize])
		}
		if first[frameSize+6*32+6] == first[frameSize] {
			t.Fatal("renderer patch did not scale with video")
		}
		t.Log(fmt.Sprintf("30 s, 1500 frames, 15 ABR segments; PTS/segment/fragment numbering and pre-filter rendering verified"))
	}

	for _, tc := range []struct {
		name     string
		status   augmentors.Status
		metadata *augmentors.Metadata
		err      error
	}{
		{name: "timeout", status: augmentors.NotYet},
		{name: "source-error", err: errors.New("test metadata source failure")},
		{name: "renderer-error", status: augmentors.Available, metadata: &augmentors.Metadata{Document: []byte("{}"), Mask: []byte{255}, Width: 1, Height: 1}},
	} {
		if *augmentationNoop && tc.name == "renderer-error" {
			continue
		} // No-op does not emulate rendering failures.
		t.Run(tc.name, func(t *testing.T) {
			source := &augmentationTestSource{status: tc.status, metadata: tc.metadata, err: tc.err}
			p := augmentationAPIParams(t, part, library, source, filepath.Join(dir, tc.name))
			if err := avpipe.Xc(p); !errors.Is(err, avpipe.EAV_AUGMENTATION) {
				t.Fatalf("expected augmentation failure: %v", err)
			}
			if source.closed.Load() != 1 {
				t.Fatalf("closed %d times", source.closed.Load())
			}
		})
	}
	t.Run("cancel-wait", func(t *testing.T) {
		source := &augmentationTestSource{status: augmentors.NotYet, first: make(chan struct{})}
		p := augmentationAPIParams(t, part, library, source, filepath.Join(dir, "cancel"))
		p.Augmentation.WaitMS = 1000
		h, err := avpipe.XcInit(p)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- avpipe.XcRun(h) }()
		select {
		case <-source.first:
		case <-time.After(5 * time.Second):
			t.Fatal("callback was not reached")
		}
		if err := avpipe.XcCancel(h); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if !errors.Is(err, avpipe.EAV_CANCELLED) {
				t.Fatalf("cancelled run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancel did not unblock metadata wait")
		}
		if err := avpipe.XcFini(h); err != nil {
			t.Fatal(err)
		}
		if source.closed.Load() != 1 {
			t.Fatalf("closed %d times", source.closed.Load())
		}
	})
}

type augmentationTestSource struct {
	status   augmentors.Status
	metadata *augmentors.Metadata
	err      error
	closed   atomic.Int32
	first    chan struct{}
	once     sync.Once
}

func (s *augmentationTestSource) At(augmentors.Position) (*augmentors.Metadata, augmentors.Status, error) {
	if s.first != nil {
		s.once.Do(func() { close(s.first) })
	}
	return s.metadata, s.status, s.err
}
func (s *augmentationTestSource) Close() error { s.closed.Add(1); return nil }

func augmentationAPIParams(t *testing.T, part, library string, source augmentors.Source, dir string) *goavpipe.XcParams {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, dir)
	if err != nil {
		t.Fatal(err)
	}
	goavpipe.InitUrlIOHandler(part, &elvxcInputOpener{}, &elvxcOutputOpener{dir: relative})
	p := goavpipe.NewXcParams()
	p.Url = part
	p.XcType = goavpipe.XcVideo
	p.Format = "dash"
	p.Profile = "high"
	p.Preset = "ultrafast"
	p.VideoTimeBase = 90000
	p.VideoSegDurationTs = 180000
	p.SegDuration = "2"
	p.ForceKeyInt = 100
	p.Augmentation = &augmentors.Config{Kind: "tgi", Library: library, Rate: augmentors.FrameRate{Num: 50, Den: 1}, CUDADevice: -1, WaitMS: 20, Creatives: []augmentors.Creative{{Name: "CourtSide", Width: 1, Height: 1, BGRA: []byte{0, 0, 255, 255}}}}
	p.AugmentationSource = source
	return p
}
