/*
 * avpipe_xc.h
 */

#ifndef AVPIPE_XC_H
#define AVPIPE_XC_H
#pragma once

#include <libavcodec/avcodec.h>
#include <libavformat/avformat.h>
#include <libavfilter/buffersink.h>
#include <libavfilter/buffersrc.h>
#include <libswresample/swresample.h>
#include <libavutil/audio_fifo.h>
#include <libavutil/opt.h>

#include <pthread.h>
#include <stdint.h>
#include "elv_channel.h"

#define MAX_STREAMS	        64
#define MAX_MUX_IN_STREAM   (4*4096)        // Up to 4*4096 ABR segments

#define AVIO_OUT_BUF_SIZE   (1*1024*1024)   // avio output buffer size
#define AVIO_IN_BUF_SIZE    (1*1024*1024)   // avio input buffer size
#define MAX_URL_SIZE        1024            // Maximum URL size
#define MAX_VIDEO_REFS      16 // x264 X264_REF_MAX and x265 MAX_NUM_REF; both clamp above it

//#define DEBUG_UDP_PACKET  // Uncomment for development, debugging and testing

/*
 * Adding/deleting an error code needs adding/deleting corresponding GO
 * error in avpipe_errors.go
 */
typedef enum avpipe_error_t {
    eav_success                 = 0,    // No error
    eav_filter_string_init      = 1,    // Error in initializing filter string
    eav_mem_alloc               = 2,    // Error in allocating memory or an ffmpeg context
    eav_filter_init             = 3,    // Error in initializing filter
    eav_num_streams             = 4,    // Bad number of audio/video inputs
    eav_write_header            = 5,    // Error in writing headers
    eav_timebase                = 6,    // Timebase mismatch
    eav_seek                    = 7,    // Error in seeking input
    eav_cancelled               = 8,    // The transcoding cancelled
    eav_open_input              = 9,    // Error in opening input stream
    eav_stream_info             = 10,   // Error in obtaining stream info
    eav_codec_context           = 11,   // Error in allocating decoder/encoder context
    eav_codec_param             = 12,   // Bad codec parameter
    eav_open_codec              = 13,   // Error in opening decoder/encoder
    eav_param                   = 14,   // Bad avpipe parameter
    eav_stream_index            = 15,   // Bad stream index in input/output packet
    eav_read_input              = 16,   // Error in reading input frames
    eav_send_packet             = 17,   // Error in sending packet to the decoder
    eav_receive_frame           = 18,   // Error in receiving frame from decoder or audio fifo
    eav_receive_filter_frame    = 19,   // Error in receiving frame from filter buffer sink
    eav_receive_packet          = 20,   // Error in receiving packet from encoder
    eav_write_frame             = 21,   // Error in writing frame to output stream or audio fifo
    eav_audio_sample            = 22,   // Error in converting audio samples
    eav_xc_table                = 23,   // Error in trancoding table
    eav_pts_wrapped             = 24,   // PTS wrapped error
    eav_io_timeout              = 25,   // IO timeout
    eav_bad_handle              = 26,   // Bad handle
    eav_overlay                 = 27    // Overlay event source failed or a slot update was rejected
} avpipe_error_t;

typedef enum avpipe_buftype_t {
    avpipe_input_stream = 0,
    avpipe_manifest = 1,                // dash.mpd
    avpipe_video_init_stream = 2,       // video init_stream
    avpipe_audio_init_stream = 3,       // audio init_stream
    avpipe_video_segment = 4,           // video ABR segment
    avpipe_audio_segment = 5,           // audio ABR segment
    avpipe_master_m3u = 6,              // hls master m3u
    avpipe_video_m3u = 7,               // video m3u
    avpipe_audio_m3u = 8,               // audio m3u
    avpipe_aes_128_key = 9,             // AES key
    avpipe_mp4_stream = 10,             // mp4 stream
    avpipe_fmp4_stream = 11,            // fragmented mp4 stream
    avpipe_mp4_segment = 12,            // segmented mp4 stream
    avpipe_video_fmp4_segment = 13,     // segmented fmp4 video stream
    avpipe_audio_fmp4_segment = 14,     // segmented fmp4 audio stream
    avpipe_mux_segment = 15,            // Muxed audio/video segment
    avpipe_image = 16,                  // extracted images
    avpipe_mpegts_segment = 17          // MPEGTS (muxed audio and video)
} avpipe_buftype_t;

#define BYTES_READ_REPORT               (10*1024*1024)
#define VIDEO_BYTES_WRITE_REPORT        (1024*1024)
#define AUDIO_BYTES_WRITE_REPORT        (64*1024)

typedef enum avp_stat_t {
    in_stat_bytes_read = 1,                 // # of bytes read from input stream
    in_stat_audio_frame_read = 2,           // # of audio frames read from the input stream
    in_stat_video_frame_read = 3,           // # of video frames read from the input stream
    in_stat_decoding_audio_start_pts = 4,   // PTS of first audio packet went to the decoder
    in_stat_decoding_video_start_pts = 5,   // PTS of first video packet went to the decoder
    out_stat_bytes_written = 6,             // # of bytes written to the output stream
    out_stat_frame_written = 7,             // # of frames written to the output stream
    in_stat_first_keyframe_pts = 8,         // First keyframe in the input stream
    out_stat_encoding_end_pts = 9,          // The last PTS encoded. This stat is recorded when a file is closed
    out_stat_start_file = 10,               // Sent when a new file is opened and reports the segment index
    out_stat_end_file = 11,                 // Sent when a file is closed and reports the segment index
    in_stat_data_scte35 = 12,               // SCTE data arrived
    in_stat_mpegts = 13,                    // MPEGTS input stats (including RTP if applicable)
                                            // 14 and 15 are raised on the Go side only (AV_IN_STAT_MPEGTS_*)
    in_stat_data_anc = 16                   // SMPTE ST 2038 ancillary data PES packet arrived (anc_packet_t)
} avp_stat_t;

/* One SMPTE ST 2038 PES packet, the argument of in_stat_data_anc: the ancillary data packets of one video frame,
 * bit-packed as the standard lays them out. Not parsed here. The data is the demuxer's and is valid for the
 * duration of the stat call only. pts and dts are in the data stream's time base. */
typedef struct anc_packet_t {
    int64_t         pts;
    int64_t         dts;
    int             time_base_num;
    int             time_base_den;
    const uint8_t   *data;
    int             size;
} anc_packet_t;

typedef enum avp_live_proto_t {
    avp_proto_none   = 0,
    avp_proto_mpegts = 1,
    avp_proto_rtmp   = 2,
    avp_proto_srt    = 3,
    avp_proto_rtp    = 4
} avp_live_proto_t;

typedef enum avp_container_t {
    avp_container_none   = 0,
    avp_container_mpegts = 1, // MPEGTS container - can be encapsulated in MPEGTS, SRT, RTP
    avp_container_flv    = 2  // FLV container - can be encapsluated in RTMP
} avp_container_t;

struct coderctx_t;

#define MAX_UDP_PKT_LEN         2048            /* Max UDP length */
#define UDP_PIPE_TIMEOUT        5               /* sec */
#define UDP_PIPE_BUFSIZE        (128*1024*1024) /* 128MB recv buf size */
#define MAX_UDP_CHANNEL         100000          /* Max # of entries in UDP channel */

typedef struct udp_packet_t {
    char buf[MAX_UDP_PKT_LEN];
    int len;
    int pkt_num;
} udp_packet_t;

typedef struct mux_input_ctx_t {
    int     n_parts;                    /* Number of input parts */
    int     index;                      /* Index of current input part that should be processed */
    char    **parts;                    /* All the input parts */
    int     header_size;
} mux_input_ctx_t;

/*
io_mux_ctx_t is used for handling input streams for muxing. It assumes that all input streams, as
ordered by the muxing spec, have the ordering video -> audio(s) -> caption(s). It stores an input
context for each of the input streams, as well as the number of each.
*/
typedef struct io_mux_ctx_t {
    char            *out_filename;              /* Output filename/url for this muxing */
    char            *mux_type;                  /* "mux-mez" or "mux-abr" */
    mux_input_ctx_t video;
    int64_t         last_video_pts;
    int             audio_count;
    mux_input_ctx_t audios[MAX_STREAMS];
    int64_t         last_audio_pts;
    int             caption_count;
    mux_input_ctx_t captions[MAX_STREAMS];
} io_mux_ctx_t;

typedef struct xcparams_t xcparams_t;

/*
 * Overlay: a graphic burned into the output video, driven by timed events. The layout is a list of slots; each
 * event is the complete state of every slot from its pts on. See avpipe_overlay.c.
 */
typedef enum ov_slot_type {
    ov_slot_text  = 0,
    ov_slot_clock = 1,
    ov_slot_image = 2
} ov_slot_type;

typedef enum ov_align {
    ov_align_left   = 0,
    ov_align_center = 1,
    ov_align_right  = 2
} ov_align;

typedef enum ov_clock_format {
    ov_clock_mmss  = 0,         // 02:05
    ov_clock_hmmss = 1,         // 1:02:05
    ov_clock_game  = 2,         // 2:05 above a minute, 59.9 below: a venue game clock
    ov_clock_shot  = 3          // 23 above five seconds, 4.7 below: a shot clock
} ov_clock_format;

typedef enum ov_timeout {
    ov_timeout_fail = 0,        // The job fails with eav_overlay when a frame's event is not there within wait_ms
    ov_timeout_hold = 1         // The previous event stays in effect
} ov_timeout;

/*
 * An image slot is placed in the output frame. size by h is the largest width and height it may take; its rect is
 * that box, or with an aspect the largest rect of that aspect inside the box (h 0 is the frame's height). A text or
 * clock slot is placed in the output frame, or with in_slot inside that image slot's rect: x, y and size are then
 * fractions of the rect.
 */
typedef struct ov_slot_t {
    ov_slot_type type;
    float       x;              // Anchor as a fraction of the output width, or of in_slot's rect (the edge depends on align)
    float       y;              // Top edge as a fraction of the output height, or of in_slot's rect
    float       size;           // text/clock: font size as a fraction of the output height, or of in_slot's rect; image: width fraction
    float       h;              // image: height as a fraction of the output height; with an aspect, 0 is the whole height
    float       aspect;         // image: width over height of the rect, 0 makes the size by h box the rect
    int         in_slot;        // text/clock: index of the image slot it is placed in, OV_SLOT_NONE for the frame
    ov_align    align;          // The edge x anchors: of the drawn text, or of the image slot's rect and the image in it
    char        *font_file;     // text/clock
    char        *color;         // text/clock, ffmpeg colour syntax
    ov_clock_format clock_format;
    int         default_image;  // image: library index shown when an event names none, -1 for none
    int         fade_ms;        // image: every change of the slot cross-fades over this time, 0 switches at once
} ov_slot_t;

typedef struct ov_image_t {
    uint8_t     *png;
    int         png_len;
} ov_image_t;

/* A clock slot's value: ms at the event's pts, then advancing with media time while running */
typedef struct ov_clock_t {
    int         set;            // 0 = no value (blank)
    int64_t     ms;
    int         running;
    int         up;             // Counts up; the default counts down and stops at 0
} ov_clock_t;

/* One overlay event: the complete state of every slot from pts on. The source fills one through the
 * overlay_event_set_* builders. */
typedef struct ov_event_t {
    int64_t     seq;            // The source's sequence number for this kind; unchanged means nothing to apply
    int64_t     pts;            // In 1/timescale units on the input's own timeline
    int         hidden;         // Hide the whole overlay
    char        **text;         // [nslots] value per text slot, NULL for no value or a non-text slot
    ov_clock_t  *clock;         // [nslots] value per clock slot
    int         *image;         // [nslots] library index per image slot, -1 hidden, -2 the slot's default
} ov_event_t;

#define OV_SLOT_NONE        (-1)
#define OV_IMAGE_HIDDEN     (-1)
#define OV_IMAGE_DEFAULT    (-2)

typedef struct ov_params_t {
    int64_t     timescale;
    int         nslots;
    int         nimages;
    ov_slot_t   *slots;
    ov_image_t  *images;        // The library, PNG bytes; grows when the source brings images by hash
    int64_t     wait_ms;        // How long a frame waits for its event before on_timeout applies
    ov_timeout  on_timeout;
} ov_params_t;

/*
 * The job's event source, on the Go side: asks for the event of kind in effect at pts (in the consumer's own
 * timescale). have_seq is the seq the consumer holds, -1 for none; out is the consumer's event struct, which the
 * source fills when it returns EV_AT_NEW. Never blocks: EV_AT_NOT_YET says ask again. The consumer waits in
 * short slices, checking the cancel flag, up to its wait budget.
 */
#define EV_AT_UNCHANGED     0   // The same seq is still in effect, out untouched
#define EV_AT_NEW           1   // A new event, out filled
#define EV_AT_NOT_YET       2   // Not sealed or not fetched yet
#define EV_AT_ENDED         3   // No event of this kind will apply at or after pts: keep what is in effect
#define EV_AT_CANCELLED     (-2)
#define EV_AT_FAILED        (-1)

#define EV_KIND_OVERLAY     "overlay"

typedef int
(*ev_at_f)(
    uintptr_t source,
    xcparams_t *params,
    const char *kind,
    int64_t pts,
    int64_t have_seq,
    void *out);

/* Per-transcode overlay state, owned by the decoder context. All timing is in the overlay's own timescale: a
 * frame's pts is floored into it once per frame (frame_ts), events are compared and transitions timed in it, so
 * the result does not depend on the input or encoder time base. */
typedef struct ov_state_t {
    int         nslots;
    AVRational  tb;             // Input video stream time base, the base frame->pts arrives in
    int64_t     frame_ts;       // The current frame's pts in the overlay timescale
    ov_event_t  *cur;           // The event in effect, NULL before the first
    ov_event_t  *prev;          // The event before it, for transitions; NULL when this job never saw one
    ov_event_t  *next;          // The buffer the source fills on the next ask
    int         asks;           // Source calls made
    int         waits;          // Frames that waited for their event
    int64_t     wait_start_us;  // When the current frame started waiting, 0 when not waiting
    int         ended;          // The source said no more events: cur stays and it is not asked again
    int         holding;        // ov_timeout_hold ran out once: frames no longer wait, they ask and move on
    struct AVFilterContext **text_ctx;  // [nslots] drawtext filter of each text/clock slot, NULL otherwise
    char        **text_sent;    // [nslots] text last sent to each drawtext
    int         commands;       // send_command calls made
    int         bound;          // overlay_bind() succeeded: the filter graph is configured and can be drained

    /* Image slots are drawn into one straight-alpha RGBA canvas, the bounding box of their rects, converted to the
     * encoder's pixel format with alpha and fed to an overlay filter. Images are decoded when a slot first shows
     * them and kept only scaled to that slot, since the library can grow while the job runs. */
    int         *slot_rect;     // [nslots*4] x, y, w, h of each image slot at output size
    int         canvas_x, canvas_y, canvas_w, canvas_h;  // w == 0 when there are no image slots
    enum AVPixelFormat canvas_fmt;  // What the filter takes: yuva* matching the encoder, or RGBA under format=auto
    AVFrame     **slot_scaled;  // [nslots] the image each slot shows, scaled to fit its rect
    int         *slot_scaled_for;   // [nslots] library index slot_scaled holds, -1 for none
    struct AVFilterContext *canvas_src;
    int         *canvas_row;    // [nslots] library index drawn in each image slot, OV_IMAGE_HIDDEN for none
    AVFrame     *canvas_rgba;   // The drawing surface
    AVFrame     *canvas;        // What is pushed: canvas_rgba converted to canvas_fmt. Replaced, never edited in
                                // place: the filter may still hold references
    struct SwsContext *canvas_sws;
    int         canvas_stale;   // The row changed since the canvas was drawn

    /* A slot with fade_ms cross-fades from the image it showed to the new one, timed from the event's pts so
     * every job computes the same alpha for the same frame */
    int64_t     *fade_ts;       // [nslots] fade_ms in the overlay timescale, 0 for none
    int         *fade_from;     // [nslots] library index faded out (OV_IMAGE_HIDDEN from nothing), OV_FADE_NONE idle
    int64_t     *fade_start;    // [nslots] pts of the event that started the fade
    AVFrame     **fade_scaled;  // [nslots] the image fading out, scaled; cached like slot_scaled
    int         *fade_scaled_for;
} ov_state_t;

#define OV_FADE_NONE        (-100)

typedef struct ioctx_t {
    /* Application specific IO context */
    void                *opaque;
    struct coderctx_t   *encoder_ctx;   /* Needed to get access for stats */
    elv_channel_t       *udp_channel;   /* This is set if input is a UDP url */
    udp_packet_t        *cur_packet;    /* Current UDP packet not consumed fully */
    int                 is_udp_started; /* Is the first UDP read started? */
    int                 cur_pread;      /* Current packet read */
    pthread_t           utid;           /* UDP thread id */

    /* Input filename or url */
    char                *url;
    char                *alt_url;   /* Alternate URL for ffmpeg (e.g. rtp:// rewritten as udp://) */

    avpipe_buftype_t    type;
    unsigned char*      buf;
    int                 bufsz;		/* Buffer size for IO */

    /* Size of input, should be set in in_handler-> avpipe_opener_f() */
    int64_t sz;

    /* Read/write counters, used by input/output handlers */
    int64_t read_bytes;
    int64_t read_pos;
    int64_t read_reported;
    int64_t written_bytes;
    int64_t write_pos;
    int64_t write_reported;
    int64_t frames_written;         /* Frames written in current segment */
    int64_t total_frames_written;   /* Total frames written */
    int64_t last_pts;               /* pts of the last frame handed to the muxer, in last_time_base */
    AVRational last_time_base;
    int64_t audio_frames_read;      /* Total audio frames read from input */
    int64_t video_frames_read;      /* Total video frames read from input */

    /* Audio/video decoding start pts for stat reporting */
    int64_t decoding_start_pts;
    int64_t first_key_frame_pts;

    /* Output handlers specific data */
    int64_t pts;                /* An image: the frame's pts. A segment: the pts of its first frame as handed to
                                 * the muxer, in the output stream's time base; AV_NOPTS_VALUE for a segment
                                 * opened while no frame is being written (the first one of a segment muxer).
                                 * It is what the output opener is given. */
    int     stream_index;       /* usually (but not always) video=0 and audio=1 */
    int     seg_index;          /* segment index if this ioctx is a segment */

    uint8_t *data;  /* Data stream buffer (e.g. SCTE-35) */
    anc_packet_t anc;   /* The ST 2038 packet being reported by in_stat_data_anc */

    io_mux_ctx_t    *in_mux_ctx;   /* Input muxer context */
    int             in_mux_index;

    /* Pointer to input context of a transcoding session.
     * A transcoding session has one input (i.e one mp4 file) and
     * multiple output (i.e multiple segment files, dash and init_stream files).
     */
    struct ioctx_t  *inctx;

    xcparams_t      *params;

    volatile int    closed; /* If it is set that means inctx is closed */
} ioctx_t;

typedef struct h264_level_descriptor {
    const char *name;
    uint8_t     level_idc;
    uint8_t     constraint_set3_flag;
    uint32_t    max_mbps;
    uint32_t    max_fs;
    uint32_t    max_dpb_mbs;
    uint32_t    max_br;
    uint32_t    max_cpb;
    uint16_t    max_v_mv_r;
    uint8_t     min_cr;
    uint8_t     max_mvs_per_2mb;
} h264_level_descriptor;

typedef int
(*avpipe_opener_f)(
    const char *url,
    ioctx_t *ioctx);

typedef int
(*avpipe_closer_f)(
    ioctx_t *ioctx);

typedef int
(*avpipe_reader_f)(
    void *opaque,
    uint8_t *buf,
    int buf_size);

typedef int
(*avpipe_writer_f)(
    void *opaque,
    const uint8_t *buf,
    int buf_size);

typedef int64_t
(*avpipe_seeker_f)(
    void *opaque,
    int64_t offset,
    int whence);

typedef int
(*avpipe_stater_f)(
    void *opaque,
    int stream_index,           /* The stream_index is not valid for input stat in_stat_bytes_read. */
    avp_stat_t stat_type);

typedef struct avpipe_io_handler_t {
    avpipe_opener_f avpipe_opener;
    avpipe_closer_f avpipe_closer;
    avpipe_reader_f avpipe_reader;
    avpipe_writer_f avpipe_writer;
    avpipe_seeker_f avpipe_seeker;
    avpipe_stater_f avpipe_stater;
} avpipe_io_handler_t;

#define MAX_AVFILENAME_LEN  128

/*
 * PTS/DTS unwrapper state for one input stream
 *
 * MPEGTS timestamps wrap every 2^33/90000 ~= 26.5 hours
 * Unwrapping converts timestamps to monotonic int64. PTS and DTS are unwrapped independently.
 */
typedef struct pts_unwrapper_t {
    const char *url;            /* input url */
    int         stream_index;   /* input stream index */
    int64_t     wrap_modulus;   /* 2^pts_wrap_bits, or 0 to disable unwrapping */
    int         has_last;       /* set once the first timestamp is seen */
    int64_t     last;           /* last raw (wrapped) input timestamp */
    int64_t     offset;         /* accumulated wrap offset (added to raw timestamps) */
    char        kind;           /* 'P' (PTS) or 'T' (DTS) */
} pts_unwrapper_t;

/*
 * Decoder/encoder context, keeps both video and audio stream ffmpeg contexts
 *
 * This structure supports:
 *   - one video stream (at most) - video_stream_index
 *   - one or more audio streams - audio_stream_index[]
 *   - one SCTE-35 data stream    - data_scte35_stream_index
 *   - one ST 2038 ANC data stream - data_anc_stream_index
 *   - one arbitrary data stream  - data_stream_index (not used currently)
 *
 * The caller specifies which source media audio streams to encode, using xc_params->audio_index, eg.
 *   - audio_index[0] = 1;
 *   - audio_index[1] = 3;
 *   - audio_index[2] = 4;
 *   (and xc->params->n_audio is 3)
 *
 * Audio stream index mapping is stored as follows:
 *
 * - decoder
 *   - the audio_stream_index array stores the selected stream index values the same way as xc_params
 *     - audio_stream_index[0] = 1;
 *     - audio_stream_index[1] = 3;
 *     - audio_stream_index[2] = 4;
 *     (and the number of streams is stored in 'n_audio')
 *
 * - encoder
 *   - if the encoding operation is audio join, merge or pan (which effectively takes multiple input steams and makes one output stream)
 *      - audio_stream_index[0] = 0; (output stream index is considered 0 and nb_audio_output is 1)
 *   - otherwise it uses a strange convention (needs fixed - this is impossible to traverse)
 *      - audio_stream_index[0] unset
 *      - audio_stream_index[1] = 1
 *      - audio_stream_index[2] unset
 *      - audio_stream_index[3] = 3
 *      - audio_stream_index[4] = 4
 *
 * The video format context is stored in 'format_context'
 * Audio format contexts for each audio output is stored in 'format_context2[]'
 *   - this array is contiguous and has 'n_audio' elements eg. for the xc_params above
 *     - format_context2[0] is the context for audio stream index 1
 *     - format_context2[1] is the context for audio stream index 3
 *     - format_context2[2] is the context for audio stream index 4
 *
 * Codec contexts (AVCodecContext) are stored in 'codec_context[]' as follows:
 *
 * - decoder
 *   - the codec_context array is indexed using the source media stream index values, eg. for the xc_params above
 *     - codec_context[0]  video  (if the source has video on stream_index 0, for example)
 *     - codec_context[1]  audio stream index 1
 *     - codec_context[2]  audio stream index 2 (not selected, per xc_params->audio_index)
 *     - codec_context[3]  audio stream index 3
 *     - codec_context[4]  audio stream index 4
 *
 * - encoder
 *   - if the encoding operation is audio join, merge or pan
 *     - codec_context[0]  is the codec context for the one output audio stream
 *   - otherwise the array is indexed the same way as the encoder 'audio_stream_index' array, eg.
 *      - codec_context[0] codec context for the video stream
 *      - codec_context[1] codec context for audio stream index 1
 *      - codec_context[2] unset
 *      - codec_context[3] codec context for audio stream index 3
 *      - codec_context[4] codec context for audio stream index 4
 */
typedef struct coderctx_t {
    AVFormatContext     *format_context;                                /* Input format context or video output format context */
    AVFormatContext     *format_context2[MAX_STREAMS];                  /* Audio output format context, indexed by audio index */
    char                filename2[MAX_STREAMS][MAX_AVFILENAME_LEN];     /* Audio filename formats */
    int                 n_audio_output;                                 /* Number of audio output streams, it is set for encoder */

    const AVCodec       *codec[MAX_STREAMS];
    AVStream            *stream[MAX_STREAMS];
    AVCodecParameters   *codec_parameters[MAX_STREAMS];
    AVCodecContext      *codec_context[MAX_STREAMS];    /* Audio/video AVCodecContext, indexed by stream_index */
    SwrContext          *resampler_context;             /* resample context for audio */
    AVAudioFifo         *fifo;                          /* audio sampling fifo */

    avpipe_io_handler_t *in_handlers;
    avpipe_io_handler_t *out_handlers;
    ioctx_t             *inctx;                         /* Input context needed for stat callbacks */

    int video_stream_index;
    int audio_stream_index[MAX_STREAMS];                /* Audio input stream indexes */
    int n_audio;                                        /* Number of audio streams that will be decoded */

    int data_scte35_stream_index;                       /* Index of SCTE-35 data stream */
    int data_anc_stream_index;                          /* Index of the SMPTE ST 2038 ancillary data stream */
    int data_stream_index;                              /* Index of an unrecognized data stream */

    pts_unwrapper_t pts_unwrapper[MAX_STREAMS];         /* PTS unwrap state (per stream)*/
    pts_unwrapper_t dts_unwrapper[MAX_STREAMS];         /* DTS unwrap state (per stream)*/
    int64_t video_last_dts;
    int64_t audio_last_dts[MAX_STREAMS];
    int64_t last_key_frame;                             /* pts of last key frame */
    int64_t forced_keyint_countdown;                    /* frames until next forced key frame */
    int64_t video_last_pts_read;                        /* Video input last pts read */
    int64_t audio_last_pts_read[MAX_STREAMS];           /* Audio input last pts read */
    int64_t video_last_pts_sent_encode;                 /* Video last pts to encode if tx_type & tx_video */
    int64_t audio_last_pts_sent_encode[MAX_STREAMS];    /* Audio last pts to encode if tx_type & tx_audio */
    int64_t video_last_pts_encoded;                     /* Video last input pts encoded if tx_type & tx_video */
    int64_t audio_last_pts_encoded[MAX_STREAMS];        /* Audio last input pts encoded if tx_type & tx_audio */

    int64_t audio_output_pts;                           /* Used to set PTS directly when using audio FIFO */

    /* Video color metadata reconciled values - used for fixing frame color metadata */
    enum AVColorPrimaries              video_color_primaries;
    enum AVColorTransferCharacteristic video_color_trc;
    enum AVColorSpace                  video_colorspace;
    enum AVColorRange                  video_color_range;

    /* Video filter */
    AVFilterContext *video_buffersink_ctx;
    AVFilterContext *video_buffersrc_ctx;
    AVFilterGraph   *video_filter_graph;
    AVFilterContext *video_crop_ctx;            /* Crop filter context for send_command */
    uint32_t         vertical_data_last;         /* Last crop value read from a streaming source */
    int              vertical_data_has_last;
    int              vertical_data_eof;
    int              vertical_data_read;         /* Records consumed from the streaming source */
    int              vertical_data_failed;       /* Streaming source failed: latched, the reader is not called again */
    ov_state_t      *overlay;                   /* Overlay state, NULL when params->overlay is NULL */

    /* Audio filter */
    AVFilterContext *audio_buffersink_ctx[MAX_STREAMS];
    AVFilterContext *audio_buffersrc_ctx[MAX_STREAMS];
    AVFilterGraph   *audio_filter_graph[MAX_STREAMS];
    int     n_audio_filters;                            /* Number of initialized audio filters */

    int64_t video_frames_written;                       /* Total video frames written so far */
    int64_t audio_frames_written[MAX_STREAMS];          /* Total audio frames written so far */
    int64_t video_pts;                                  /* Video decoder/encoder pts */
    int64_t audio_pts[MAX_STREAMS];                     /* Audio decoder/encoder pts for each track/stream */
    int64_t video_input_start_pts;                      /* In case video input stream starts at PTS > 0 */
    int     video_input_start_pts_notified;             /* Will be set as soon as out_stat_decoding_video_start_pts is fired */
    int64_t audio_input_start_pts[MAX_STREAMS];         /* In case audio input stream starts at PTS > 0 */
    int     audio_input_start_pts_notified;             /* Will be set as soon as out_stat_decoding_audio_start_pts is fired */
    int64_t first_decoding_video_pts;                   /* PTS of first video frame read from the decoder */
    int64_t first_decoding_audio_pts[MAX_STREAMS];      /* PTS of first audio frame read from the decoder */
    int64_t first_encoding_video_pts;                   /* PTS of first video frame sent to the encoder */
    int64_t first_encoding_audio_pts[MAX_STREAMS];      /* PTS of first audio frame sent to the encoder */
    int64_t first_read_packet_pts[MAX_STREAMS];         /* PTS of first packet read - which might not be decodable */

    int64_t video_encoder_prev_pts;     /* Previous pts for video output (encoder) */
    int64_t audio_encoder_prev_pts[MAX_STREAMS]; /* Previous pts for audio output (encoder), per stream - diagnostic only */
    int64_t video_duration;             /* Duration/pts of original frame */
    int64_t audio_duration;             /* Audio duration/pts of original frame when tx_type == tx_all */
    int64_t first_key_frame_pts;        /* First video key frame pts, used to synchronize audio and video in UDP live streams */
    int     pts_residue;                /* Residue of pts lost in output */

    avp_live_proto_t live_proto;        /* Live source protocol: MPEGTS, RTMP, SRT, RTP */
    avp_container_t  live_container;    /* Supported live source containers MPEGTS and FLV */

    int     is_av_synced;               /* will be set to 1 if audio and video are synced */
    int     frame_duration;             /* Will be > 0 if parameter set_equal_fduration is set and doing mez making */
    int     calculated_frame_duration;  /* Approximate/real frame duration of video stream, will be used to fill video frames */

    volatile int    cancelled;
    volatile int    stopped;
} coderctx_t;

typedef enum crypt_scheme_t {
    crypt_none,
    crypt_aes128,
    crypt_cenc,
    crypt_cbc1,
    crypt_cens,
    crypt_cbcs
} crypt_scheme_t;

typedef enum xc_type_t {
    xc_none                 = 0,
    xc_video                = 1,
    xc_audio                = 2,
    xc_all                  = 3,    // xc_video | xc_audio
    xc_audio_merge          = 6,    // 0x04 | xc_audio
    xc_audio_join           = 10,   // 0x08 | xc_audio
    xc_audio_pan            = 18,   // 0x10 | xc_audio
    xc_mux                  = 32,
    xc_extract_images       = 65,   // 0x40 | xc_video
    xc_extract_all_images   = 129,  // 0x80 | xc_video
    xc_probe                = 256
} xc_type_t;

/* handled image types in get_overlay_filter_string*/
typedef enum image_type {
    unknown_image,
    png_image,
    jpg_image,
    gif_image
} image_type;

// deinterlacing filter types
typedef enum dif_type {
    dif_none        = 0, // No deinterlacing
    dif_bwdif       = 1, // Use filter bwdif mode 'send_field' (two frames per input frame)
    dif_bwdif_frame = 2  // Use filter bwdif mode 'send_frame' (one frame per input frame)
} dif_type;

// vertical data types
typedef enum vertical_type {
    vertical_none   = 0, // No vertical crop
    vertical_32bpf  = 1  // 32 bits per frame (uint32 LE per frame)
} vertical_type;


/* Returns 1 with the next value, 0 at EOF, or a negative value on error. */
typedef int
(*vertical_data_reader_f)(
    uintptr_t handle,
    uint32_t *value);

// Upper bound on a vertical_data buffer (4 bytes/frame => ~33M frames, ~155h at 60fps).
// Sanity check for oversized/garbage vertical-data size
#define MAX_VERTICAL_DATA_LEN   (128 * 1024 * 1024)

// Video layout. Values align with ISO/IEC 23001-8 (CICP)
typedef enum video_layout_t {
    video_layout_mono = 0, // Monoscopic
    video_layout_sbs  = 3, // Stereoscopic side-by-side
    video_layout_tb   = 4, // Stereoscopic top-bottom
    video_layout_mvhevc = 10 // Multi-layer HEVC (MV-HEVC)
} video_layout_t;

#define DRAW_TEXT_SHADOW_OFFSET     0.075
#define MAX_EXTRACT_IMAGES_SZ       100

// Notes:
//   * rc_max_rate and rc_buffer_size must be set together or not at all; they correspond to ffmpeg's bufsize and maxrate
//   * setting video_bitrate clobbers rc_max_rate and rc_buffer_size
//   * video that must play against an existing init segment (moov) has to reproduce its SPS/PPS, so ecodec,
//     enc_width, enc_height, bitdepth, profile, level and video_refs must match the stream it describes; B-frames
//     follow the format (off for fmp4-segment, fmp4, dash and hls). Probe reports profile, level and refs in the
//     units these fields take.
typedef struct xcparams_t {
    char    *url;                   // URL of the input for transcoding
    int     bypass_transcoding;     // if 0 means do transcoding, otherwise bypass transcoding (only copy)
    char    *format;                // Output format [Required, Values: dash, hls, mp4, fmp4]
    int64_t start_time_ts;          // Transcode the source starting from this time
    int64_t start_pts;              // Starting PTS for output
    int64_t duration_ts;            // Transcode time period [-1 for entire source length from start_time_ts]
    char    *start_segment_str;     // Specify index of the first segment  TODO: change type to int
    int     video_bitrate;
    int     audio_bitrate;
    int     sample_rate;            // Audio sampling rate
    int     channel_layout;         // Audio channel layout for output
    char    *crf_str;
    char    *preset;                // Sets encoding speed to compression ratio
    int     rc_max_rate;            // Maximum encoding bit rate, used in conjuction with rc_buffer_size [Default: 0]
    int     rc_buffer_size;         // Determines the interval used to limit bit rate [Default: 0]
    int64_t audio_seg_duration_ts;  // In ts units. It is used for transcoding and producing audio ABR/mez segments
    int64_t video_seg_duration_ts;  // In ts units. It is used for transcoding and producing video ABR/mez segments 
    char    *seg_duration;          // In sec units. It is used for transcoding and producing mp4 segments
    int     seg_duration_fr;
    int     start_fragment_index;
    int     force_keyint;           // Force a key (IDR) frame at this interval
    int     force_equal_fduration;  // Force all frames to have equal frame duration 
    char    *ecodec;                // Video encoder
    char    *ecodec2;               // Audio encoder when xc_type & xc_audio
    char    *dcodec;                // Video decoder
    char    *dcodec2;               // Audio decoder when xc_type & xc_audio
    int     gpu_index;              // GPU index for transcoding, must be >= 0
    int     enc_height;
    int     enc_width;
    char    *crypt_iv;              // 16-byte AES IV in hex [Optional, Default: Generated]
    char    *crypt_key;             // 16-byte AES key in hex [Optional, Default: Generated]
    char    *crypt_kid;             // 16-byte UUID in hex [Optional, required for CENC]
    char    *crypt_key_url;         // Specify a key URL in the manifest [Optional, Default: key.bin]
    int     skip_decoding;          // If set, then skip the packets until start_time_ts without decoding

    crypt_scheme_t  crypt_scheme;   // Content protection / DRM / encryption [Optional, Default: crypt_none]
    xc_type_t       xc_type;        // Default: 0 means transcode 'everything'
    int             copy_mpegts;    // Create a copy of the input stream (only MPEGTS and SRT)
    int             anc_stream_id;  // Stream id (TS PID) of the SMPTE ST 2038 data stream when the PMT does not
                                    // mark it (vendor descriptors instead of the VANC registration); 0 = by codec
    int         use_preprocessed_input;     // Use custom UDP handler
    int         seekable;                   // Default: 0 means not seekable. A non seekable stream with moov box in
                                            //          the end causes a lot of reads up to moov atom.
    int         listen;                     // Default is 1, listen mode for RTMP
    char        *watermark_text;            // Default: NULL or empty text means no watermark
    char        *watermark_xloc;            // Default 0
    char        *watermark_yloc;            // Default 0
    float       watermark_relative_sz;      // Default 0
    char        *watermark_font_color;      // Default: white. Must be non-empty when watermark_text is set
    int         watermark_shadow;           // Default: 0 (no shadow)
    char        *overlay_filename;          // Overlay file name
    char        *watermark_overlay;         // Overlay image buffer, default is NULL
    image_type  watermark_overlay_type;     // Overlay image type, default is png
    int         watermark_overlay_len;      // Length of watermark_overlay if there is any
    char        *watermark_shadow_color;    // Watermark shadow color
    char        *watermark_timecode;        // Watermark timecode string (i.e 00\:00\:00\:00)
    float       watermark_timecode_rate;    // Watermark timecode frame rate

    int         audio_index[MAX_STREAMS]; // Audio index(s) for mez making, may need to become an array of indexes
    int         n_audio;                    // Number of entries in audio_index
    int         sync_audio_to_stream_id;    // mpegts only, default is 0
    int         bitdepth;                   // Can be 8, 10, 12
    int         preserve_dolby_vision;      // Preserve Dolby Vision RPU metadata while transcoding
    char        *max_cll;                   // Maximum Content Light Level (HDR only)
    char        *master_display;            // Master display (HDR only)
    int         video_layout;               // Video layout (eg. stereoscopic SBS)
    int         stream_id;                  // Stream id to trasncode, should be >= 0
    char        *filter_descriptor;         // Filter descriptor if tx-type == audio-merge
    char        *mux_spec;
    int64_t     extract_image_interval_ts;  // Write frames at this interval. Default: -1 (will use DEFAULT_FRAME_INTERVAL_S)
    int64_t     *extract_images_ts;         // Write frames at these timestamps. Mutually exclusive with extract_image_interval_ts
    int         extract_images_sz;          // Size of the array extract_images_ts

    int         video_time_base;            // New video encoder time_base (1/video_time_base)
    int         video_frame_duration_ts;    // Frame duration of the output video in time base

    int         debug_frame_level;
    int         connection_timeout;         // Connection timeout in sec for RTMP or MPEGTS protocols
    int         rotate;                     // For video transpose or rotation
    char        *profile;
    int         level;                      // Codec level_idc: H.264 level x10 (4.1 = 41), HEVC x30 (4.1 = 123). Default: 0 (encoder chooses)
    int         video_refs;                 // Encoder reference frames. Default: 0 (encoder chooses based on other parameters)
    dif_type    deinterlace;                // Deinterlacing filter
    char        *timecode;                  // Original timecode string
    vertical_type vertical;                 // Vertical video crop type (9:16)
    uint8_t     *vertical_data;             // Per-frame crop data (opaque byte array, currently 4 bytes per frame uint32 LE).
                                            //      Each value is the crop window centre as a fraction of the scaled frame width,
                                            //      with denominator VERTICAL_DATA_SCALE (see avpipe_utils.h)
    int         vertical_data_len;          // Length of vertical_data in bytes
    vertical_data_reader_f vertical_data_reader; // Optional streaming source for per-frame crop data
    uintptr_t   vertical_data_reader_handle; // Opaque handle passed to vertical_data_reader
    char        *fade;                      // Fade filter: "in" or "out"
    int         fade_start_frame;           // Fade start frame (used with blend filter)
    int         fade_end_frame;             // Fade end frame (used with blend filter)
    double      fade_level_1;               // Fade blend start level (e.g. 1.0)
    double      fade_level_2;               // Fade blend end level (e.g. 0.0)
    ov_params_t *overlay;                   // Burned-in graphics driven by timed events, NULL for none
    ev_at_f     event_at;                   // The job's event source, set by init_event_source(); NULL for none
    uintptr_t   event_source;
} xcparams_t;

#define MAX_CODEC_NAME  256

typedef struct side_data_display_matrix_t {
    double rotation;    // Original rotation is CCW with values from -180 to 180
    double rotation_cw; // Computed CW rotation with values 0 to 360
} side_data_display_matrix_t;

typedef struct side_data_t {
    side_data_display_matrix_t display_matrix;
} side_data_t;

typedef struct dovi_info_t {
    uint8_t present;                         // 1 if AV_PKT_DATA_DOVI_CONF side data found
    uint8_t dv_version_major;
    uint8_t dv_version_minor;
    uint8_t dv_profile;
    uint8_t dv_level;
    uint8_t rpu_present_flag;
    uint8_t el_present_flag;
    uint8_t bl_present_flag;
    uint8_t dv_bl_signal_compatibility_id;
} dovi_info_t;

typedef struct stream_info_t {
    int         stream_index;       // Stream index in AVFormatContext
    int         stream_id;          // Format-specific stream ID, set by libavformat during decoding
    int         codec_type;         // Audio or Video
    int         codec_id;
    char        codec_name[MAX_CODEC_NAME+1];
    char        codec_tag_string[AV_FOURCC_MAX_STRING_SIZE]; // 4CC string, e.g. "avc1", "ec-3"
    int64_t     duration_ts;
    AVRational  time_base;
    int64_t     nb_frames;
    int64_t     start_time;
    AVRational  avg_frame_rate;
    AVRational  frame_rate;         // Same as r_frame_rate
    int         sample_rate;        // Audio only, samples per second
    int         channels;           // Audio only, number of audio channels
    int         channel_layout;     // Audio channel layout
    int64_t     bit_rate;
    int         has_b_frames;
    int         width, height;       // Video only

    enum AVPixelFormat  pix_fmt;     // Video only

    AVRational          sample_aspect_ratio;
    AVRational          display_aspect_ratio;
    enum AVFieldOrder   field_order;
    int                 profile;
    int                 level;

    char                color_primaries[16];      // e.g. "bt2020", "bt709"
    char                color_transfer[24];       // e.g. "smpte2084" (PQ), "arib-std-b67" (HLG)
    char                color_space[16];          // e.g. "bt2020nc"
    char                color_range[8];           // "tv" (limited) or "pc" (full)

    char                mastering_display[128];   // AV_PKT_DATA_MASTERING_DISPLAY_METADATA
    char                max_cll[32];              // AV_PKT_DATA_CONTENT_LIGHT_LEVEL
    char                stereo3d_type[32];        // AV_PKT_DATA_STEREO3D

    dovi_info_t         dovi;                    // AV_PKT_DATA_DOVI_CONF
    int                 ec3_joc;                 // 1 if Dolby Atmos (JOC); set when codec_context->profile == AV_PROFILE_EAC3_DDP_ATMOS

    side_data_t         side_data;
    AVDictionary        *tags;
} stream_info_t;

typedef struct container_info_t {
    float duration;
    char *format_name;
} container_info_t;

/* The data structure that is filled by avpipe_probe */
typedef struct xcprobe_t {
    container_info_t container_info;
    stream_info_t *stream_info;    // An array of stream_info_t (usually 2)
} xcprobe_t;


/* Context for the source copy operations (MPEGTS) */
typedef struct cp_ctx_t {
    coderctx_t          encoder_ctx;
    pthread_t           thread_id;
    elv_channel_t       *ch;

    // stream_start_pts is necessary information for getting segment splitting to work correctly. We
    // want to preserve the PTS of the output packets when they are written, but segment.c does the
    // splitting assuming that the PTS of the packets starts at 0. By setting the "initial_offset"
    // option, the packets will be offset by that value, but we need to then reduce the PTS of every
    // packet seen by the same amount.
    int64_t stream_start_pts;

} cp_ctx_t;

typedef int (*associate_thread_f)(int32_t handle);

typedef struct xctx_t {
    coderctx_t          decoder_ctx;
    coderctx_t          encoder_ctx;
    xcparams_t          *params;
    int32_t             index;  // index in xc table
    int32_t             handle; // handle for V2 API
    associate_thread_f  associate_thread;
    ioctx_t             *inctx;
    avpipe_io_handler_t *in_handlers;
    avpipe_io_handler_t *out_handlers;
    int                 debug_frame_level;
    int                 do_instrument;

    /*
     * Data structures that are needed for muxing multiple inputs to generate one output.
     * Each video/audio/caption input stream can have multiple input files/parts.
     * Each video/audio/caption input stream has its own coderctx_t and ioctx_t.
     */
    io_mux_ctx_t        *in_mux_ctx;                    // Input muxer context
    coderctx_t          in_muxer_ctx[MAX_STREAMS];      // Video, audio, captions coder input muxer context (one video, multiple audio/caption)
    ioctx_t             *inctx_muxer[MAX_STREAMS];      // Video, audio, captions io muxer context (one video, multiple audio/caption)
    coderctx_t          out_muxer_ctx;                  // Output muxer

    cp_ctx_t            cp_ctx; // Context for source copy operation

    AVPacket            pkt_array[MAX_STREAMS];
    int                 is_pkt_valid[MAX_STREAMS];

    elv_channel_t       *vc;        // Video frame channel
    elv_channel_t       *ac;        // Audio frame channel
    pthread_t           vthread_id;
    pthread_t           athread_id;
    volatile int        stop;
    volatile int        err;        // Return code of transcoding

} xctx_t;

/* Params that are needed to decode/encode a frame in a thread */
typedef struct xc_frame_t {
    AVPacket    *packet;
    AVFrame     *frame;
    AVFrame     *filt_frame;
    int         stream_index;
} xc_frame_t;

/**
 * out_tracker_t is used to keep information useful for providing stat
 * information about a stream.
 *
 * It is kept within the `avpipe_opaque` field of the AVFormatContext. One
 * out_tracker_t is created for each output stream. The `out_tracker_t`'s
 * lifecycle is associated with the format context, and it will be freed in
 * `avpipe_fini`.
 */
typedef struct out_tracker_t {
    struct avpipe_io_handler_t  *out_handlers;
    coderctx_t                  *encoder_ctx;   /* Needed to get access for stats */
    ioctx_t                     *last_outctx;
    int                         seg_index;
    ioctx_t                     *inctx;         /* Points to input context */
    xc_type_t                   xc_type;

    /** Needed to detect type of encoding frame */
    int video_stream_index;
    int audio_stream_index;

    int output_stream_index;

    /*
     * The packet being handed to the muxer: writing is set around the muxer call, writing_pts is the
     * packet's pts. A muxer opens a segment's file while it writes the segment's first packet, so
     * elv_io_open() takes that segment's first pts from here.
     *
     * This holds for an output with one stream, which every encoder output is: the muxer then writes the
     * packet it is handed. With more streams it interleaves them and may write a queued packet of another
     * stream, in another time base, so writing stays 0 there and the segment is opened without a pts.
     */
    int     writing;
    int64_t writing_pts;
} out_tracker_t;

typedef struct encoding_frame_stats_t {
    int64_t total_frames_written;   /* Total frames encoded in the xc session */
    int64_t frames_written;         /* Frames encoded in the current segment */
    int64_t last_pts;               /* pts of the frame reported, as handed to the muxer, in time_base; decode order */
    int     time_base_num;          /* The output stream's time base */
    int     time_base_den;
} encoding_frame_stats_t;

/**
 * @brief   Allocates and initializes a xctx_t (transcoder context) for pipelining the input stream.
 *          in_handlers, out_handlers, and params ownership is always on the caller, and will never
 *          be freed or modified by this function. In case of failure xctx is NULL.
 *
 * @param   xctx            Pointer that will be filled with a partially initialized transcoding context.
 * @param   in_handlers     A pointer to input handlers. Must be properly set up by the application.
 * @param   out_handlers    A pointer to output handlers. Must be properly set up by the application.
 * @param   params          A pointer to the parameters for transcoding.
 *
 * @return  Returns 0 if the initialization of an avpipe xctx_t is successful, otherwise returns corresponding eav error.
 */
int
avpipe_init(
    xctx_t **xctx,
    avpipe_io_handler_t *in_handlers,
    avpipe_io_handler_t *out_handlers,
    xcparams_t *params);

/**
 * @brief   Frees the memory and other resources allocated by ffmpeg.
 *
 * @param   xctx       A pointer to the trascoding context that would be destructed.
 * @return  Returns 0.
 */
int
avpipe_fini(
    xctx_t **xctx);

/*
 * @brief   Returns channel layout name.
 *
 * @param   nb_channels     Number of channels.
 * @param   channel_layout  Channel layout id.
 *
 * @return  Returns channel layout name if it can find channel layout with corresponding layout id, otherwise empty string.
 */
const char*
avpipe_channel_name(
    int nb_channels,
    int channel_layout);


/**
 * @brief   Probes object stream specified by input handler.
 *
 * @param   in_handlers     A pointer to input handlers that direct the probe
 * @param   params          A pointer to the parameters for transcoding/probing.
 * @param   xcprobe         A pointer to the xcprobe_t that could contain probing info.
 * @param   n_streams       Will contail number of streams that are probed if successful.
 * @return  Returns 0 if successful, otherwise corresponding eav error.
 */
int
avpipe_probe(
    avpipe_io_handler_t *in_handlers,
    xcparams_t *params,
    xcprobe_t **xcprobe,
    int *n_streams);

/**
 * @brief   Free all memory allocated by avpipe_probe
 *
 * @param   xcprobe         A pointer to the xcprobe_t containing probing info.
 * @param   n_streams       Number of streams in xcprobe.
 * @return  Returns 0 if successful, otherwise corresponding eav error.
 */
int
avpipe_probe_free(
    xcprobe_t *xcprobe,
    int n_streams);

/**
 * @brief   Starts transcoding. Multiple transcoding operations on the same transcoding context is UB.
 *          In case of failure avpipe_fini() should be called to avoid resource leak.
 *
 * @param   xctx                A pointer to transcoding context.
 * @param   do_intrument        If 0 there will be no instrumentation, otherwise it does some instrumentation
 *                              for some ffmpeg functions.
 * @return  Returns 0 if transcoding is successful, otherwise -1.
 */
int
avpipe_xc(
    xctx_t *xctx,
    int do_instrument);

/**
 * @brief   Initializes the avpipe muxer.
 *
 * @param   xctx            A pointer to a transcoding context.
 * @param   in_handlers     A pointer to input handlers. Must be properly set up by the application.
 * @param   out_handlers    A pointer to output handlers. Must be properly set up by the application.
 * @param   params          A pointer to the parameters for transcoding/muxing.
 * @return  Returns 0 if initializing the muxer is successful, otherwise -1.
 */
int
avpipe_init_muxer(
    xctx_t **xctx,
    avpipe_io_handler_t *in_handlers,
    io_mux_ctx_t *in_mux_ctx,
    avpipe_io_handler_t *out_handlers,
    xcparams_t *params);

/**
 * @brief   Frees the memory and other resources allocated by avpipe muxer/ffmpeg.
 *
 * @param   xctx        A pointer to the trascoding context that would be destructed.
 * @return  Returns 0.
 */
int
avpipe_mux_fini(
    xctx_t **xctx);

/**
 * @brief   Starts avpipe muxer.
 *
 * @param   xctx            A pointer to a transcoding context.
 * @return  Returns 0 if muxing is successful, otherwise -1.
 */
int
avpipe_mux(
    xctx_t *xctx);

/**
 * @brief   Returns avpipe GIT version
 */
char *
avpipe_version();

/**
 * @brief   Allocate memory for extract_images_ts
 * 
 * @param   params  Transcoding parameters
 * @param   size    Array size
 */
void
init_extract_images(
    xcparams_t *params,
    int size);

/**
 * @brief   Helper function avoid dealing with array pointers in Go to set
 *          extract_images_ts
 * 
 * @param   params  Transcoding parameters.
 * @param   index   Array index to set.
 * @param   value   Array value (frame PTS).
 */
void
set_extract_images(
    xcparams_t *params,
    int index,
    int64_t value);

/**
 * @brief   Allocate and copy vertical_data from a byte buffer.
 *
 * @param   params  Transcoding parameters
 * @param   data    Source byte buffer
 * @param   len     Length in bytes
 * @return  eav_success on success, eav_param if len <= 0, eav_mem_alloc if the
 *          buffer allocation fails.
 */
int
init_vertical_data(
    xcparams_t *params,
    const uint8_t *data,
    int len);

/**
 * @brief   Free vertical_data memory
 *
 * @param   params  Transcoding parameters
 */
void
free_vertical_data(
    xcparams_t *params);

/**
 * @brief   Returns the level based on the input values
 *
 * @param   profile_idc     Profile of the video.
 * @param   bitrate         Bit rate of the video.
 * @param   framerate       Frame rate of the video.
 * @param   width           Width of the video.
 * @param   height          Height of the video.
 *
 * @return  Returns the level.
 */
int
avpipe_h264_guess_level(
    int profile_idc,
    int64_t bitrate,
    int framerate,
    int width,
    int height);

/**
 * @brief   Returns the profile based on the input values
 *
 * @param   bitdepth    Bitdepth of the video.
 * @param   width       Width of the video.
 * @param   height      Height of the video.
 *
 * @return  Returns the profile.
 */
int
avpipe_h264_guess_profile(
    int bitdepth,
    int width,
    int height);

/**
 * @brief   Helper function to obtain FFmpeg constant for an h264 profile name. 
 * 
 * @param   profile_name  A pointer to the profile name.
 * @return  Returns the FFmpeg constant if profile name is valid.
 *          Returns 0 if profile name is NULL. For invalid profile name return -1.
 */
int
avpipe_h264_profile(
    char *profile_name);

/**
 * @brief   Helper function to check level. 
 * 
 * @param   level
 * @return  Returns 1 if the level is valid, otherwise return -1 for an invalid level.
 */
int
avpipe_check_level(
    int level);

/**
 * @brief   Helper function to check an HEVC level, given as general_level_idc
 *          (30x the level number, 123 for 4.1).
 *
 * @param   level
 * @return  Returns 1 if the level is valid, otherwise return -1 for an invalid level.
 */
int
avpipe_check_hevc_level(
    int level);

/**
 * @brief   Helper function to check whether a picture fits an HEVC level (H.265
 *          Table A.8: luma samples per picture and per second).
 *
 * @param   level   HEVC general_level_idc (30x the level number)
 * @param   width   Picture width in luma samples
 * @param   height  Picture height in luma samples
 * @param   fps     Frame rate, or 0 if unknown (skips the per-second check)
 * @return  Returns 1 if the picture fits, 0 if it does not, -1 if the level is unknown.
 */
int
avpipe_hevc_level_fits(
    int level,
    int width,
    int height,
    double fps);

/**
 * @brief   Helper function to deep copy an xc_params. In the case of OOM, may fail to initialize
 *          all fields.
 * 
 * @param   p  A pointer to the transcoding parameters to copy.
 */
xcparams_t *
avpipe_copy_xcparams(
    xcparams_t *p);

#endif
