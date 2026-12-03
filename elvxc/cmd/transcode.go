package cmd

import (
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/eluv-io/avpipe"
	"github.com/eluv-io/avpipe/broadcastproto/transport"
	"github.com/eluv-io/avpipe/goavpipe"
	"github.com/eluv-io/avpipe/goavpipe/stamp"
	"github.com/spf13/cobra"
)

// elvxcInputOpener implements goavpipe.InputOpener
type elvxcInputOpener struct {
	url string
	anc *ancFeed // with --overlay-anc: the first input opened feeds its ancillary data to the overlay stamper
}

// ancFeed is the in-process stamper of --overlay-anc: the ST 2038 stats of one input become overlay events in a
// log every job of the run reads. With --threads the inputs all carry the same feed, so the first one opened is
// the one that stamps; its close ends the log, so no job waits past the last frame.
type ancFeed struct {
	stamper *stamp.ANC
	venue   *stamp.VenueFeed
	log     *stamp.Log
	mu      sync.Mutex
	claimed bool
}

// claim gives the feed to the first caller and nil to the rest.
func (a *ancFeed) claim() *ancFeed {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.claimed {
		return nil
	}
	a.claimed = true
	return a
}

func (a *ancFeed) stat(statArgs interface{}) {
	if a != nil {
		a.stamper.Feed(statArgs.(*goavpipe.AncPacket))
	}
}

func (a *ancFeed) end() {
	if a != nil {
		a.log.End(goavpipe.KindOverlay)
		s := a.stamper.Stats
		st := a.venue.State()
		log.Info("AVCMD overlay-anc done", "packets", s.Packets, "dropped", s.Dropped, "messages", s.Messages,
			"events", s.Events, "bad_crc", s.BadCRC, "errors", s.Errors, "state", st.String())
	}
}

// overlayBindings makes the bindings of the spec's layout for keys: each slot by its own binding (from), or
// else by name, so a spec with just a score and a clock works too. With --overlay-render the renderer is opened
// on eventLog and a spec that binds no template itself gets the short form of a rendered board. The function
// returned closes the renderer.
func overlayBindings(cmd *cobra.Command, flag string, ov *goavpipe.OverlayParams, eventLog *stamp.Log,
	keys stamp.KeySet) (*stamp.Bindings, func(), error) {
	layout := ov
	var client *stamp.RenderClient
	closeRender := func() {
		if client != nil {
			client.Close()
		}
	}
	if renderSpec := cmd.Flag("overlay-render").Value.String(); renderSpec != "" {
		var err error
		if client, err = openRenderClient(renderSpec, eventLog); err != nil {
			return nil, nil, err
		}
		if layout, err = stamp.WithBoard(ov); err != nil {
			closeRender()
			return nil, nil, fmt.Errorf("--overlay-render: %w", err)
		}
	}
	bindings, err := stamp.NewBindings(keys, layout, nil)
	if err != nil {
		closeRender()
		return nil, nil, fmt.Errorf("%s: %w", flag, err)
	}
	if bindings.Rendered() {
		if client == nil {
			return nil, nil, fmt.Errorf("%s: the spec binds a slot to a template, which needs --overlay-render", flag)
		}
		bindings.Render = func(hash string, state map[string]any) {
			if err := client.Render(hash, state); err != nil {
				log.Error("overlay render request failed", "err", err, "hash", hash)
			}
		}
	}
	return bindings, closeRender, nil
}

func (io *elvxcInputOpener) Open(fd int64, url string) (goavpipe.InputHandler, error) {
	log.Debug("AVCMD InputOpener.Open", "fd", fd, "url", url)

	switch {
	case strings.HasPrefix(url, "rtmp://"), strings.HasPrefix(url, "udp://"), strings.HasPrefix(url, "srt://"), strings.HasPrefix(url, "rtp://"):
		return &noopElvxcInput{anc: io.anc.claim()}, nil
	}

	f, err := os.OpenFile(url, os.O_RDONLY, 0755)
	if err != nil {
		return nil, err
	}

	io.url = url
	excInput := &elvxcInput{
		file: f,
		url:  url,
		anc:  io.anc.claim(),
	}

	return excInput, nil
}

type noopElvxcInput struct {
	anc *ancFeed
}

func (io *noopElvxcInput) Read(buf []byte) (int, error)                 { return 0, nil }
func (io *noopElvxcInput) Seek(offset int64, whence int) (int64, error) { return 0, nil }
func (io *noopElvxcInput) Close() error                                 { io.anc.end(); return nil }
func (io *noopElvxcInput) Size() int64                                  { return 0 }
func (i *noopElvxcInput) Stat(streamIndex int, statType goavpipe.AVStatType, statArgs interface{}) error {
	switch statType {
	case goavpipe.AV_IN_STAT_BYTES_READ:
		readOffset := statArgs.(*uint64)
		log.Info("AVCMD InputHandler.Stat", "read offset", *readOffset, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_AUDIO_FRAME_READ:
		audioFrameRead := statArgs.(*uint64)
		log.Info("AVCMD InputHandler.Stat", "audioFrameRead", *audioFrameRead, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_VIDEO_FRAME_READ:
		videoFrameRead := statArgs.(*uint64)
		log.Info("AVCMD InputHandler.Stat", "videoFrameRead", *videoFrameRead, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_DECODING_AUDIO_START_PTS:
		startPTS := statArgs.(*uint64)
		log.Info("AVCMD InputHandler.Stat", "audio start PTS", *startPTS, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_DECODING_VIDEO_START_PTS:
		startPTS := statArgs.(*uint64)
		log.Info("AVCMD InputHandler.Stat", "video start PTS", *startPTS, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_DATA_SCTE35:
		log.Info("AVCMD InputHandler.Stat", "scte35", statArgs, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_MPEGTS:
		log.Info("AVCMD InputHandler.Stat", "mpegts", statArgs, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_DATA_ANC:
		anc := statArgs.(*goavpipe.AncPacket)
		log.Debug("AVCMD InputHandler.Stat", "anc pts", anc.Pts, "size", len(anc.Payload), "streamIndex", streamIndex)
		i.anc.stat(statArgs)
	}

	return nil
}

// elvxcInput implements goavpipe.InputHandler
type elvxcInput struct {
	url  string
	file *os.File // Input file
	anc  *ancFeed
}

func (i *elvxcInput) Read(buf []byte) (int, error) {
	if i.url[0:4] == "rtmp" {
		return 0, nil
	}
	n, err := i.file.Read(buf)
	if err == io.EOF {
		return 0, nil
	}
	return n, err
}

func (i *elvxcInput) Seek(offset int64, whence int) (int64, error) {
	if i.url[0:4] == "rtmp" {
		return 0, nil
	}

	n, err := i.file.Seek(int64(offset), int(whence))
	return n, err
}

func (i *elvxcInput) Close() error {
	i.anc.end()
	if i.url[0:4] == "rtmp" {
		return nil
	}

	err := i.file.Close()
	return err
}

func (i *elvxcInput) Size() int64 {
	fi, err := i.file.Stat()
	if err != nil {
		return -1
	}
	return fi.Size()
}

func (i *elvxcInput) Stat(streamIndex int, statType goavpipe.AVStatType, statArgs interface{}) error {
	switch statType {
	case goavpipe.AV_IN_STAT_BYTES_READ:
		readOffset := statArgs.(*uint64)
		log.Info("AVCMD InputHandler.Stat", "read offset", *readOffset, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_AUDIO_FRAME_READ:
		audioFrameRead := statArgs.(*uint64)
		log.Info("AVCMD InputHandler.Stat", "audioFrameRead", *audioFrameRead, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_VIDEO_FRAME_READ:
		videoFrameRead := statArgs.(*uint64)
		log.Info("AVCMD InputHandler.Stat", "videoFrameRead", *videoFrameRead, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_DECODING_AUDIO_START_PTS:
		startPTS := statArgs.(*uint64)
		log.Info("AVCMD InputHandler.Stat", "audio start PTS", *startPTS, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_DECODING_VIDEO_START_PTS:
		startPTS := statArgs.(*uint64)
		log.Info("AVCMD InputHandler.Stat", "video start PTS", *startPTS, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_DATA_SCTE35:
		log.Info("AVCMD InputHandler.Stat", "scte35", statArgs, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_MPEGTS:
		log.Info("AVCMD InputHandler.Stat", "mpegts", statArgs, "streamIndex", streamIndex)
	case goavpipe.AV_IN_STAT_DATA_ANC:
		anc := statArgs.(*goavpipe.AncPacket)
		log.Debug("AVCMD InputHandler.Stat", "anc pts", anc.Pts, "size", len(anc.Payload), "streamIndex", streamIndex)
		i.anc.stat(statArgs)
	}

	return nil
}

// elvxcOutputOpener implements avpipe.OutputOpener
type elvxcOutputOpener struct {
	dir string
}

func (oo *elvxcOutputOpener) Open(h, fd int64, stream_index, seg_index int,
	pts int64, out_type goavpipe.AVType) (goavpipe.OutputHandler, error) {

	log.Debug("AVCMD OutputOpener.Open", "h", h, "fd", fd,
		"stream_index", stream_index, "seg_index", seg_index, "pts", pts, "out_type", out_type)

	var filename string
	dir := fmt.Sprintf("%s/O%d", oo.dir, h)

	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err = os.Mkdir(dir, 0755); err != nil {
			return nil, err
		}
	}

	switch out_type {
	case goavpipe.DASHVideoInit:
		fallthrough
	case goavpipe.DASHAudioInit:
		filename = fmt.Sprintf("./%s/init-stream%d.m4s", dir, stream_index)
	case goavpipe.DASHManifest:
		filename = fmt.Sprintf("./%s/dash.mpd", dir)
	case goavpipe.DASHVideoSegment:
		fallthrough
	case goavpipe.DASHAudioSegment:
		filename = fmt.Sprintf("./%s/chunk-stream%d-%05d.m4s", dir, stream_index, seg_index)
	case goavpipe.HLSMasterM3U:
		filename = fmt.Sprintf("./%s/master.m3u8", dir)
	case goavpipe.HLSVideoM3U:
		fallthrough
	case goavpipe.HLSAudioM3U:
		filename = fmt.Sprintf("./%s/media_%d.m3u8", dir, stream_index)
	case goavpipe.AES128Key:
		filename = fmt.Sprintf("./%s/key.bin", dir)
	case goavpipe.MP4Stream:
		filename = fmt.Sprintf("%s/mp4-stream.mp4", dir)
	case goavpipe.FMP4Stream:
		filename = fmt.Sprintf("%s/fmp4-stream.mp4", dir)
	case goavpipe.MP4Segment:
		filename = fmt.Sprintf("%s/segment%d-%05d.mp4", dir, stream_index, seg_index)
	case goavpipe.FMP4VideoSegment:
		filename = fmt.Sprintf("%s/fmp4-vsegment%d-%05d.mp4", dir, stream_index, seg_index)
	case goavpipe.FMP4AudioSegment:
		filename = fmt.Sprintf("%s/fmp4-asegment%d-%05d.mp4", dir, stream_index, seg_index)
	case goavpipe.FrameImage:
		filename = fmt.Sprintf("%s/%d.jpeg", dir, pts)
	case goavpipe.MpegtsSegment:
		filename = fmt.Sprintf("%s/ts-segment-%05d.ts", dir, seg_index)
	}

	f, err := os.OpenFile(filename, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return nil, err
	}

	oh := &elvxcOutput{
		url:          filename,
		stream_index: stream_index,
		seg_index:    seg_index,
		file:         f}

	return oh, nil
}

// elvxcOutput implement avpipe.OutputHandler
type elvxcOutput struct {
	url          string
	stream_index int
	seg_index    int
	file         *os.File
}

func (o *elvxcOutput) Write(buf []byte) (int, error) {
	n, err := o.file.Write(buf)
	return n, err
}

func (o *elvxcOutput) Seek(offset int64, whence int) (int64, error) {
	n, err := o.file.Seek(offset, whence)
	return n, err
}

func (o *elvxcOutput) Close() error {
	err := o.file.Close()
	return err
}

func (o *elvxcOutput) Stat(streamIndex int, avType goavpipe.AVType, statType goavpipe.AVStatType, statArgs interface{}) error {
	doLog := func(args ...interface{}) {
		logArgs := []interface{}{"stat", statType.Name(), "avType", avType.Name(), "streamIndex", streamIndex}
		logArgs = append(logArgs, args...)
		log.Info("AVCMD Outhandler.Stat", logArgs...)
	}

	switch statType {
	case goavpipe.AV_OUT_STAT_BYTES_WRITTEN:
		writeOffset := statArgs.(*uint64)
		doLog("write offset", *writeOffset)
	case goavpipe.AV_OUT_STAT_ENCODING_END_PTS:
		endPTS := statArgs.(*uint64)
		doLog("endPTS", *endPTS)
	case goavpipe.AV_OUT_STAT_START_FILE:
		segIdx := statArgs.(*int)
		doLog("segIdx", *segIdx)
	case goavpipe.AV_OUT_STAT_END_FILE:
		segIdx := statArgs.(*int)
		doLog("segIdx", *segIdx)
	case goavpipe.AV_OUT_STAT_FRAME_WRITTEN:
		encodingStats := statArgs.(*avpipe.EncodingFrameStats)
		doLog("encodingStats", encodingStats)
	}
	return nil
}

func getAudioIndexes(params *goavpipe.XcParams, audioIndexes string) (err error) {
	if len(audioIndexes) == 0 {
		return
	}

	indexes := strings.Split(audioIndexes, ",")
	for _, indexStr := range indexes {
		index, err := strconv.Atoi(indexStr)
		if err != nil {
			return fmt.Errorf("Invalid audio indexes")
		}
		params.AudioIndex = append(params.AudioIndex, int32(index))
	}

	return nil
}

func getVideoLayout(layout string) (int32, error) {
	switch strings.ToLower(strings.TrimSpace(layout)) {
	case "", "mono", "0":
		return int32(goavpipe.VideoLayoutMono), nil
	case "sbs", "side-by-side", "3":
		return int32(goavpipe.VideoLayoutSbs), nil
	case "tb", "top-bottom", "4":
		return int32(goavpipe.VideoLayoutTb), nil
	case "mvhevc", "mv-hevc", "10":
		return int32(goavpipe.VideoLayoutMVHEVC), nil
	default:
		return 0, fmt.Errorf("Invalid video-layout: %s", layout)
	}
}

// parseExtractImagesTs converts the extract-images-ts string parameter, e.g.
// "0,64000,128000,1152000", to an int64 array in goavpipe.XcParams
func parseExtractImagesTs(params *goavpipe.XcParams, s string) (err error) {
	if len(s) == 0 {
		return
	}
	frames := strings.Split(s, ",")
	params.ExtractImagesTs = make([]int64, len(frames))
	for i, frame := range frames {
		var v int64
		if v, err = strconv.ParseInt(frame, 10, 64); err != nil {
			return fmt.Errorf("invalid frame PTS %s", frame)
		}
		params.ExtractImagesTs[i] = v
	}
	return
}

func InitTranscode(cmdRoot *cobra.Command) error {
	cmdTranscode := &cobra.Command{
		Use:   "transcode",
		Short: "Transcode a media file",
		Long:  "Transcode a media file and produce segment files in O directory",
		//Args:  cobra.ExactArgs(1),
		RunE: doTranscode,
	}

	cmdRoot.AddCommand(cmdTranscode)

	cmdTranscode.PersistentFlags().StringP("filename", "f", "", "(mandatory) filename to be transcoded.")
	cmdTranscode.PersistentFlags().BoolP("bypass", "b", false, "bypass transcoding.")
	cmdTranscode.PersistentFlags().BoolP("debug-frame-level", "", false, "debug frame level.")
	cmdTranscode.PersistentFlags().BoolP("skip-decoding", "", false, "skip decoding when start-time-ts is set.")
	cmdTranscode.PersistentFlags().BoolP("listen", "", false, "listen mode for RTMP.")
	cmdTranscode.PersistentFlags().Int32("connection-timeout", 0, "connection timeout for RTMP when listening on a port or MPEGTS to receive first UDP datagram.")
	cmdTranscode.PersistentFlags().Int32P("threads", "t", 1, "transcoding threads.")
	cmdTranscode.PersistentFlags().StringP("audio-index", "", "", "the indexes of audio stream (comma separated).")
	cmdTranscode.PersistentFlags().StringP("channel-layout", "", "", "audio channel layout.")
	cmdTranscode.PersistentFlags().Int32P("gpu-index", "", -1, "Use the GPU with specified index for transcoding (export CUDA_DEVICE_ORDER=PCI_BUS_ID would use smi index).")
	cmdTranscode.PersistentFlags().Int32P("sync-audio-to-stream-id", "", -1, "sync audio to video iframe of specific stream-id when input stream is mpegts")
	cmdTranscode.PersistentFlags().StringP("encoder", "e", "libx264", "encoder codec, default is 'libx264', can be: 'libx264', 'libx265', 'h264_nvenc', 'hevc_nvenc', 'h264_videotoolbox', or 'mjpeg'.")
	cmdTranscode.PersistentFlags().StringP("audio-encoder", "", "aac", "audio encoder, default is 'aac', can be: 'aac', 'ac3', 'mp2', 'mp3'.")
	cmdTranscode.PersistentFlags().StringP("decoder", "d", "", "video decoder, automatically selected when empty; common values include 'h264', 'h264_cuvid', 'jpeg2000', 'hevc', and 'hevc_cuvid'.")
	cmdTranscode.PersistentFlags().StringP("audio-decoder", "", "", "audio decoder, default is '' and will be automatically chosen.")
	cmdTranscode.PersistentFlags().StringP("format", "", "dash", "package format, can be 'dash', 'hls', 'mp4', 'fmp4', 'segment', 'fmp4-segment', or 'image2'.")
	cmdTranscode.PersistentFlags().StringP("filter-descriptor", "", "", " Audio filter descriptor the same as ffmpeg format")
	cmdTranscode.PersistentFlags().Int32P("force-keyint", "", 0, "force IDR key frame in this interval.")
	cmdTranscode.PersistentFlags().BoolP("equal-fduration", "", false, "force equal frame duration. Must be 0 or 1 and only valid for 'fmp4-segment' format.")
	cmdTranscode.PersistentFlags().StringP("xc-type", "", "", "transcoding type, can be 'all', 'video', 'audio', 'audio-join', 'audio-pan', 'audio-merge', 'extract-images' or 'extract-all-images'.")
	cmdTranscode.PersistentFlags().Int32P("crf", "", 23, "mutually exclusive with video-bitrate.")
	cmdTranscode.PersistentFlags().StringP("preset", "", "medium", "Encoding speed/quality preset. Software encoders accept ultrafast..veryslow; NVIDIA accepts p1..p7 and maps the software preset names to p1..p7.")
	cmdTranscode.PersistentFlags().Int64P("start-time-ts", "", 0, "offset to start transcoding")
	cmdTranscode.PersistentFlags().Int32P("stream-id", "", -1, "if it is valid it will be used to transcode elementary stream with that stream-id")
	cmdTranscode.PersistentFlags().Int("anc-stream-id", 0, "stream id (TS PID) of the SMPTE ST 2038 data stream when the PMT does not mark it; 0 = the smpte_2038 stream")
	cmdTranscode.PersistentFlags().Int64P("start-pts", "", 0, "starting PTS for output.")
	cmdTranscode.PersistentFlags().Int32P("sample-rate", "", -1, "For aac output sample rate is set to input sample rate and this parameter is ignored.")
	cmdTranscode.PersistentFlags().Int32P("start-segment", "", 1, "start segment number >= 1.")
	cmdTranscode.PersistentFlags().Int32P("start-frag-index", "", 1, "start fragment index >= 1.")
	cmdTranscode.PersistentFlags().Int32P("video-bitrate", "", -1, "output video bitrate, mutually exclusive with crf.")
	cmdTranscode.PersistentFlags().Int32P("audio-bitrate", "", 128000, "output audio bitrate.")
	cmdTranscode.PersistentFlags().Int32P("rc-max-rate", "", 0, "maximum encoding bit rate, used in conjuction with rc-buffer-size.")
	cmdTranscode.PersistentFlags().Int32P("rc-buffer-size", "", 0, "determines the interval used to limit bit rate.")
	cmdTranscode.PersistentFlags().Int32P("enc-height", "", -1, "default -1 means use source height.")
	cmdTranscode.PersistentFlags().Int32P("enc-width", "", -1, "default -1 means use source width.")
	cmdTranscode.PersistentFlags().Int32P("video-time-base", "", 0, "Video encoder timebase, must be > 0 (the actual timebase would be 1/video-time-base).")
	cmdTranscode.PersistentFlags().Int32P("video-frame-duration-ts", "", 0, "Frame duration of the output video in time base.")
	cmdTranscode.PersistentFlags().String("video-layout", "", "Video layout, can be 'mono'/0, 'sbs'/3, 'tb'/4, or 'mvhevc'/10.")
	cmdTranscode.PersistentFlags().Int64P("duration-ts", "", -1, "default -1 means entire stream.")
	cmdTranscode.PersistentFlags().Int64P("audio-seg-duration-ts", "", 0, "(mandatory if format is not 'segment' and transcoding audio) audio segment duration time base (positive integer).")
	cmdTranscode.PersistentFlags().Int64P("video-seg-duration-ts", "", 0, "(mandatory if format is not 'segment' and transcoding video) video segment duration time base (positive integer).")
	cmdTranscode.PersistentFlags().StringP("seg-duration", "", "30", "(mandatory if format is 'segment') segment duration seconds (positive integer), default is 30.")
	cmdTranscode.PersistentFlags().Int32P("seg-duration-fr", "", 0, "(mandatory if format is not 'segment') segment duration frame (positive integer).")
	cmdTranscode.PersistentFlags().String("crypt-iv", "", "128-bit AES IV, as 32 char hex.")
	cmdTranscode.PersistentFlags().String("crypt-key", "", "128-bit AES key, as 32 char hex.")
	cmdTranscode.PersistentFlags().String("crypt-kid", "", "16-byte key ID, as 32 char hex.")
	cmdTranscode.PersistentFlags().String("crypt-key-url", "", "specify a key URL in the manifest.")
	cmdTranscode.PersistentFlags().String("crypt-scheme", "none", "encryption scheme, default is 'none', can be: 'aes-128', 'cbc1', 'cbcs', 'cenc', 'cens'.")
	cmdTranscode.PersistentFlags().String("wm-text", "", "add text to the watermark display.")
	cmdTranscode.PersistentFlags().String("wm-timecode", "", "add timecode watermark to each frame.")
	cmdTranscode.PersistentFlags().Float32("wm-timecode-rate", -1, "Watermark timecode frame rate.")
	cmdTranscode.PersistentFlags().String("wm-xloc", "", "the xLoc of the watermark as specified by a fraction of width.")
	cmdTranscode.PersistentFlags().String("wm-yloc", "", "the yLoc of the watermark as specified by a fraction of height.")
	cmdTranscode.PersistentFlags().Float32("wm-relative-size", 0.05, "font/shadow relative size based on frame height.")
	cmdTranscode.PersistentFlags().String("wm-color", "black", "watermark font color.")
	cmdTranscode.PersistentFlags().BoolP("wm-shadow", "", true, "watermarking with shadow.")
	cmdTranscode.PersistentFlags().String("wm-shadow-color", "white", "watermark shadow color.")
	cmdTranscode.PersistentFlags().String("wm-overlay", "", "watermark overlay image file.")
	cmdTranscode.PersistentFlags().String("wm-overlay-type", "png", "watermark overlay image file type, can be 'png', 'jpg', 'gif'.")
	cmdTranscode.PersistentFlags().String("max-cll", "", "HDR10 MaxCLL,MaxFALL override for libx265 or hevc_nvenc. When empty, valid input metadata is copied; 0,0 suppresses it.")
	cmdTranscode.PersistentFlags().String("master-display", "", "HDR10 mastering-display override for libx265 or hevc_nvenc. When empty, valid input metadata is copied.")
	cmdTranscode.PersistentFlags().Int32("bitdepth", 8, "Refers to number of colors each pixel can have, can be 8, 10, 12.")
	cmdTranscode.PersistentFlags().Bool("preserve-dolby-vision", false, "Preserve Dolby Vision RPU metadata. Requires libx265, bitdepth 10, and profile main10.")
	cmdTranscode.PersistentFlags().Int64P("extract-image-interval-ts", "", -1, "extract frames at this interval.")
	cmdTranscode.PersistentFlags().StringP("extract-images-ts", "", "", "the frames to extract (PTS, comma separated).")
	cmdTranscode.PersistentFlags().BoolP("seekable", "", true, "seekable stream.")
	cmdTranscode.PersistentFlags().Int32("rotate", 0, "Rotate the output video frame (valid values 0, 90, 180, 270).")
	cmdTranscode.PersistentFlags().StringP("profile", "", "", "Encoding profile for video. If it is not determined, it will be set automatically.")
	cmdTranscode.PersistentFlags().Int32("level", 0, "Encoding level for video, as the codec's level_idc (the value probe reports): H.264 is 10x the level number (41 for 4.1), HEVC is 30x (123 for 4.1). If it is not determined, it will be set automatically. Applies to libx264 and libx265.")
	cmdTranscode.PersistentFlags().Int32("video-refs", 0, "Encoder reference frames (verified with libx264/libx265). Default 0 lets the encoder choose.")
	cmdTranscode.PersistentFlags().Int32("deinterlace", 0, "Deinterlace filter (values 0 - none, 1 - bwdif_field, 2 - bwdif_frame send_frame).")
	cmdTranscode.PersistentFlags().String("overlay", "", "Overlay spec (JSON): image library, slots and events with times in seconds. Image and font paths are relative to the spec file; an image can also be the PNG itself in base64, and a font a fontconfig pattern such as Arial:bold.")
	cmdTranscode.PersistentFlags().String("overlay-events", "", "File or FIFO of JSON-line patches ({\"data\": {...}, \"hidden\": bool}) applied to the overlay as they arrive, each stamped at the frame being transcoded.")
	cmdTranscode.PersistentFlags().String("overlay-log", "", "Write every stamped overlay event to this file as JSON lines.")
	cmdTranscode.PersistentFlags().Bool("overlay-anc", false, "Drive the overlay from the input's ST 2038 venue clock feed, stamped at the frame that carried each message. A slot of the spec shows the feed's key its binding names (from: key, text with {key} placeholders, timer, or a template with keys); without a binding, text slots named home, away, score and period, clock slots named clock (format game) and shot (format shot), and any text or clock slot named like a key are filled.")
	cmdTranscode.PersistentFlags().String("overlay-keys", "", "Drive the overlay from a key stream file (JSON lines, as anc --keys-out writes): its keys are bound to the spec's slots as with --overlay-anc, at the pts they were recorded with on the input's timeline. --overlay-render applies. Exclusive with --overlay-anc, --overlay-events and events in the spec.")
	cmdTranscode.PersistentFlags().String("overlay-render", "", "With --overlay-anc: the external renderer of the spec's template bindings, request-fifo,result-fifo (JSON lines {hash, state} out, {hash, png} back). A spec that binds no template gets the board's on its image slot named board (or its first image slot without a default), with the clock slots drawn beside it.")
	cmdTranscode.PersistentFlags().Int32("vertical", 0, "Vertical video crop type (0 - none, 1 - 32bpf).")
	cmdTranscode.PersistentFlags().StringP("vertical-data", "", "", "Path to a file or FIFO with per-frame crop data, read as a stream (4 bytes per frame, uint32 LE). Each value is the crop window centre as a fraction of the scaled frame width, denominator 10000 (0=left, 5000=centre, 10000=right).")
	cmdTranscode.PersistentFlags().StringP("fade", "", "", "Fade filter ('in' or 'out').")
	cmdTranscode.PersistentFlags().Int32("fade-start-frame", 0, "Fade start frame (used with blend-based fade).")
	cmdTranscode.PersistentFlags().Int32("fade-end-frame", 0, "Fade end frame (used with blend-based fade).")
	cmdTranscode.PersistentFlags().Float64("fade-level-1", 0, "Fade blend start level (e.g. 1.0).")
	cmdTranscode.PersistentFlags().Float64("fade-level-2", 0, "Fade blend end level (e.g. 0.0).")
	cmdTranscode.PersistentFlags().Bool("use-custom-live-reader", false, "Read live media via a custom reader instead of using libavformat")
	cmdTranscode.PersistentFlags().Bool("copy-mpegts", false, "Create an MPEGTS output (for MPEGTS, SRT, RTP)")
	cmdTranscode.PersistentFlags().Bool("copy-mpegts-from-input", false, "Create a copy of the MPEGTS input (for MPEGTS, SRT, RTP)")
	cmdTranscode.PersistentFlags().Bool("bypass-libav-reader", false, "Read live media input directly instead of using libavformat")
	cmdTranscode.PersistentFlags().String("copy-mode", "none", "Create a copy of the input: 'none' 'raw' 'remuxed'")
	cmdTranscode.PersistentFlags().String("copy-packaging", "", "Format of the copy of the input: 'raw_ts' 'rtp_ts'")

	return nil
}

func doTranscode(cmd *cobra.Command, args []string) error {

	filename := cmd.Flag("filename").Value.String()
	if len(filename) == 0 {
		return fmt.Errorf("Filename is needed after -f")
	}

	bypass, err := cmd.Flags().GetBool("bypass")
	if err != nil {
		return fmt.Errorf("Invalid bypass flag")
	}

	seekable, err := cmd.Flags().GetBool("seekable")
	if err != nil {
		return fmt.Errorf("Invalid seekable flag")
	}

	debugFrameLevel, err := cmd.Flags().GetBool("debug-frame-level")
	if err != nil {
		return fmt.Errorf("Invalid debug-frame-level flag")
	}

	skipDecoding, err := cmd.Flags().GetBool("skip-decoding")
	if err != nil {
		return fmt.Errorf("Invalid skip-decoding flag")
	}

	listen, err := cmd.Flags().GetBool("listen")
	if err != nil {
		return fmt.Errorf("Invalid listen flag")
	}

	connectionTimeout, err := cmd.Flags().GetInt32("connection-timeout")
	if err != nil {
		return fmt.Errorf("Invalid connection-timeout flag")
	}

	forceEqualFrameDuration, err := cmd.Flags().GetBool("equal-fduration")
	if err != nil {
		return fmt.Errorf("Invalid equal-fduration flag")
	}

	nThreads, err := cmd.Flags().GetInt32("threads")
	if err != nil {
		return fmt.Errorf("Invalid threads flag")
	}

	audioIndex := cmd.Flag("audio-index").Value.String()

	channelLayout := 0
	channelLayoutStr := cmd.Flag("channel-layout").Value.String()
	if len(channelLayoutStr) > 0 {
		channelLayout = avpipe.ChannelLayout(channelLayoutStr)
		if channelLayout == 0 {
			return fmt.Errorf("Invalid channle layout")
		}
	}

	gpuIndex, err := cmd.Flags().GetInt32("gpu-index")
	if err != nil {
		return fmt.Errorf("Invalid gpu index flag")
	}

	syncAudioToStreamId, err := cmd.Flags().GetInt32("sync-audio-to-stream-id")
	if err != nil {
		return fmt.Errorf("Invalid sync-audio-to-stream-id flag")
	}

	encoder := cmd.Flag("encoder").Value.String()
	if len(encoder) == 0 {
		return fmt.Errorf("Encoder is needed after -e")
	}

	audioEncoder := cmd.Flag("audio-encoder").Value.String()
	if len(audioEncoder) == 0 {
		return fmt.Errorf("Audio encoder is missing")
	}

	decoder := cmd.Flag("decoder").Value.String()
	audioDecoder := cmd.Flag("audio-decoder").Value.String()

	format := cmd.Flag("format").Value.String()
	if format != "dash" && format != "hls" && format != "mp4" && format != "fmp4" && format != "segment" && format != "fmp4-segment" && format != "image2" {
		return fmt.Errorf("Package format is not valid, can be 'dash', 'hls', 'mp4', 'fmp4', 'segment', 'fmp4-segment', or 'image2'")
	}

	filterDescriptor := cmd.Flag("filter-descriptor").Value.String()

	watermarkTimecode := cmd.Flag("wm-timecode").Value.String()
	watermarkTimecodeRate, _ := cmd.Flags().GetFloat32("wm-timecode-rate")
	if len(watermarkTimecode) > 0 && watermarkTimecodeRate <= 0 {
		return fmt.Errorf("Watermark timecode rate is needed")
	}
	watermarkText := cmd.Flag("wm-text").Value.String()
	watermarkXloc := cmd.Flag("wm-xloc").Value.String()
	watermarkYloc := cmd.Flag("wm-yloc").Value.String()
	watermarkFontColor := cmd.Flag("wm-color").Value.String()
	watermarkRelativeSize, _ := cmd.Flags().GetFloat32("wm-relative-size")
	watermarkShadow, _ := cmd.Flags().GetBool("watermark-shadow")
	watermarkShadowColor := cmd.Flag("wm-shadow-color").Value.String()
	watermarkOverlay := cmd.Flag("wm-overlay").Value.String()

	var watermarkOverlayType goavpipe.ImageType
	watermarkOverlayTypeStr := cmd.Flag("wm-overlay-type").Value.String()
	switch watermarkOverlayTypeStr {
	case "png":
		fallthrough
	case "PNG":
		watermarkOverlayType = goavpipe.PngImage
	case "jpg":
		fallthrough
	case "JPG":
		watermarkOverlayType = goavpipe.JpgImage
	case "gif":
		fallthrough
	case "GIF":
		watermarkOverlayType = goavpipe.GifImage
	default:
		watermarkOverlayType = goavpipe.UnknownImage
	}
	if len(watermarkOverlay) > 0 && watermarkOverlayType == goavpipe.UnknownImage {
		return fmt.Errorf("Watermark overlay type is not valid, can be 'png', 'jpg', 'gif'")
	}

	var overlayImage []byte
	if len(watermarkOverlay) > 0 {
		overlayImage, err = ioutil.ReadFile(watermarkOverlay)
		if err != nil {
			return err
		}
	}

	streamId, err := cmd.Flags().GetInt32("stream-id")
	if err != nil {
		return fmt.Errorf("stream-id is not valid, must be >= 0")
	}

	ancStreamId, err := cmd.Flags().GetInt("anc-stream-id")
	if err != nil {
		return fmt.Errorf("anc-stream-id is not valid")
	}

	xcTypeStr := cmd.Flag("xc-type").Value.String()
	if streamId < 0 && xcTypeStr != "all" &&
		xcTypeStr != "video" &&
		xcTypeStr != "audio" &&
		xcTypeStr != "audio-join" &&
		xcTypeStr != "audio-pan" &&
		xcTypeStr != "audio-merge" &&
		xcTypeStr != "extract-images" &&
		xcTypeStr != "extract-all-images" {
		return fmt.Errorf("Transcoding type is not valid, with no stream-id can be 'all', 'video', 'audio', 'audio-join', 'audio-pan', 'audio-merge', or 'extract-images'")
	}
	xcType := goavpipe.XcTypeFromString(xcTypeStr)
	if xcType == goavpipe.XcAudio && len(encoder) == 0 {
		encoder = "aac"
	}

	maxCLL := cmd.Flag("max-cll").Value.String()
	masterDisplay := cmd.Flag("master-display").Value.String()
	bitDepth, err := cmd.Flags().GetInt32("bitdepth")
	if err != nil {
		return fmt.Errorf("bitdepth is not valid, should be 8, 10, or 12")
	}
	preserveDolbyVision, err := cmd.Flags().GetBool("preserve-dolby-vision")
	if err != nil {
		return fmt.Errorf("preserve-dolby-vision is not valid")
	}

	crf, err := cmd.Flags().GetInt32("crf")
	if err != nil || crf < 0 || crf > 51 {
		return fmt.Errorf("crf is not valid, should be in 0..51")
	}

	preset := cmd.Flag("preset").Value.String()
	softwarePreset := preset == "ultrafast" || preset == "superfast" || preset == "veryfast" ||
		preset == "faster" || preset == "fast" || preset == "medium" || preset == "slow" ||
		preset == "slower" || preset == "veryslow"
	nvencPreset := preset == "p1" || preset == "p2" || preset == "p3" || preset == "p4" ||
		preset == "p5" || preset == "p6" || preset == "p7"
	if strings.HasSuffix(encoder, "_nvenc") {
		if !softwarePreset && !nvencPreset {
			return fmt.Errorf("NVIDIA preset is not valid, should be p1..p7 or one of the software speed presets")
		}
	} else if !softwarePreset {
		return fmt.Errorf("preset is not valid, should be one of: 'ultrafast', 'superfast', 'veryfast', 'faster', 'fast', 'medium', 'slow', 'slower', 'veryslow'")
	}

	startTimeTs, err := cmd.Flags().GetInt64("start-time-ts")
	if err != nil {
		return fmt.Errorf("start-time-ts is not valid")
	}

	startPts, err := cmd.Flags().GetInt64("start-pts")
	if err != nil || startPts < 0 {
		return fmt.Errorf("start-pts is not valid, must be >=0")
	}

	sampleRate, err := cmd.Flags().GetInt32("sample-rate")
	if err != nil {
		return fmt.Errorf("sample-rate is not valid")
	}

	startSegment, err := cmd.Flags().GetInt32("start-segment")
	if err != nil {
		return fmt.Errorf("start-segment is not valid")
	}

	forceKeyInterval, err := cmd.Flags().GetInt32("force-keyint")
	if err != nil {
		return fmt.Errorf("force-keyint is not valid")
	}

	startFragmentIndex, err := cmd.Flags().GetInt32("start-frag-index")
	if err != nil {
		return fmt.Errorf("start-frag-index is not valid")
	}

	videoBitrate, err := cmd.Flags().GetInt32("video-bitrate")
	if err != nil {
		return fmt.Errorf("video-bitrate is not valid")
	}

	audioBitrate, err := cmd.Flags().GetInt32("audio-bitrate")
	if err != nil {
		return fmt.Errorf("audio-bitrate is not valid")
	}

	rcMaxRate, err := cmd.Flags().GetInt32("rc-max-rate")
	if err != nil {
		return fmt.Errorf("rc-max-rate is not valid")
	}

	rcBufferSize, err := cmd.Flags().GetInt32("rc-buffer-size")
	if err != nil {
		return fmt.Errorf("rc-buffer-size is not valid")
	}

	encHeight, err := cmd.Flags().GetInt32("enc-height")
	if err != nil {
		return fmt.Errorf("enc-height is not valid")
	}

	encWidth, err := cmd.Flags().GetInt32("enc-width")
	if err != nil {
		return fmt.Errorf("enc-width is not valid")
	}

	videoTimeBase, err := cmd.Flags().GetInt32("video-time-base")
	if err != nil {
		return fmt.Errorf("video-time-base is not valid")
	}

	videoFrameDurationTs, err := cmd.Flags().GetInt32("video-frame-duration-ts")
	if err != nil {
		return fmt.Errorf("video-frame-duration-ts is not valid")
	}

	videoLayout, err := getVideoLayout(cmd.Flag("video-layout").Value.String())
	if err != nil {
		return err
	}

	durationTs, err := cmd.Flags().GetInt64("duration-ts")
	if err != nil {
		return fmt.Errorf("Duration ts is not valid")
	}

	audioSegDurationTs, err := cmd.Flags().GetInt64("audio-seg-duration-ts")
	if err != nil ||
		(format != "segment" && format != "fmp4-segment" &&
			audioSegDurationTs == 0 &&
			(xcType == goavpipe.XcAll || xcType == goavpipe.XcAudio ||
				xcType == goavpipe.XcAudioJoin || xcType == goavpipe.XcAudioMerge)) {
		return fmt.Errorf("Audio seg duration ts is not valid")
	}

	videoSegDurationTs, err := cmd.Flags().GetInt64("video-seg-duration-ts")
	if err != nil || (format != "segment" && format != "fmp4-segment" && format != "mp4" &&
		videoSegDurationTs == 0 && (xcType == goavpipe.XcAll || xcType == goavpipe.XcVideo)) {
		return fmt.Errorf("Video seg duration ts is not valid")
	}

	segDuration := cmd.Flag("seg-duration").Value.String()
	if format == "segment" && len(segDuration) == 0 {
		return fmt.Errorf("Seg duration ts is not valid")
	}

	crfStr := strconv.Itoa(int(crf))
	startSegmentStr := strconv.Itoa(int(startSegment))

	rotate, err := cmd.Flags().GetInt32("rotate")
	if err != nil {
		return fmt.Errorf("Invalid rotate value")
	}

	level, err := cmd.Flags().GetInt32("level")
	if err != nil {
		return fmt.Errorf("Invalid level value")
	}

	videoRefs, err := cmd.Flags().GetInt32("video-refs")
	if err != nil {
		return fmt.Errorf("Invalid video-refs value")
	}

	profile := cmd.Flag("profile").Value.String()

	deinterlace, err := cmd.Flags().GetInt32("deinterlace")
	if err != nil {
		return fmt.Errorf("Invalid deinterlace value")
	}

	vertical, err := cmd.Flags().GetInt32("vertical")
	if err != nil {
		return fmt.Errorf("Invalid vertical value")
	}

	verticalDataFile := cmd.Flag("vertical-data").Value.String()
	if verticalDataFile != "" && vertical == 0 {
		return fmt.Errorf("vertical-data requires vertical cropping to be enabled")
	}
	var verticalData []byte
	verticalDataStream := false
	if verticalDataFile != "" {
		if verticalData, verticalDataStream, err = verticalDataSource(verticalDataFile, nThreads); err != nil {
			return err
		}
	}

	fade := cmd.Flag("fade").Value.String()

	fadeStartFrame, err := cmd.Flags().GetInt32("fade-start-frame")
	if err != nil {
		return fmt.Errorf("Invalid fade-start-frame value")
	}
	fadeEndFrame, err := cmd.Flags().GetInt32("fade-end-frame")
	if err != nil {
		return fmt.Errorf("Invalid fade-end-frame value")
	}
	fadeLevel1, err := cmd.Flags().GetFloat64("fade-level-1")
	if err != nil {
		return fmt.Errorf("Invalid fade-level-1 value")
	}
	fadeLevel2, err := cmd.Flags().GetFloat64("fade-level-2")
	if err != nil {
		return fmt.Errorf("Invalid fade-level-2 value")
	}

	bypassLibavReader, err := cmd.Flags().GetBool("bypass-libav-reader")
	if err != nil {
		return fmt.Errorf("Invalid bypass-libav-reader value")
	}

	copyModeStr, err := cmd.Flags().GetString("copy-mode")
	if err != nil {
		return fmt.Errorf("Invalid copy-mode value")
	}
	copyMode := goavpipe.CopyModeUnknown
	switch copyModeStr {
	case "", "none":
		copyMode = goavpipe.CopyModeNone
	case "raw":
		copyMode = goavpipe.CopyModeRaw
	case "raw_only":
		copyMode = goavpipe.CopyModeRawOnly
	case "remuxed":
		copyMode = goavpipe.CopyModeRemuxed
	default:
		return fmt.Errorf("Unsupported copy-mode value")
	}

	copyPackagingStr, err := cmd.Flags().GetString("copy-packaging")
	if err != nil {
		return fmt.Errorf("Invalid copy-packaging value")
	}
	copyPackaging, err := copyPackagingMode(copyPackagingStr)
	if err != nil {
		return err
	}

	cryptScheme := goavpipe.CryptNone
	val := cmd.Flag("crypt-scheme").Value.String()
	if len(val) > 0 {
		switch val {
		case "aes-128":
			cryptScheme = goavpipe.CryptAES128
		case "cenc":
			cryptScheme = goavpipe.CryptCENC
		case "cbc1":
			cryptScheme = goavpipe.CryptCBC1
		case "cens":
			cryptScheme = goavpipe.CryptCENS
		case "cbcs":
			cryptScheme = goavpipe.CryptCBCS
		case "none":
			break
		default:
			return fmt.Errorf("Invalid crypt-scheme: %s", val)
		}
	}
	cryptIV := cmd.Flag("crypt-iv").Value.String()
	cryptKey := cmd.Flag("crypt-key").Value.String()
	cryptKID := cmd.Flag("crypt-kid").Value.String()
	cryptKeyURL := cmd.Flag("crypt-key-url").Value.String()

	extractImageIntervalTs, err := cmd.Flags().GetInt64("extract-image-interval-ts")
	if err != nil {
		return fmt.Errorf("extract-image-interval-ts is not valid")
	}

	dir := "O"
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		os.Mkdir(dir, 0755)
	}

	params := &goavpipe.XcParams{
		Url: filename,
		InputCfg: goavpipe.InputConfig{
			CopyMode:          copyMode,
			CopyPackaging:     copyPackaging,
			BypassLibavReader: bypassLibavReader,
		},
		BypassTranscoding:      bypass,
		Format:                 format,
		StartTimeTs:            startTimeTs,
		StartPts:               startPts,
		DurationTs:             durationTs,
		StartSegmentStr:        startSegmentStr,
		StartFragmentIndex:     startFragmentIndex,
		VideoBitrate:           videoBitrate,
		AudioBitrate:           audioBitrate,
		SampleRate:             sampleRate,
		CrfStr:                 crfStr,
		Preset:                 preset,
		AudioSegDurationTs:     audioSegDurationTs,
		VideoSegDurationTs:     videoSegDurationTs,
		SegDuration:            segDuration,
		Ecodec:                 encoder,
		Ecodec2:                audioEncoder,
		Dcodec:                 decoder,
		Dcodec2:                audioDecoder,
		EncHeight:              encHeight, // -1 means use source height, other values 2160, 720
		EncWidth:               encWidth,  // -1 means use source width, other values 3840, 1280
		CryptIV:                cryptIV,
		CryptKey:               cryptKey,
		CryptKID:               cryptKID,
		CryptKeyURL:            cryptKeyURL,
		CryptScheme:            cryptScheme,
		XcType:                 xcType,
		WatermarkTimecode:      watermarkTimecode,
		WatermarkTimecodeRate:  watermarkTimecodeRate,
		WatermarkText:          watermarkText,
		WatermarkXLoc:          watermarkXloc,
		WatermarkYLoc:          watermarkYloc,
		WatermarkRelativeSize:  watermarkRelativeSize,
		WatermarkFontColor:     watermarkFontColor,
		WatermarkShadow:        watermarkShadow,
		WatermarkShadowColor:   watermarkShadowColor,
		WatermarkOverlay:       string(overlayImage),
		WatermarkOverlayType:   watermarkOverlayType,
		ForceKeyInt:            forceKeyInterval,
		RcMaxRate:              rcMaxRate,
		RcBufferSize:           rcBufferSize,
		GPUIndex:               gpuIndex,
		MaxCLL:                 maxCLL,
		MasterDisplay:          masterDisplay,
		BitDepth:               bitDepth,
		PreserveDolbyVision:    preserveDolbyVision,
		ForceEqualFDuration:    forceEqualFrameDuration,
		SyncAudioToStreamId:    int(syncAudioToStreamId),
		AncStreamId:            ancStreamId,
		StreamId:               streamId,
		Listen:                 listen,
		ConnectionTimeout:      int(connectionTimeout),
		FilterDescriptor:       filterDescriptor,
		SkipDecoding:           skipDecoding,
		ExtractImageIntervalTs: extractImageIntervalTs,
		ChannelLayout:          channelLayout,
		DebugFrameLevel:        debugFrameLevel,
		VideoTimeBase:          int(videoTimeBase),
		VideoFrameDurationTs:   int(videoFrameDurationTs),
		VideoLayout:            videoLayout,
		Seekable:               seekable,
		Rotate:                 int(rotate),
		Profile:                profile,
		Level:                  int(level),
		VideoRefs:              int(videoRefs),
		Deinterlace:            int(deinterlace),
		Vertical:               int(vertical),
		VerticalData:           verticalData,
		Fade:                   fade,
		FadeStartFrame:         int(fadeStartFrame),
		FadeEndFrame:           int(fadeEndFrame),
		FadeLevel1:             fadeLevel1,
		FadeLevel2:             fadeLevel2,
	}

	err = getAudioIndexes(params, audioIndex)
	if err != nil {
		return err
	}

	params.WatermarkOverlayLen = len(params.WatermarkOverlay)

	extractImages := cmd.Flag("extract-images-ts").Value.String()
	if err = parseExtractImagesTs(params, extractImages); err != nil {
		return err
	}

	if verticalDataStream {
		// Opening a FIFO blocks until the producer opens its end; say so, or an
		// elvxc started before its crop tracker looks hung.
		fmt.Printf("Opening vertical-data stream %s (waits for a writer)\n", verticalDataFile)
		verticalDataReader, openErr := os.Open(verticalDataFile)
		if openErr != nil {
			return fmt.Errorf("failed to open vertical-data stream: %w", openErr)
		}
		params.VerticalDataReader = verticalDataReader
	}

	// Overlay: the spec gives the layout and any fixed events, served by a static source; with --overlay-events
	// the events come from a stamper that every job of this run shares, so they all switch on the same frame;
	// with --overlay-anc they come from the input's own venue clock feed.
	var stamper *overlayStamper
	var feed *ancFeed
	var keysLog *stamp.Log
	overlayANC, _ := cmd.Flags().GetBool("overlay-anc")
	keysPath := cmd.Flag("overlay-keys").Value.String()
	if specPath := cmd.Flag("overlay").Value.String(); specPath != "" {
		ov, events, spec, err := loadOverlaySpec(specPath)
		if err != nil {
			return err
		}
		params.Overlay = ov
		if eventsPath := cmd.Flag("overlay-events").Value.String(); overlayANC && eventsPath != "" {
			return fmt.Errorf("--overlay-anc and --overlay-events are exclusive")
		} else if keysPath != "" && (overlayANC || eventsPath != "") {
			return fmt.Errorf("--overlay-keys is exclusive with --overlay-anc and --overlay-events")
		} else if overlayANC {
			eventLog := stamp.NewLog(goavpipe.KindOverlay)
			var lastSeq int64
			for _, e := range events {
				if err := eventLog.Append(e); err != nil {
					return fmt.Errorf("overlay events: %w", err)
				}
				lastSeq = e.Seq
			}
			venue := stamp.NewVenueFeed()
			bindings, closeRender, err := overlayBindings(cmd, "--overlay-anc", ov, eventLog, venue)
			if err != nil {
				return err
			}
			defer closeRender()
			ancStamper := stamp.NewANC(eventLog, overlayTimescale, venue, bindings)
			ancStamper.SetSeq(lastSeq)
			feed = &ancFeed{stamper: ancStamper, venue: venue, log: eventLog}
		} else if keysPath != "" {
			if len(events) > 0 {
				return fmt.Errorf("--overlay-keys: the spec has events of its own")
			}
			f, err := os.Open(keysPath)
			if err != nil {
				return fmt.Errorf("--overlay-keys: %w", err)
			}
			defer f.Close()
			r, err := stamp.NewKeyLineReader(f)
			if err != nil {
				return fmt.Errorf("--overlay-keys: %w", err)
			}
			// The events are in the stream's timescale, on the input's own timeline. A slot without a binding of
			// its own shows what the venue feed's slot of that name does, as with --overlay-anc.
			ov.Timescale = r.Header().Timescale
			keysLog = stamp.NewLog(goavpipe.KindOverlay)
			bindings, closeRender, err := overlayBindings(cmd, "--overlay-keys", ov, keysLog,
				r.Header().WithDefaults(stamp.DefaultVenueMapping().Bindings()))
			if err != nil {
				return err
			}
			defer closeRender()
			records, err := stampKeys(r, keysLog, bindings)
			if err != nil {
				return fmt.Errorf("--overlay-keys: %w", err)
			}
			log.Info("AVCMD overlay-keys", "records", records, "events", len(keysLog.Events(goavpipe.KindOverlay)))
		} else if eventsPath != "" {
			src, err := openOverlayEvents(eventsPath)
			if err != nil {
				return fmt.Errorf("overlay events: %w", err)
			}
			var eventLog io.Writer
			if logPath := cmd.Flag("overlay-log").Value.String(); logPath != "" {
				f, err := os.Create(logPath)
				if err != nil {
					return fmt.Errorf("overlay log: %w", err)
				}
				defer f.Close()
				eventLog = f
			}
			stamper = newOverlayStamper(ov, events, spec.DelayMs, src, eventLog)
		} else {
			params.Events = goavpipe.StaticSource(overlayTimed(events), nil, goavpipe.KindOverlay)
		}
	}

	// The global input opener is used for stats - if not set, some handlers will fail (eg. mpegts Open)
	goavpipe.InitIOHandler(&elvxcInputOpener{url: filename, anc: feed}, nil)

	outOpener := &elvxcOutputOpener{dir: dir}
	done := make(chan interface{})

	for i := 0; i < int(nThreads); i++ {
		jobParams := params
		if stamper != nil || feed != nil || keysLog != nil {
			// Each job owns its source handle: avpipe closes it when the job ends
			p := *params
			switch {
			case stamper != nil:
				p.Events = stamper.handle()
			case feed != nil:
				p.Events = feed.log.Source(0)
			default:
				p.Events = keysLog.Source(0)
			}
			jobParams = &p
		}
		go func(params *goavpipe.XcParams, filename string) {

			goavpipe.InitUrlIOHandlerIfNotPresent(filename, nil, outOpener)

			err := avpipe.Xc(params)
			if err != nil {
				done <- fmt.Errorf("failed transcoding %s, err=%v", filename, err)
			} else {
				done <- nil
			}
		}(jobParams, filename)
	}

	var lastError error
	for i := 0; i < int(nThreads); i++ {
		err := <-done // Wait for background goroutines to finish
		if err != nil {
			lastError = err.(error)
			fmt.Println(err)
		}
	}

	return lastError
}

// verticalDataSource decides how --vertical-data is consumed. A regular file is
// loaded whole: check_params validates it before the job starts and the
// read-only buffer can be shared by all transcoding threads. Anything else
// (FIFO, pipe, socket) is streamed one record per frame, so stream is returned
// for the caller to open it as VerticalDataReader, and since a stream can back
// only one job it is refused with more than one thread. Deciding never opens
// the path: opening a FIFO blocks until its producer connects.
func verticalDataSource(path string, nThreads int32) (buf []byte, stream bool, err error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, false, fmt.Errorf("vertical-data: %w", err)
	}
	if !fi.Mode().IsRegular() {
		if nThreads != 1 {
			return nil, false, fmt.Errorf("vertical-data streaming requires exactly one transcoding thread")
		}
		return nil, true, nil
	}
	if buf, err = os.ReadFile(path); err != nil {
		return nil, false, fmt.Errorf("failed to read vertical-data file: %w", err)
	}
	return buf, false, nil
}

// copyPackagingMode parses --copy-packaging. Unset means the transport applies
// its own default - RtpTs for RTP, RawTs for UDP.
func copyPackagingMode(s string) (transport.TsPackagingMode, error) {
	switch s {
	case "":
		return transport.UnknownPackagingMode, nil
	case "raw_ts":
		return transport.RawTs, nil
	case "rtp_ts":
		return transport.RtpTs, nil
	case "ats_ts":
		return transport.AtsTs, nil
	}
	return transport.UnknownPackagingMode, fmt.Errorf("Unsupported copy-packaging value %q", s)
}
