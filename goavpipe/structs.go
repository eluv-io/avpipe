package goavpipe

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/eluv-io/avpipe/broadcastproto/transport"
	"github.com/eluv-io/avpipe/goavpipe/util"
	"github.com/eluv-io/common-go/format/duration"
	"github.com/eluv-io/common-go/media/rtp"
)

type AVStatType int

const (
	AV_IN_STAT_BYTES_READ               = 1
	AV_IN_STAT_AUDIO_FRAME_READ         = 2
	AV_IN_STAT_VIDEO_FRAME_READ         = 3
	AV_IN_STAT_DECODING_AUDIO_START_PTS = 4
	AV_IN_STAT_DECODING_VIDEO_START_PTS = 5
	AV_OUT_STAT_BYTES_WRITTEN           = 6
	AV_OUT_STAT_FRAME_WRITTEN           = 7
	AV_IN_STAT_FIRST_KEYFRAME_PTS       = 8
	AV_OUT_STAT_ENCODING_END_PTS        = 9
	AV_OUT_STAT_START_FILE              = 10
	AV_OUT_STAT_END_FILE                = 11
	AV_IN_STAT_DATA_SCTE35              = 12
	AV_IN_STAT_MPEGTS                   = 13
	AV_IN_STAT_MPEGTS_START             = 14
	AV_IN_STAT_MPEGTS_BYTES_WRITTEN     = 15
	AV_IN_STAT_DATA_ANC                 = 16 // in_stat_data_anc in avpipe_xc.h; the argument is *AncPacket
)

// AncPacket is the argument of AV_IN_STAT_DATA_ANC: one SMPTE ST 2038 PES packet from the input, carrying the
// ancillary data packets of one video frame bit-packed as the standard lays them out. avpipe does not parse the
// payload. The stat fires once per PES packet, in input order, from a delivery goroutine that is fed by the read
// loop through a bounded queue, so it may arrive after other stats of later frames. On a live input (udp, srt,
// rtp, rtmp) a consumer that falls behind loses packets rather than stalling the input: Dropped counts the packets
// dropped between the previous delivered one and this one. On a file input the read loop waits instead and
// Dropped is always 0. Pts and Dts are in the data stream's time base, which is 1/90000 for an MPEG-TS input.
type AncPacket struct {
	Pts         int64
	Dts         int64
	TimeBaseNum int
	TimeBaseDen int
	Payload     []byte
	Dropped     int
}

func (a AVStatType) Name() string {
	switch a {
	case AV_IN_STAT_BYTES_READ:
		return "AV_IN_STAT_BYTES_READ"
	case AV_IN_STAT_AUDIO_FRAME_READ:
		return "AV_IN_STAT_AUDIO_FRAME_READ"
	case AV_IN_STAT_VIDEO_FRAME_READ:
		return "AV_IN_STAT_VIDEO_FRAME_READ"
	case AV_IN_STAT_DECODING_AUDIO_START_PTS:
		return "AV_IN_STAT_DECODING_AUDIO_START_PTS"
	case AV_IN_STAT_DECODING_VIDEO_START_PTS:
		return "AV_IN_STAT_DECODING_VIDEO_START_PTS"
	case AV_IN_STAT_FIRST_KEYFRAME_PTS:
		return "AV_IN_STAT_FIRST_KEYFRAME_PTS"
	case AV_OUT_STAT_BYTES_WRITTEN:
		return "AV_OUT_STAT_BYTES_WRITTEN"
	case AV_OUT_STAT_FRAME_WRITTEN:
		return "AV_OUT_STAT_FRAME_WRITTEN"
	case AV_OUT_STAT_ENCODING_END_PTS:
		return "AV_OUT_STAT_ENCODING_END_PTS"
	case AV_OUT_STAT_START_FILE:
		return "AV_OUT_STAT_START_FILE"
	case AV_OUT_STAT_END_FILE:
		return "AV_OUT_STAT_END_FILE"
	case AV_IN_STAT_DATA_SCTE35:
		return "AV_IN_STAT_DATA_SCTE35"
	case AV_IN_STAT_MPEGTS:
		return "AV_IN_STAT_MPEGTS"
	case AV_IN_STAT_MPEGTS_START:
		return "AV_IN_STAT_MPEGTS_START"
	case AV_IN_STAT_MPEGTS_BYTES_WRITTEN:
		return "AV_IN_STAT_MPEGTS_BYTES_WRITTEN"
	case AV_IN_STAT_DATA_ANC:
		return "AV_IN_STAT_DATA_ANC"
	default:
		return fmt.Sprintf("Unknown(%d)", a)
	}

}

// AVType ...
type AVType int

const (
	// Unknown 0
	Unknown AVType = iota
	// DASHManifest 1
	DASHManifest
	// DASHVideoInit 2
	DASHVideoInit
	// DASHVideoSegment 3
	DASHVideoSegment
	// DASHAudioInit 4
	DASHAudioInit
	// DASHAudioSegment 5
	DASHAudioSegment
	// HLSMasterM3U 6
	HLSMasterM3U
	// HLSVideoM3U 7
	HLSVideoM3U
	// HLSAudioM3U 8
	HLSAudioM3U
	// AES128Key 9
	AES128Key
	// MP4Stream 10
	MP4Stream
	// FMP4Stream 11 (Fragmented MP4)
	FMP4Stream
	// MP4Segment 12
	MP4Segment
	// FMP4VideoSegment 13
	FMP4VideoSegment
	// FMP4AudioSegment 14
	FMP4AudioSegment
	// MuxSegment 15
	MuxSegment
	// FrameImage 16
	FrameImage
	// MpegtsSegment 17
	MpegtsSegment
)

func (a AVType) Name() string {
	switch a {
	case DASHManifest:
		return "DASHManifest"
	case DASHVideoInit:
		return "DASHVideoInit"
	case DASHVideoSegment:
		return "DASHVideoSegment"
	case DASHAudioInit:
		return "DASHAudioInit"
	case DASHAudioSegment:
		return "DASHAudioSegment"
	case HLSMasterM3U:
		return "HLSMasterM3U"
	case HLSVideoM3U:
		return "HLSVideoM3U"
	case HLSAudioM3U:
		return "HLSAudioM3U"
	case AES128Key:
		return "AES128Key"
	case MP4Stream:
		return "MP4Stream"
	case FMP4Stream:
		return "FMP4Stream"
	case MP4Segment:
		return "MP4Segment"
	case FMP4VideoSegment:
		return "FMP4VideoSegment"
	case FMP4AudioSegment:
		return "FMP4AudioSegment"
	case MuxSegment:
		return "MuxSegment"
	case FrameImage:
		return "FrameImage"
	case MpegtsSegment:
		return "MpegtsSegment"
	default:
		return fmt.Sprintf("Unknown(%d)", a)
	}
}

type AVClass = string

var AVClassE = struct {
	Mez      AVClass
	Abr      AVClass
	Manifest AVClass
	Mux      AVClass
	Frame    AVClass
	Unknown  AVClass
}{
	Mez:      "mez",
	Abr:      "abr",
	Manifest: "manifest",
	Mux:      "mux",
	Frame:    "frame",
	Unknown:  "unknown",
}

func (a AVType) AVClass() AVClass {
	switch a {
	case FMP4AudioSegment, FMP4VideoSegment, MP4Segment:
		return AVClassE.Mez
	case DASHAudioInit, DASHAudioSegment, DASHVideoInit, DASHVideoSegment:
		return AVClassE.Abr
	case HLSAudioM3U, HLSMasterM3U, HLSVideoM3U, DASHManifest:
		return AVClassE.Manifest
	case FrameImage:
		return AVClassE.Frame
	case MuxSegment, MP4Stream, FMP4Stream:
		return AVClassE.Mux
	default:
		return AVClassE.Unknown
	}
}

// This is corresponding to AV_NOPTS_VALUE
const AvNoPtsValue = uint64(0x8000000000000000)

// NoPts is AV_NOPTS_VALUE as a pts: no timestamp. It is what an OutputOpener is given for a segment whose
// first frame is not known when the segment is opened.
const NoPts = int64(math.MinInt64)

type XcType int

const (
	XcNone             XcType = iota
	XcVideo            XcType = 1
	XcAudio            XcType = 2
	XcAll              XcType = 3  // XcAudio | XcVideo
	XcAudioMerge       XcType = 6  // XcAudio | 0x04
	XcAudioJoin        XcType = 10 // XcAudio | 0x08
	XcAudioPan         XcType = 18 // XcAudio | 0x10
	XcMux              XcType = 32
	XcExtractImages    XcType = 65  // XcVideo | 2^6
	XcExtractAllImages XcType = 129 // XcVideo | 2^7
	Xcprobe            XcType = 256
)

type XcProfile int

const (
	XcProfileNone         XcProfile = iota
	XcProfileH264BaseLine           = 66  // C.AV_PROFILE_H264_BASELINE
	XcProfileH264Heigh              = 100 // C.AV_PROFILE_H264_HIGH
	XcProfileH264Heigh10            = 110 // C.AV_PROFILE_H264_HIGH_10
)

func XcTypeFromString(xcTypeStr string) XcType {
	var xcType XcType
	switch xcTypeStr {
	case "all":
		xcType = XcAll
	case "video":
		xcType = XcVideo
	case "audio":
		xcType = XcAudio
	case "audio-join":
		xcType = XcAudioJoin
	case "audio-merge":
		xcType = XcAudioMerge
	case "audio-pan":
		xcType = XcAudioPan
	case "mux":
		xcType = XcMux
	case "extract-images":
		xcType = XcExtractImages
	case "extract-all-images":
		xcType = XcExtractAllImages
	default:
		xcType = XcNone
	}

	return xcType
}

type ImageType int

const (
	UnknownImage = iota
	PngImage
	JpgImage
	GifImage
)

// VideoLayout describes how a video stream encodes one or more views.
// Used by XcParams (input) and CodecInfo (decoded output)
// Numeric values match libavpipe video_layout_t
// TODO: consolidate VideoLayout and mp4e.Mp4VideoLayout (same constants 0/3/4/10)
type VideoLayout int

const (
	VideoLayoutMono   VideoLayout = 0
	VideoLayoutSbs    VideoLayout = 3  // frame-packed side-by-side
	VideoLayoutTb     VideoLayout = 4  // frame-packed top-bottom
	VideoLayoutMVHEVC VideoLayout = 10 // multi-layer HEVC (MV-HEVC)
)

func (l VideoLayout) String() string {
	switch l {
	case VideoLayoutMono:
		return "mono"
	case VideoLayoutSbs:
		return "sbs"
	case VideoLayoutTb:
		return "tb"
	case VideoLayoutMVHEVC:
		return "mvhevc"
	}
	return fmt.Sprintf("unknown(%d)", int(l))
}

// CryptScheme is the content encryption scheme
type CryptScheme int

const (
	// CryptNone - clear
	CryptNone CryptScheme = iota
	// CryptAES128 - AES-128
	CryptAES128
	// CryptCENC - CENC AES-CTR
	CryptCENC
	// CryptCBC1 - CENC AES-CBC
	CryptCBC1
	// CryptCENS - CENC AES-CTR Pattern
	CryptCENS
	// CryptCBCS - CENC AES-CBC Pattern
	CryptCBCS
)

// XcParams should match with xcparams_t in avpipe_xc.h
type XcParams struct {
	Url                    string         `json:"url"`
	InputCfg               InputConfig    `json:"input_cfg"`
	BypassTranscoding      bool           `json:"bypass,omitempty"`
	Format                 string         `json:"format,omitempty"`
	StartTimeTs            int64          `json:"start_time_ts,omitempty"`
	StartPts               int64          `json:"start_pts,omitempty"` // Start PTS for output
	DurationTs             int64          `json:"duration_ts,omitempty"`
	StartSegmentStr        string         `json:"start_segment_str,omitempty"`
	VideoBitrate           int32          `json:"video_bitrate,omitempty"`
	AudioBitrate           int32          `json:"audio_bitrate,omitempty"`
	SampleRate             int32          `json:"sample_rate,omitempty"` // Audio sampling rate
	RcMaxRate              int32          `json:"rc_max_rate,omitempty"`
	RcBufferSize           int32          `json:"rc_buffer_size,omitempty"`
	CrfStr                 string         `json:"crf_str,omitempty"`
	Preset                 string         `json:"preset,omitempty"`
	AudioSegDurationTs     int64          `json:"audio_seg_duration_ts,omitempty"`
	VideoSegDurationTs     int64          `json:"video_seg_duration_ts,omitempty"`
	SegDuration            string         `json:"seg_duration,omitempty"`
	StartFragmentIndex     int32          `json:"start_fragment_index,omitempty"`
	ForceKeyInt            int32          `json:"force_keyint,omitempty"`
	Ecodec                 string         `json:"ecodec,omitempty"`    // Video encoder
	Ecodec2                string         `json:"ecodec2,omitempty"`   // Audio encoder
	Dcodec                 string         `json:"dcodec,omitempty"`    // Video decoder
	Dcodec2                string         `json:"dcodec2,omitempty"`   // Audio decoder
	GPUIndex               int32          `json:"gpu_index,omitempty"` // GPU index if encoder/decoder is GPU (nvidia)
	EncHeight              int32          `json:"enc_height,omitempty"`
	EncWidth               int32          `json:"enc_width,omitempty"`
	CryptIV                string         `json:"crypt_iv,omitempty"`
	CryptKey               string         `json:"crypt_key,omitempty"`
	CryptKID               string         `json:"crypt_kid,omitempty"`
	CryptKeyURL            string         `json:"crypt_key_url,omitempty"`
	CryptScheme            CryptScheme    `json:"crypt_scheme,omitempty"`
	XcType                 XcType         `json:"xc_type,omitempty"`
	Seekable               bool           `json:"seekable,omitempty"`
	WatermarkText          string         `json:"watermark_text,omitempty"`
	WatermarkTimecode      string         `json:"watermark_timecode,omitempty"`
	WatermarkTimecodeRate  float32        `json:"watermark_timecode_rate,omitempty"`
	WatermarkXLoc          string         `json:"watermark_xloc,omitempty"`
	WatermarkYLoc          string         `json:"watermark_yloc,omitempty"`
	WatermarkRelativeSize  float32        `json:"watermark_relative_size,omitempty"`
	WatermarkFontColor     string         `json:"watermark_font_color,omitempty"`
	WatermarkShadow        bool           `json:"watermark_shadow,omitempty"`
	WatermarkShadowColor   string         `json:"watermark_shadow_color,omitempty"`
	WatermarkOverlay       string         `json:"watermark_overlay,omitempty"`      // Buffer containing overlay image
	WatermarkOverlayLen    int            `json:"watermark_overlay_len,omitempty"`  // Length of overlay image
	WatermarkOverlayType   ImageType      `json:"watermark_overlay_type,omitempty"` // Type of overlay image (i.e PngImage, ...)
	StreamId               int32          `json:"stream_id"`                        // Specify stream by ID (instead of index)
	AudioIndex             []int32        `json:"audio_index"`                      // the length of this is equal to the number of audios
	ChannelLayout          int            `json:"channel_layout"`                   // Audio channel layout
	MaxCLL                 string         `json:"max_cll,omitempty"`
	MasterDisplay          string         `json:"master_display,omitempty"`
	VideoLayout            int32          `json:"video_layout,omitempty"`
	BitDepth               int32          `json:"bitdepth,omitempty"`
	PreserveDolbyVision    bool           `json:"preserve_dolby_vision,omitempty"`
	SyncAudioToStreamId    int            `json:"sync_audio_to_stream_id"`
	ForceEqualFDuration    bool           `json:"force_equal_frame_duration,omitempty"`
	MuxingSpec             string         `json:"muxing_spec,omitempty"`
	Listen                 bool           `json:"listen"`
	ConnectionTimeout      int            `json:"connection_timeout"`
	FilterDescriptor       string         `json:"filter_descriptor"`
	SkipDecoding           bool           `json:"skip_decoding"`
	DebugFrameLevel        bool           `json:"debug_frame_level"`
	ExtractImageIntervalTs int64          `json:"extract_image_interval_ts,omitempty"`
	ExtractImagesTs        []int64        `json:"extract_images_ts,omitempty"`
	VideoTimeBase          int            `json:"video_time_base,omitempty"`
	VideoFrameDurationTs   int            `json:"video_frame_duration_ts,omitempty"`
	Rotate                 int            `json:"rotate,omitempty"`
	Profile                string         `json:"profile,omitempty"`
	Level                  int            `json:"level,omitempty"`      // codec level_idc: H.264 level x10 (4.1 = 41), HEVC x30 (4.1 = 123); 0 = encoder default
	VideoRefs              int            `json:"video_refs,omitempty"` // reference frames, 0 = encoder default
	Deinterlace            int            `json:"deinterlace,omitempty"`
	Timecode               string         `json:"timecode,omitempty"`
	Vertical               int            `json:"vertical,omitempty"` // vertical_type: 0=none, 1=32bpf
	VerticalData           []byte         `json:"vertical_data,omitempty"`
	VerticalDataReader     io.ReadCloser  `json:"-"` // Streaming version of VerticalData
	Fade                   string         `json:"fade,omitempty"`
	FadeStartFrame         int            `json:"fade_start_frame,omitempty"`
	FadeEndFrame           int            `json:"fade_end_frame,omitempty"`
	FadeLevel1             float64        `json:"fade_level_1,omitempty"`
	FadeLevel2             float64        `json:"fade_level_2,omitempty"`
	AncStreamId            int            `json:"anc_stream_id,omitempty"` // Stream id (TS PID) of the SMPTE ST 2038 data stream when the PMT does not mark it; 0 = the smpte_2038 stream
	Overlay                *OverlayParams `json:"overlay,omitempty"`       // Burned-in graphics driven by timed events
	Events                 EventSource    `json:"-"`                       // The job's source of timed events; required with Overlay
}

func (p *XcParams) String() string { return util.JSONString(p) }

// Overlay slot types
const (
	OverlaySlotText  = "text"  // A string drawn with the slot's font
	OverlaySlotClock = "clock" // A clock that runs on media time
	OverlaySlotImage = "image" // An image from the overlay's library
)

// OverlaySlot is one drawable element of an overlay. Positions and sizes are fractions, so one layout fits every
// rendition.
//
// An image slot is placed in the output frame. Size and H give the largest width and height it may take, as
// fractions of the frame's width and height. Without Aspect that box is the slot's rect, and each image is scaled
// to the largest size that fits inside it, keeping its own aspect. With Aspect the rect is the largest one of that
// aspect that fits inside the box, so it has the same shape in every frame: in a wide frame H limits it, in a
// narrow one Size does. H may be left out with Aspect, and the frame's height is then the limit. X anchors the
// rect's left edge, middle or right edge as Align says, and an image narrower than the rect sits at that same edge
// of it. With Align center and X 0.5 an image keeps the middle of the frame whatever the frame's aspect.
//
// A text or clock slot is placed in the output frame, or with In inside the rect of an image slot: X is then a
// fraction of that rect's width from its left edge, Y a fraction of its height from its top edge, and Size the font
// size as a fraction of its height. The text follows the image slot wherever its rect lies and however large it is,
// so a layout whose image slot has an Aspect draws the same picture in frames of different aspect. The rect comes
// from the layout alone: the images an event names do not move the text. In names an image slot, never a text or
// clock slot, and an image slot has no In.
type OverlaySlot struct {
	Name    string  `json:"name"`
	Type    string  `json:"type"`              // OverlaySlotText, OverlaySlotClock or OverlaySlotImage
	X       float64 `json:"x"`                 // Anchor as a fraction of the output width, or with In of the image slot's rect (0..1); see Align
	Y       float64 `json:"y"`                 // Top edge as a fraction of the output height, or with In of the image slot's rect (0..1)
	Size    float64 `json:"size"`              // text/clock: font size as a fraction of the output height, or with In of the image slot's rect; image: largest width as a fraction of the output width
	H       float64 `json:"h,omitempty"`       // image: largest height as a fraction of the output height; required unless Aspect is set, which makes it the whole height
	Aspect  float64 `json:"aspect,omitempty"`  // image: width over height of the slot's rect, for example 3.2 for a 512x160 picture; 0 makes the Size by H box the rect
	In      string  `json:"in,omitempty"`      // text/clock: name of the image slot whose rect X, Y and Size are fractions of; empty places the slot in the output frame
	Font    string  `json:"font,omitempty"`    // text/clock: a font file, or when it names no file a fontconfig pattern such as "Arial:bold" (needs an ffmpeg built with fontconfig). fontconfig always answers with some font: a pattern that matches nothing, and a file that is missing, are drawn in its default font without an error
	Color   string  `json:"color,omitempty"`   // text/clock: ffmpeg colour name or 0xRRGGBB[AA], default white
	Align   string  `json:"align,omitempty"`   // left (default), center or right - which edge X anchors: of the drawn text, or of an image slot's rect and of the image as drawn in it
	Format  string  `json:"format,omitempty"`  // clock: mm:ss (default), h:mm:ss, game (m:ss above a minute, s.t below) or shot (s above five seconds, s.t below; a countdown is cut off as a shot clock is, 5.9 s left reads 5 and 4.99 s reads 4.9)
	Default string  `json:"default,omitempty"` // image: library image shown when no event names one
	Fade    int64   `json:"fade,omitempty"`    // image: every change of the slot (including to or from hidden) cross-fades over this many ms, timed from the event's pts
	// From says which part of the stream's overlay state the slot shows, for a stamper that turns that state into
	// events (package stamp). The compositor does not read it: it draws what the events say.
	From *OverlayBinding `json:"from,omitempty"`
}

// OverlayRendererTemplate is the OverlayBinding.Renderer of a picture drawn from a template outside avpipe.
const OverlayRendererTemplate = "template"

// OverlayBinding binds a slot to keys of the stream's overlay state, the named values a feed publishes (package
// stamp). Exactly one form is set, and it must fit the slot's type:
//
//   - Key on a text slot: the key's value as text. The slot is hidden while the key is unset.
//   - Text on a text slot: the string with every {key} replaced by that key's value. The slot is hidden while
//     every key in it is unset; an unset key among set ones reads as empty.
//   - Timer on a clock slot: the timer key. The slot is hidden while the key is unset.
//   - Key on an image slot: the library image named by the key's value, or with Images the image Images names
//     for that value. The slot is hidden while the key is unset, and with Images for a value it has no entry for.
//   - Renderer OverlayRendererTemplate with Keys on an image slot: one picture of those keys, named by the hash
//     of their values and drawn once per distinct set of values. While every key is unset no event names a
//     picture for the slot, so it shows its Default: the picture of the template before any state when whoever
//     runs the job supplies one, and nothing otherwise. Keys may be empty, for a template that shows no state:
//     the Default is then all the slot ever shows.
//
// A text or clock slot without a binding takes the feed's default for its name, or else the key of its own name
// when the feed publishes one (a text slot named period shows the key period). An image slot without a binding,
// and any slot the feed has nothing for, is not driven by the state.
type OverlayBinding struct {
	Key      string            `json:"key,omitempty"`
	Text     string            `json:"text,omitempty"`
	Timer    string            `json:"timer,omitempty"`
	Images   map[string]string `json:"images,omitempty"`   // with Key on an image slot: key value -> library image name
	Renderer string            `json:"renderer,omitempty"` // OverlayRendererTemplate, or empty
	Keys     []string          `json:"keys,omitempty"`     // with Renderer: the keys the picture shows
}

// OverlayParams describes a graphic burned into the output video: a static layout of slots, an image library and
// the timing policy. The slots' values come from the job's EventSource (XcParams.Events) as OverlayEvents of
// KindOverlay: on each decoded frame the latest event with Pts <= the frame's pts is in effect, so every rendition
// of the same input switches on the same frame.
type OverlayParams struct {
	Timescale int64             `json:"timescale"` // Units of OverlayEvent.Pts; OverlayDefaultTimescale when 0
	Slots     []OverlaySlot     `json:"slots"`
	Images    map[string][]byte `json:"images,omitempty"`     // PNG bytes by library name
	WaitMs    int64             `json:"wait_ms,omitempty"`    // How long a frame waits for its event or image; OverlayDefaultWaitMs when 0
	OnTimeout string            `json:"on_timeout,omitempty"` // OverlayTimeoutFail (default) or OverlayTimeoutHold
}

// NewXcParams initializes a XcParams struct with unset/default values
func NewXcParams() *XcParams {
	return &XcParams{
		AudioBitrate:           128000,
		AudioSegDurationTs:     -1,
		BitDepth:               8,
		CrfStr:                 "23",
		DurationTs:             -1,
		Ecodec:                 "libx264",
		Ecodec2:                "aac",
		EncHeight:              -1,
		EncWidth:               -1,
		ExtractImageIntervalTs: -1,
		GPUIndex:               -1,
		SampleRate:             -1,
		SegDuration:            "30",
		StartFragmentIndex:     1,
		StartSegmentStr:        "1",
		StreamId:               -1,
		SyncAudioToStreamId:    -1,
		VideoBitrate:           -1,
		VideoSegDurationTs:     -1,
		WatermarkFontColor:     "white",
		WatermarkOverlayType:   JpgImage,
		WatermarkRelativeSize:  0.05,
		WatermarkShadow:        false,
		WatermarkShadowColor:   "black",
		WatermarkTimecodeRate:  -1,
		WatermarkXLoc:          "W*0.05",
		WatermarkYLoc:          "H*0.9",
	}
}

// Custom unmarshalJSON for XcParams to make things backwards compatible with prior serialization
//
// Explanations of backwards compatible serializations:
//  1. NEW: The number of audios is specified by the length of the `AudioIndex` slice.
//     OLD: The number of audios was specified by a larger `AudioIndex` array and a `n_audio` field specifying the number.
//     CONVERSION: If a `n_audio` field exists, the `AudioIndex` slice is shortened to be that length.
func (p *XcParams) UnmarshalJSON(data []byte) error {
	// The alias does not have the problematic unmarshal JSON that makes embedding XcParams into xcParamsDecoder bad
	type xcpAlias XcParams

	type xcParamsDecoder struct {
		xcpAlias
		NumAudio int32 `json:"n_audio"`
	}

	var xcpd xcParamsDecoder
	xcpd.xcpAlias = xcpAlias(*p)
	if err := json.Unmarshal(data, &xcpd); err != nil {
		return err
	}

	*p = XcParams(xcpd.xcpAlias)

	if xcpd.NumAudio != 0 && len(p.AudioIndex) > int(xcpd.NumAudio) {
		p.AudioIndex = p.AudioIndex[:xcpd.NumAudio]
	}

	return nil
}

func (p *XcParams) UnmarshalMap(m map[string]interface{}) error {
	// Pass through JSON unmarshalling for centralization of unmarshalling
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return p.UnmarshalJSON(b)
}

func (p *XcParams) Validate() error {
	// TODO: Fill this out more completely
	// For frontend visibility, if there are multiple independent config sections that
	// have errors, we should probably concatenate them into an error list

	inputErr := p.InputCfg.Validate(p.Url)
	if inputErr != nil {
		return inputErr
	}

	return nil
}

type CopyMode string

const (
	CopyModeUnknown CopyMode = ""        // Default - no copy of the input
	CopyModeNone    CopyMode = "none"    // Don't create a copy of the input
	CopyModeRaw     CopyMode = "raw"     // Create a verbatim copy of the input
	CopyModeRemuxed CopyMode = "remuxed" // Demux and remux the input
	// CopyModeRepackage can be used to repackage RTMP to MPEGTS in combination
	// with raw_ts packaging and a URL starting with RTMP (example for future use)
	CopyModeRepackage CopyMode = "repackage"
	// CopyModeRetranscode can be used to replace an elementary stream in the MPEGTS
	// such as converting jpegxs to h264, then remuxing (example for future use)
	CopyModeRetranscode CopyMode = "retranscode_stream"
	// CopyModeRawOnly is like CopyModeRaw, but also disables transcoding and production of fragmented mp4 parts
	CopyModeRawOnly CopyMode = "raw_only"
)

type InputConfig struct {
	CopyMode       CopyMode                  `json:"copy_mode"`
	CopyPackaging  transport.TsPackagingMode `json:"copy_packaging"`
	InputPackaging transport.TsPackagingMode `json:"input_packaging"` // packaging mode of the source stream
	// NOTE: Even if not bypassing libav reader, UDP will bypass the libav reader
	BypassLibavReader bool `json:"bypass_libav_reader"`
	// custom input processor configuration if enabled through CustomReadLoopEnabled or CopyMode == raw_only
	Processor InputProcessorConfig `json:"processor"`
	// if true, read net packets in separate go routine, decoupled from ffmpeg with channel
	CustomReadLoopEnabled bool `json:"custom_read_loop_enabled"`
}

func (ic *InputConfig) Validate(url string) error {
	// For backwards compatibility reasons, the zero input config is valid
	zeroInputConfig := InputConfig{}
	if *ic == zeroInputConfig {
		return nil
	}

	isRTP := strings.HasPrefix(url, "rtp://")
	isSRT := strings.HasPrefix(url, "srt://")
	isUDP := strings.HasPrefix(url, "udp://")

	useLibavReader := !ic.BypassLibavReader

	if useLibavReader && !(isRTP || isSRT || isUDP) {
		return errors.New("FFMPEG reader can only be used with RTP, SRT, or UDP URLs")
	}

	switch ic.CopyMode {
	case CopyModeUnknown:
		return errors.New("copy mode must be set to a valid value")
	case CopyModeNone, CopyModeRaw, CopyModeRawOnly, CopyModeRemuxed:
	case CopyModeRepackage, CopyModeRetranscode:
		return fmt.Errorf("copy mode not implemented: %s", ic.CopyMode)
	default:
		return fmt.Errorf("invalid copy mode: %s", ic.CopyMode)
	}

	switch ic.CopyMode {
	case CopyModeNone:
		if ic.CopyPackaging != transport.UnknownPackagingMode {
			return errors.New("copy packaging cannot be set if copy mode is 'none'")
		}
		return nil
	case CopyModeRaw, CopyModeRawOnly:
		if useLibavReader {
			return errors.New("libav reader cannot be used with raw copy mode")
		} else if ic.CopyPackaging == transport.UnknownPackagingMode {
			return errors.New("copy packaging must be set if copy mode is set")
		} else if ic.CopyPackaging == transport.RtpTs && !isRTP {
			// TODO: We should be able to handle RTP over UDP as well
			return errors.New("RTP packaging can only be used with RTP URLs")
		}
		// ATS-TS is allowed with any source: for RTP sources the RTP header is stripped and only the arrival timestamp
		// plus the TS payload are recorded.
		return nil
	case CopyModeRemuxed:
		if ic.CopyPackaging != transport.RawTs {
			return errors.New("remuxed copying only supports raw ts packaging")
		}
		return nil
	}

	return nil
}

type AVMediaType int

const (
	AVMEDIA_TYPE_UNKNOWN    = -1
	AVMEDIA_TYPE_VIDEO      = 0
	AVMEDIA_TYPE_AUDIO      = 1
	AVMEDIA_TYPE_DATA       = 2 // < Opaque data information usually continuous
	AVMEDIA_TYPE_SUBTITLE   = 3
	AVMEDIA_TYPE_ATTACHMENT = 4 // < Opaque data information usually sparse
	AVMEDIA_TYPE_NB         = 5
)

var AVMediaTypeNames = map[AVMediaType]string{
	AVMEDIA_TYPE_UNKNOWN:    "unknown",
	AVMEDIA_TYPE_VIDEO:      "video",
	AVMEDIA_TYPE_AUDIO:      "audio",
	AVMEDIA_TYPE_DATA:       "data",
	AVMEDIA_TYPE_SUBTITLE:   "subtitle",
	AVMEDIA_TYPE_ATTACHMENT: "attachment",
	AVMEDIA_TYPE_NB:         "nb",
}

type AVFieldOrder int

const (
	AV_FIELD_UNKNOWN     = 0
	AV_FIELD_PROGRESSIVE = 1
	AV_FIELD_TT          = 2 // < Top coded_first, top displayed first
	AV_FIELD_BB          = 3 // < Bottom coded first, bottom displayed first
	AV_FIELD_TB          = 4 // < Top coded first, bottom displayed first
	AV_FIELD_BT          = 5 // < Bottom coded first, top displayed first
)

var AVFieldOrderNames = map[AVFieldOrder]string{
	AV_FIELD_UNKNOWN:     "",
	AV_FIELD_PROGRESSIVE: "progressive",
	AV_FIELD_TT:          "tt",
	AV_FIELD_BB:          "bb",
	AV_FIELD_TB:          "tb",
	AV_FIELD_BT:          "bt",
}

// InputProcessorConfig specifies the configuration for the (pure go) input processor.
type InputProcessorConfig struct {
	MaxConnectAttempts int           `json:"max_connect_attempts"` // the maximum number of attempts to connect to the input stream
	ReconnectDelay     duration.Spec `json:"reconnect_delay"`      // the wait time between failed connection attempts
	// RecoverTimeout     duration.Spec // the timeout for stream recovery (across all recovery attempts)
	MaxRecoverAttempts int           `json:"max_recover_attempts"` // the number of attempts to recover a live stream after an error to read a packet
	RecoverDelay       duration.Spec `json:"recover_delay"`        // the wait time between failed recovery attempts
	MaxPacketSize      int           `json:"max_packet_size"`      // the size of the buffer for reading packets
	ChannelCap         int           `json:"channel_cap"`          // the capacity of channels used for packet forwarding
	PartDuration       duration.Spec `json:"part_duration"`        // the duration of each part that is generated from the stream data

	// ReorderBuffer configures the optional RTP packet-reordering correction applied to RtpTs-packaged sources on
	// the raw-copy-to-fabric-part path (see broadcastproto/mpegts.ReorderingConsumer). Not used for RawTs/AtsTs
	// packaging (no per-datagram sequence number to key on).
	ReorderBuffer ReorderBufferConfig `json:"reorder_buffer"`
}

// ApplyDefaults applies default values to a copy of this input processor configuration.
func (i InputProcessorConfig) ApplyDefaults() InputProcessorConfig {
	if i.MaxConnectAttempts == 0 {
		i.MaxConnectAttempts = 1000
	}
	if i.ReconnectDelay == 0 {
		i.ReconnectDelay = duration.Second
	}
	if i.MaxPacketSize == 0 {
		i.MaxPacketSize = 2048
	}
	if i.ChannelCap == 0 {
		i.ChannelCap = 10000
	}
	if i.PartDuration == 0 {
		i.PartDuration = 30 * duration.Second
	} else if i.PartDuration < duration.Second {
		i.PartDuration = duration.Second
	}
	if i.ReorderBuffer.Enabled {
		i.ReorderBuffer = i.ReorderBuffer.ApplyDefaults()
	}
	// if i.RecoverTimeout == 0 {
	// 	i.RecoverTimeout = 30 * duration.Second
	// }
	return i
}

// ReorderBufferConfig configures the optional RTP packet-reordering correction (see InputProcessorConfig.ReorderBuffer).
type ReorderBufferConfig struct {
	Enabled   bool          `json:"enabled"`    // opts into reordering correction; disabled by default
	MaxWindow int           `json:"max_window"` // max sequence-number span (packets) a gap may hold
	MaxWait   duration.Spec `json:"max_wait"`   // max wall-clock time a gap may stay open
	MaxJump   int           `json:"max_jump"`   // sequence-number discontinuity that forces a resync
}

// ApplyDefaults applies default values to a copy of this reorder-buffer configuration, mirroring rtp.NewReorderBuffer's
// own fallback for a non-positive maxWindow/maxWait/maxJump. Calling this explicitly - rather than passing zero values
// through and relying on that fallback - keeps the configuration actually used visible to the caller (e.g. for logging)
// instead of implicit in common-go.
func (r ReorderBufferConfig) ApplyDefaults() ReorderBufferConfig {
	if r.MaxWindow <= 0 {
		r.MaxWindow = rtp.DefaultReorderMaxWindow
	}
	if r.MaxWait <= 0 {
		r.MaxWait = duration.Spec(rtp.DefaultReorderMaxWait)
	}
	if r.MaxJump <= r.MaxWindow {
		r.MaxJump = 4 * r.MaxWindow
	}
	return r
}
