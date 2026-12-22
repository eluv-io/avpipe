package xc_test

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/eluv-io/avpipe"
	"github.com/eluv-io/avpipe/goavpipe"
	"github.com/eluv-io/avpipe/xc"
	"github.com/stretchr/testify/require"
)

const (
	tsStartFps      = 25
	tsStartGopSec   = 2
	tsStartSegSec   = 10.0
	tsStartFrameSec = 1024.0 / 48000 // One AAC frame
)

// TestMezTsFileStart verifies fmp4-segment mezzanine generation from mid-stream MPEG-TS cuts, where
// timestamps start far from 0 and ~1s of undecodable video precedes the first key frame. Output parts
// must be cut at the target segment duration from the start of the output, with audio and video aligned
// to the first video key frame. Because source audio and video end together, matching total durations
// confirms they started at the same point.
func TestMezTsFileStart(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required to generate test media")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	require.NoError(t, err, "ffprobe is required to verify output streams")

	dir := filepath.Join(testOutBase, "xc_test."+t.Name())
	resetDir(t, dir)

	source := filepath.Join(dir, "source.ts")
	makeTsCut(t, ffmpeg, ffprobe, source, "2822", "48000", true)
	// Audio starts ~0.1s before the 33-bit PTS wrap (95443.718s) and video ~0.1s after
	wrapped := filepath.Join(dir, "wrapped.ts")
	makeTsCut(t, ffmpeg, ffprobe, wrapped, "95441.36", "48000", true)
	audioOnly := filepath.Join(dir, "audio_only.ts")
	makeTsCut(t, ffmpeg, ffprobe, audioOnly, "2822", "48000", false)
	// Different sample rates (48 kHz and 44.1 kHz) so the join filter emits frames on packets from
	// either input stream, exercising per-output-stream PTS rebasing in encode_frame
	mixedRates := filepath.Join(dir, "mixed_rates.ts")
	makeTsCut(t, ffmpeg, ffprobe, mixedRates, "2822", "44100", true)

	type job struct {
		xcType     goavpipe.XcType
		audioIndex []int32
		bypass     bool
		live       bool
	}
	for _, tc := range []struct {
		name   string
		source string
		jobs   []job // All jobs write to the same directory
		audio  []string
		video  bool
	}{
		{"AllStreams", source, []job{{xcType: goavpipe.XcAll, audioIndex: []int32{1, 2}}}, []string{"asegment0-", "asegment1-"}, true},
		{"SeparateJobs", source, []job{{xcType: goavpipe.XcVideo}, {xcType: goavpipe.XcAudio, audioIndex: []int32{1}}}, []string{"asegment0-"}, true},
		{"Bypass", source, []job{{xcType: goavpipe.XcAll, audioIndex: []int32{1}, bypass: true}}, []string{"asegment0-"}, true},
		{"AudioJoin", mixedRates, []job{{xcType: goavpipe.XcVideo}, {xcType: goavpipe.XcAudioJoin, audioIndex: []int32{1, 2}}}, []string{"asegment0-"}, true},
		{"TimestampWrap", wrapped, []job{{xcType: goavpipe.XcAll, audioIndex: []int32{1}}}, []string{"asegment0-"}, true},
		{"NoVideo", audioOnly, []job{{xcType: goavpipe.XcAudio, audioIndex: []int32{0}}}, []string{"asegment0-"}, false},
		{"LiveBypass", source, []job{{xcType: goavpipe.XcAll, audioIndex: []int32{1}, bypass: true, live: true}}, []string{"asegment0-"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previousInput, previousOutput := goavpipe.GetGlobalInputOpener(), goavpipe.GetGlobalOutputOpener()
			t.Cleanup(func() { goavpipe.InitIOHandler(previousInput, previousOutput) })
			outputDir := filepath.Join(dir, tc.name)
			resetDir(t, outputDir)
			goavpipe.InitIOHandler(deinterlaceInput{tc.source}, &xc.FileOutputOpener{Dir: outputDir})

			for _, j := range tc.jobs {
				params := goavpipe.NewXcParams()
				params.Url, params.Format, params.XcType = tc.source, "fmp4-segment", j.xcType
				params.AudioIndex, params.BypassTranscoding = j.audioIndex, j.bypass
				params.SegDuration = strconv.Itoa(tsStartSegSec)
				params.ForceKeyInt, params.Preset = tsStartFps*tsStartGopSec, "ultrafast"
				params.Ecodec2, params.AudioBitrate, params.ChannelLayout = "aac", 128000, avpipe.ChannelLayout("stereo")
				if j.live {
					params.Url = "udp://ts-start-test:1234"
					params.Seekable = false
					params.InputCfg.BypassLibavReader = true
					params.SyncAudioToStreamId = 256
				}
				require.NoError(t, avpipe.Xc(params))
			}

			sourceSec := 24.0 // 25 s less the cut
			if tc.video {
				sourceSec = requirePartDurations(t, ffprobe, outputDir, "vsegment-", "v:0", 0.001)
				require.InDelta(t, 23, sourceSec, 0.001, "video from the first key frame to the end")
			}
			for _, prefix := range tc.audio {
				audioSec := requirePartDurations(t, ffprobe, outputDir, prefix, "a:0", tsStartFrameSec+0.001)
				// Allow up to 3 AAC frames for keyframe-boundary quantization and encoder priming
				require.InDelta(t, sourceSec, audioSec, 3*tsStartFrameSec, "%s starts with the video", prefix)
			}
		})
	}
}

// requirePartDurations checks that 3 parts were written, that all but the last match tsStartSegSec,
// and returns their combined duration.
func requirePartDurations(t *testing.T, ffprobe, dir, prefix, selector string, tolerance float64) (total float64) {
	t.Helper()
	parts := captureParts(t, dir, prefix)
	require.Equal(t, 3, len(parts), "number of %s parts", prefix)
	for i, part := range parts {
		stream := probeCapturePart(t, ffprobe, part, selector)
		_, den, ok := strings.Cut(stream.TimeBase, "/")
		require.True(t, ok, stream.TimeBase)
		timescale, err := strconv.ParseFloat(den, 64)
		require.NoError(t, err)
		duration := float64(stream.Duration) / timescale
		if i < len(parts)-1 {
			require.InDelta(t, tsStartSegSec, duration, tolerance, part)
		}
		total += duration
	}
	return total
}

// makeTsCut generates 25s of MPEG-TS at the given timestamp offset and drops the first second,
// leaving ~1s of undecodable video before the first key frame in the cut file.
func makeTsCut(t *testing.T, ffmpeg, ffprobe, dst, offset, secondAudioRate string, video bool) {
	t.Helper()
	full := dst + ".full"
	args := []string{"-hide_banner", "-loglevel", "error"}
	if video {
		args = append(args, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate="+strconv.Itoa(tsStartFps))
	}
	args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000")
	cutStream := "a:0"
	if video {
		cutStream = "v:0"
		args = append(args, "-map", "0:v", "-map", "1:a", "-map", "2:a", "-c:v", "libx264", "-preset", "ultrafast",
			"-bf", "2", "-g", strconv.Itoa(tsStartFps*tsStartGopSec), "-sc_threshold", "0")
	}
	args = append(args, "-c:a", "aac", "-ac", "2", "-ar:a:1", secondAudioRate, "-t", "25", "-output_ts_offset", offset, "-f", "mpegts", full)
	output, err := exec.Command(ffmpeg, args...).CombinedOutput()
	require.NoError(t, err, "%s", output)
	defer os.Remove(full)

	output, err = exec.Command(ffprobe, "-v", "error", "-select_streams", cutStream,
		"-show_entries", "packet=pts_time,pos", "-of", "json", full).Output()
	require.NoError(t, err)
	var probe struct {
		Packets []struct {
			PtsTime string `json:"pts_time"`
			Pos     string `json:"pos"`
		} `json:"packets"`
	}
	require.NoError(t, json.Unmarshal(output, &probe))

	var first float64
	for i, packet := range probe.Packets {
		pts, err := strconv.ParseFloat(packet.PtsTime, 64)
		require.NoError(t, err)
		if i == 0 {
			first = pts
		}
		if pts < first+1 || packet.Pos == "" { // No position if the parser split the packet off another one
			continue
		}
		pos, err := strconv.ParseInt(packet.Pos, 10, 64)
		require.NoError(t, err)
		require.Zero(t, pos%188, "cut on a TS packet boundary")

		in, err := os.Open(full)
		require.NoError(t, err)
		defer in.Close()
		_, err = in.Seek(pos, io.SeekStart)
		require.NoError(t, err)
		out, err := os.Create(dst)
		require.NoError(t, err)
		_, err = io.Copy(out, in)
		require.NoError(t, err)
		require.NoError(t, out.Close())
		return
	}
	t.Fatalf("no packet a second into %s", full)
}
