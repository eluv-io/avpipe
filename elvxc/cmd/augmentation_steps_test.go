package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/eluv-io/avpipe/augmentors"
)

func setStepArg(args []string, name, value string) []string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == name {
			args[i+1] = value
			return args
		}
	}
	return append(args, name, value)
}
func writeStepConfig(t *testing.T, path string, config augmentors.Config) {
	t.Helper()
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
func runStepCLI(t *testing.T, dir string, args []string) {
	t.Helper()
	command, log, cancel := syncCLIProcess(t, dir, args)
	defer cancel()
	if err := command.Run(); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
}

func TestAugmentationIngestThenABR(t *testing.T) {
	for _, test := range []struct {
		bypass, live, bframes bool
		mode                  string
	}{{false, false, true, "once"}, {true, false, true, "once"}, {false, true, false, "continuous"}, {true, true, false, "once"}} {
		t.Run(fmt.Sprintf("bypass-%t-live-%t", test.bypass, test.live), func(t *testing.T) {
			configPath, video := syncFixture(t, test.mode)
			dir := filepath.Dir(configPath)
			root, err := filepath.Abs("../..")
			if err != nil {
				t.Fatal(err)
			}
			shared := "-shared"
			if runtime.GOOS == "darwin" {
				shared = "-dynamiclib"
			}
			// No renderer entry points: ingest must load only the CPU sync API.
			syncLibrary := filepath.Join(dir, "sync-only.so")
			args := []string{shared, "-fPIC", "-pthread", "-I" + filepath.Join(root, "augmentors/tgi/sdk"), filepath.Join(root, "augmentors/tgi/testdata/sync_renderer.c"), "-o", syncLibrary}
			for _, symbol := range []string{"sfa_init", "sfa_augment", "sfa_get_stats", "sfa_last_error", "sfa_destroy"} {
				args = append(args, "-D"+symbol+"=unused_"+symbol)
			}
			augmentationCommand(t, "cc", args...)
			// No syncer entry points: ABR must load only the render API.
			renderLibrary := filepath.Join(dir, "render-only.so")
			augmentationCommand(t, "cc", shared, "-fPIC", "-pthread", "-I"+filepath.Join(root, "augmentors/tgi"), filepath.Join(root, "augmentors/tgi/testdata/fake_sfa.c"), "-o", renderLibrary)
			var config augmentors.Config
			raw, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(raw, &config); err != nil {
				t.Fatal(err)
			}
			config.TGI.Mode = "sync"
			config.TGI.Library = syncLibrary
			config.TGI.SyncOutput = "sync-info.json"
			config.TGI.TimelineID = "two-step-demo"
			config.TGI.Creatives = nil
			writeStepConfig(t, configPath, config)
			args = setStepArg(syncArgs(video, configPath), "--format", "fmp4-segment")
			args = setStepArg(args, "--start-pts", "0")
			args = setStepArg(args, "--enc-width", "64")
			args = setStepArg(args, "--enc-height", "48")
			if test.bypass {
				args = append(args, "--bypass")
			}
			if test.bframes {
				if err = os.Remove(video); err != nil {
					t.Fatal(err)
				}
				augmentationCommand(t, "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=gray:s=64x48:r=25", "-t", "4", "-c:v", "libx264", "-preset", "medium", "-g", "25", "-bf", "2", "-pix_fmt", "yuv420p", "-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709", "-f", "mpegts", video)
			}
			expectedParts := 4
			if test.live {
				runStepLive(t, dir, video, args)
				expectedParts = 3
			} else {
				runStepCLI(t, dir, args)
			}
			data, err := os.ReadFile(filepath.Join(dir, "sync-info.json"))
			if err != nil {
				t.Fatal(err)
			}
			var state augmentors.SyncInfo
			if err = json.Unmarshal(data, &state); err != nil {
				t.Fatal(err)
			}
			if err = state.Validate(); err != nil {
				t.Fatalf("%v\n%s", err, data)
			}
			parts, err := filepath.Glob(filepath.Join(dir, "O", "O*", "fmp4-vsegment0-*.mp4"))
			if err != nil || len(parts) != expectedParts {
				t.Fatalf("parts=%v err=%v\n%s", parts, err, data)
			}
			expectedMappings := 1
			if test.mode == "continuous" {
				expectedMappings = 2
			}
			if len(state.Mappings) != expectedMappings || len(state.Parts) != expectedParts || state.Mappings[0].MetadataFrame != 347056 {
				t.Fatalf("incorrect sync info: %s", data)
			}
			var decodedIngest []byte
			for _, part := range parts {
				decodedIngest = append(decodedIngest, augmentationCommand(t, "ffmpeg", "-v", "error", "-i", part, "-f", "rawvideo", "-pix_fmt", "yuv420p", "-")...)
			}
			source := augmentationCommand(t, "ffmpeg", "-v", "error", "-i", video, "-f", "rawvideo", "-pix_fmt", "yuv420p", "-")
			if len(decodedIngest) != expectedParts*25*64*48*3/2 || !bytes.Equal(source[:len(decodedIngest)], decodedIngest) {
				t.Fatalf("sync-only ingest changed pixels or dropped frames: source=%d ingest=%d", len(source), len(decodedIngest))
			}
			for _, index := range []int{0, 2} {
				config.TGI.Mode = "render"
				config.TGI.Library = renderLibrary
				config.TGI.SyncInput = "sync-info.json"
				config.TGI.SyncOutput = ""
				config.TGI.Creatives = map[string]string{"CourtSide": "ad.png"}
				writeStepConfig(t, configPath, config)
				args = syncArgs(parts[index], configPath)
				// Deliberately use an unrelated output PTS: lookup is part/source based.
				args = setStepArg(args, "--start-pts", "7200000")
				runStepCLI(t, dir, args)
				segment := filepath.Join(dir, "O", "O1", "chunk-stream0-00011.m4s")
				init, err := os.ReadFile(filepath.Join(filepath.Dir(segment), "init-stream0.m4s"))
				if err != nil {
					t.Fatal(err)
				}
				media, err := os.ReadFile(segment)
				if err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(dir, fmt.Sprintf("abr-%d.mp4", index))
				if err = os.WriteFile(file, append(init, media...), 0600); err != nil {
					t.Fatal(err)
				}
				frames := augmentationCommand(t, "ffmpeg", "-v", "error", "-i", file, "-f", "rawvideo", "-pix_fmt", "yuv420p", "-")
				size := 32 * 24 * 3 / 2
				first, last := byte(180), byte(195)
				if test.mode == "continuous" {
					last++
					if index > 0 {
						first++
					}
				}
				if len(frames) != 25*size || (index > 0 && frames[0] != first) || frames[15*size] != last {
					t.Fatalf("wrong part metadata for part %d: bytes=%d first=%d frame15=%d\n%s", index, len(frames), frames[0], frames[15*size], data)
				}
				if index == 0 && (frames[0] != frames[10*32+10] || frames[4*size] != 184) {
					t.Fatal("mapping applied before acquisition or failed at accepted frame")
				}
				if index == 0 && frames[12*size] == 192 {
					t.Fatal("missing metadata was applied")
				}
			}
		})
	}
}

func runStepLive(t *testing.T, dir, video string, args []string) {
	t.Helper()
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := socket.LocalAddr().(*net.UDPAddr).Port
	socket.Close()
	args = setStepArg(args, "--filename", "udp://127.0.0.1:"+strconv.Itoa(port)+"?timeout=3000000")
	args = setStepArg(args, "--duration-ts", "270000")
	command, log, cancel := syncCLIProcess(t, dir, args)
	defer cancel()
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	ctx, stop := context.WithTimeout(context.Background(), 8*time.Second)
	defer stop()
	replay := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error", "-re", "-i", video, "-map", "0:v:0", "-c:v", "copy", "-f", "mpegts", fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", port))
	replayLog, replayErr := replay.CombinedOutput()
	if err = command.Wait(); err != nil {
		t.Fatalf("live ingest: %v\n%s\nreplay %v %s", err, log, replayErr, replayLog)
	}
	if replayErr != nil {
		t.Fatalf("replay %v %s", replayErr, replayLog)
	}
}
