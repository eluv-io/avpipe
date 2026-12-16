package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/tgi"
	"github.com/eluv-io/avpipe/goavpipe"
	"github.com/spf13/cobra"
	"image"
	"image/png"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func syncFixture(t *testing.T, mode string) (string, string) {
	t.Helper()
	for _, tool := range []string{"cc", "ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	shared := "-shared"
	if runtime.GOOS == "darwin" {
		shared = "-dynamiclib"
	}
	args := []string{shared, "-fPIC", "-pthread", "-I" + filepath.Join(root, "augmentors", "tgi", "sdk"), filepath.Join(root, "augmentors", "tgi", "testdata", "sync_renderer.c"), "-o", filepath.Join(dir, "sync.so")}
	if mode == "once" {
		args = append(args, "-DTEST_FAIL_AFTER_ACQUISITION=1")
	}
	augmentationCommand(t, "cc", args...)
	var imageData bytes.Buffer
	if err = png.Encode(&imageData, image.NewNRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "ad.png"), imageData.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	writer := tgi.NewWriter(&data, 0)
	program := &tgi.Program{SchemaVersion: 1, ProcessingSize: &tgi.Size{Width: 2, Height: 2}, TimeRate: &tgi.Rational{Num: 25, Den: 1}}
	if err = writer.WriteProgram(0, program); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 150; n++ {
		if n == 12 {
			continue
		}
		mask, err := tgi.NewMaskRegion(0, 0, 2, 2, []byte{byte(180 + n%50), 255, 255, 255}, tgi.MaskZlib)
		if err != nil {
			t.Fatal(err)
		}
		doc := []byte(fmt.Sprintf(`{"timecode":"00:00:00:00","frameHash":{"hashes":{"DHash":"1","PHash":"2"}},"test_frame":%d}`, n))
		if err = writer.WriteFrame(uint64(347052+n), &tgi.Frame{Document: doc, Mask: []*tgi.MaskRegion{mask}}); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile(filepath.Join(dir, "reference.mads"), data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	config := augmentors.Config{Kind: "tgi", TGI: &augmentors.TGIConfig{Metadata: "reference.mads", Library: "sync.so", SyncMode: mode, Creatives: map[string]string{"CourtSide": "ad.png"}}}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "augmentor.json")
	if err = os.WriteFile(path, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(dir, "source.ts")
	augmentationCommand(t, "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=gray:s=64x48:r=25", "-t", "4", "-c:v", "libx264", "-preset", "ultrafast", "-g", "25", "-bf", "0", "-pix_fmt", "yuv420p", "-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709", "-f", "mpegts", video)
	return path, video
}
func syncArgs(video, config string) []string {
	return []string{"transcode", "--filename", video, "--format", "dash", "--xc-type", "video", "--copy-packaging", "ats_ts", "--encoder", "libx264", "--preset", "ultrafast", "--profile", "high444", "--crf", "0", "--enc-width", "32", "--enc-height", "24", "--video-time-base", "90000", "--video-frame-duration-ts", "3600", "--video-seg-duration-ts", "90000", "--seg-duration", "1", "--force-keyint", "25", "--start-pts", "900000", "--start-segment", "11", "--start-frag-index", "101", "--augmentor", config}
}

// Isolate CLI/global handler state and bound network test failures with a process timeout.
func TestAugmentationCLIHelper(t *testing.T) {
	if os.Getenv("AVPIPE_SYNC_CLI_TEST") != "1" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("AVPIPE_SYNC_CLI_ARGS")), &args); err != nil {
		t.Fatal(err)
	}
	command := &cobra.Command{Use: "elvxc", SilenceUsage: true}
	if err := InitTranscode(command); err != nil {
		t.Fatal(err)
	}
	command.SetArgs(args)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
}
func syncCLIProcess(t *testing.T, dir string, args []string) (*exec.Cmd, *bytes.Buffer, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, exe, "-test.run=^TestAugmentationCLIHelper$", "-test.v")
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	command.Env = append(os.Environ(), "AVPIPE_SYNC_CLI_TEST=1", "AVPIPE_SYNC_CLI_ARGS="+string(encoded))
	command.Dir = dir
	var log bytes.Buffer
	command.Stdout = &log
	command.Stderr = &log
	return command, &log, cancel
}
func verifySyncOutput(t *testing.T, dir, mode string) {
	t.Helper()
	segments, err := filepath.Glob(filepath.Join(dir, "O", "O*", "chunk-stream0-*.m4s"))
	if err != nil || len(segments) == 0 {
		t.Fatalf("no segments: %v", err)
	}
	first := segments[0]
	if filepath.Base(first) != "chunk-stream0-00011.m4s" {
		t.Fatal(first)
	}
	init, err := os.ReadFile(filepath.Join(filepath.Dir(first), "init-stream0.m4s"))
	if err != nil {
		t.Fatal(err)
	}
	media, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "first.mp4")
	if err = os.WriteFile(file, append(init, media...), 0600); err != nil {
		t.Fatal(err)
	}
	decoded := augmentationCommand(t, "ffmpeg", "-v", "error", "-i", file, "-f", "rawvideo", "-pix_fmt", "yuv420p", "-")
	size := 32 * 24 * 3 / 2
	if len(decoded) < 16*size {
		t.Fatalf("too few frames: %d", len(decoded)/size)
	}
	expected := byte(196)
	if mode == "once" {
		expected = 195
	}
	if decoded[4*size] != 184 || decoded[15*size] != expected {
		t.Fatalf("wrong metadata selection: acquisition=%d frame15=%d expected=%d", decoded[4*size], decoded[15*size], expected)
	}
	if decoded[12*size] == 192 {
		t.Fatal("missing metadata was rendered")
	}
	pts := strings.TrimSpace(string(augmentationCommand(t, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=pts", "-of", "csv=p=0", file)))
	if strings.Split(pts, "\n")[0] != "900000" {
		t.Fatalf("output origin changed: %s", pts)
	}
}
func TestAugmentationMADSCLI(t *testing.T) {
	for _, mode := range []string{"continuous", "once"} {
		t.Run(mode, func(t *testing.T) {
			config, video := syncFixture(t, mode)
			dir := filepath.Dir(config)
			command, log, cancel := syncCLIProcess(t, dir, syncArgs(video, config))
			defer cancel()
			if err := command.Run(); err != nil {
				t.Fatalf("%v\n%s", err, log)
			}
			verifySyncOutput(t, dir, mode)
		})
	}
}
func TestAugmentationLiveUDP(t *testing.T) {
	for _, mode := range []string{"continuous", "once"} {
		t.Run(mode, func(t *testing.T) {
			config, video := syncFixture(t, mode)
			dir := filepath.Dir(config)
			socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			port := socket.LocalAddr().(*net.UDPAddr).Port
			socket.Close()
			input := "udp://127.0.0.1:" + strconv.Itoa(port) + "?timeout=3000000"
			args := append(syncArgs(input, config), "--duration-ts", "180000", "--connection-timeout", "5")
			command, log, cancel := syncCLIProcess(t, dir, args)
			defer cancel()
			if err = command.Start(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(500 * time.Millisecond)
			replayCtx, replayCancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer replayCancel()
			replay := exec.CommandContext(replayCtx, "ffmpeg", "-hide_banner", "-loglevel", "error", "-re", "-i", video, "-map", "0:v:0", "-c:v", "copy", "-f", "mpegts", fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", port))
			replayLog, replayErr := replay.CombinedOutput()
			if err = command.Wait(); err != nil {
				t.Fatalf("live xc: %v\n%s\nreplay: %v %s", err, log, replayErr, replayLog)
			}
			if replayErr != nil {
				t.Fatalf("replay: %v %s", replayErr, replayLog)
			}
			verifySyncOutput(t, dir, mode)
		})
	}
}
func TestAugmentorJSONValidation(t *testing.T) {
	config, _ := syncFixture(t, "once")
	command := &cobra.Command{}
	augmentationFlags(command)
	if err := command.ParseFlags([]string{"--augmentor", config}); err != nil {
		t.Fatal(err)
	}
	params := goavpipe.NewXcParams()
	factory, err := configureAugmentation(command, params)
	if err != nil {
		t.Fatal(err)
	}
	if params.Augmentation.TGI.SyncMode != "once" || params.Augmentation.Rate.Num != 25 {
		t.Fatal(params.Augmentation)
	}
	first, _ := factory.Source()
	defer first.Close()
	second, _ := factory.Source()
	defer second.Close()
	a, _, _ := first.(augmentors.ReferenceSource).Query(augmentors.Request{Operation: augmentors.NextDocument})
	b, _, _ := second.(augmentors.ReferenceSource).Query(augmentors.Request{Operation: augmentors.NextDocument})
	if a.Key != b.Key {
		t.Fatal("shared metadata cursor")
	}
	if err = os.WriteFile(config, []byte(`{"type":"tgi","tgi":{"sync_mode":"wrong","metadata":"reference.mads"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = configureAugmentation(command, params); err == nil {
		t.Fatal("accepted invalid sync mode")
	}
}
