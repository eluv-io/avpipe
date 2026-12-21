/*
 * Audio/video transcoding pipeline
 *
 * Build:
 *
 * . init-env.sh <PATH_TO_CONTENT_FABRIC>
 * make
 *
 */

#include <libavutil/log.h>
#include <libavutil/error.h>
#include "libavutil/audio_fifo.h"
#include <libswscale/swscale.h>
#include <libavutil/imgutils.h>
#include <libavutil/display.h>
#include <libavutil/stereo3d.h>
#include <libavutil/mastering_display_metadata.h>
#include <libavutil/dovi_meta.h>

#include "avpipe_xc.h"
#include "avpipe_utils.h"
#include "avpipe_format.h"
#include "avpipe_codec.h"
#include "avpipe_io.h"
#include "avpipe_copy_mpegts.h"
#include "elv_log.h"
#include "elv_time.h"
#include "url_parser.h"
#include "avpipe_version.h"
#include "base64.h"
#include "scte35.h"

#include <stdio.h>
#include <fcntl.h>
#include <assert.h>
#include <sys/types.h>
#include <sys/stat.h>
#include <sys/uio.h>
#include <unistd.h>
#include <stdlib.h>
#include <pthread.h>

#define AUDIO_BUF_SIZE              (128*1024)
#define INPUT_IS_SEEKABLE           0

#define MPEGTS_THREAD_COUNT         16
#define DEFAULT_THREAD_COUNT        8
#define WATERMARK_STRING_SZ         (64*1024)   /* Max length of watermark text */
#define FILTER_STRING_SZ            (1024 + WATERMARK_STRING_SZ)
#define DEFAULT_FRAME_INTERVAL_S    10

#define DEFAULT_ACC_SAMPLE_RATE     48000
#define MAX_FRAME_READ_RETRIES      300

#include "avpipe_filters.h"
#include "avpipe_overlay.h"

extern const char *
av_get_pix_fmt_name(
    enum AVPixelFormat pix_fmt);

static const char*
get_channel_name(
    int channel_layout);

const char*
avpipe_channel_layout_name(
    int channel_layout);

int
prepare_input(
    avpipe_io_handler_t *in_handlers,
    ioctx_t *inctx,
    coderctx_t *decoder_context,
    int seekable)
{
    unsigned char *bufin;
    AVIOContext *avioctx;
    int bufin_sz = AVIO_IN_BUF_SIZE;

    /* For the live sources we don't use a custom input don't create input callbacks (RTMP, SRT, RTP) */
    if (!is_custom_input(decoder_context)) {
        return 0;
    }

    bufin = (unsigned char *) av_malloc(bufin_sz);  /* Must be malloc'd - will be realloc'd by avformat */
    avioctx = avio_alloc_context(bufin, bufin_sz, 0, (void *)inctx,
        in_handlers->avpipe_reader, in_handlers->avpipe_writer, in_handlers->avpipe_seeker);

    // FFmpeg 7.1: Use size callback to fake stream size instead of deprecated 'written' field
    // This tells FFmpeg the total size of the stream for avio_size() calls
    if (inctx->sz > 0) {
        avioctx->seek = in_handlers->avpipe_seeker;  // Ensure seeker handles SEEK_END for size
    }
    avioctx->seekable = seekable;
    avioctx->direct = 0;
    avioctx->buffer_size = inctx->sz < bufin_sz ? inctx->sz : bufin_sz; // avoid seeks - avio_seek() seeks internal buffer */
    decoder_context->format_context->pb = avioctx;
    return 0;
}

static int
selected_audio_index(
    xcparams_t *params,
    int index)
{
    if (params->n_audio <= 0 || index < 0)
        return -1;

    for (int i=0; i<params->n_audio; i++) {
        if (params->audio_index[i] == index)
            return i;
    }

    return -1;
}

/* Returns 1 if the job extracts images (thumbnails) rather than transcoding. */
static int
is_image_extraction(
    const xcparams_t *params)
{
    return params && (params->xc_type == xc_extract_images ||
        params->xc_type == xc_extract_all_images);
}

static int
decode_interrupt_cb(
    void *ctx)
{
    coderctx_t *decoder_ctx = (coderctx_t *)ctx;
    if (decoder_ctx->cancelled)
        elv_dbg("interrupt callback checked and stream decoding cancelled");
    return decoder_ctx->cancelled;
}

static int
check_stream_index(
    xcparams_t *params,
    coderctx_t *decoder_context)
{
    if (selected_audio_index(params, decoder_context->video_stream_index) >= 0)
        return eav_param;
    if (selected_audio_index(params, decoder_context->data_scte35_stream_index) >= 0)
        return eav_param;
    if (selected_audio_index(params, decoder_context->data_anc_stream_index) >= 0)
        return eav_param;
    if (selected_audio_index(params, decoder_context->data_stream_index) >= 0)
        return eav_param;

    return eav_success;
}

/*
 * Validate input stream against XC parameters.
 * Called after avformat_find_stream_info
 */
static int
check_input_stream(
    xcparams_t *params,
    coderctx_t *decoder_context) {

    if (!decoder_context->format_context->iformat ||
        !decoder_context->format_context->iformat->name) {
        elv_err("Failed to open input stream properly - no format name");
        return eav_open_input;
    }

    switch(decoder_context->live_proto) {
        case avp_proto_mpegts:
        case avp_proto_srt:
        case avp_proto_rtp:     /* RTP URL is rewritten to UDP, so ffmpeg sees MPEGTS */
            if (strcmp(decoder_context->format_context->iformat->name, "mpegts")) {
                elv_err("Unsupported live source: proto=%d container=%s",
                    decoder_context->live_proto, decoder_context->format_context->iformat->name);
                return eav_open_codec;
            }
            break;
        case avp_proto_rtmp:
            if (strcmp(decoder_context->format_context->iformat->name, "flv")) {
                elv_err("Unsupported live source: proto=%d container=%s",
                    decoder_context->live_proto, decoder_context->format_context->iformat->name);
                return eav_open_codec;
            }
            break;
        default:
            // Nothing to check
            break;
    }

    if (params && params->deinterlace != dif_none &&
        ((params->xc_type & xc_video) || params->stream_id >= 0)) {
        for (int i = 0; i < decoder_context->format_context->nb_streams && i < MAX_STREAMS; i++) {
            AVStream *stream = decoder_context->format_context->streams[i];
            int stream_id = decoder_context->live_proto == avp_proto_rtmp ? i : stream->id;
            if (stream->codecpar->codec_type != AVMEDIA_TYPE_VIDEO ||
                (params->stream_id >= 0 && params->stream_id != stream_id))
                continue;

            enum AVFieldOrder field_order = stream->codecpar->field_order;
            if (field_order != AV_FIELD_TT && field_order != AV_FIELD_BB &&
                field_order != AV_FIELD_TB && field_order != AV_FIELD_BT) {
                elv_err("Deinterlacing requires interlaced input, stream_index=%d, field_order=%d, url=%s",
                    i, field_order, params->url);
                return eav_param;
            }
            break;
        }
    }
    return eav_success;
}

static int
prepare_decoder(
    coderctx_t *decoder_context,
    avpipe_io_handler_t *in_handlers,
    ioctx_t *inctx,
    xcparams_t *params,
    int seekable,
    int use_custom_pts_unwrap)
{
    int rc;
    decoder_context->video_last_dts = AV_NOPTS_VALUE;
    int stream_id_index = -1;
    int sync_id_index = -1;     // Index of the video stream used for audio sync
    char *url = params ? params->url : "";

    decoder_context->in_handlers = in_handlers;
    decoder_context->inctx = inctx;
    decoder_context->video_stream_index = -1;
    decoder_context->data_scte35_stream_index = -1;
    decoder_context->data_anc_stream_index = -1;
    decoder_context->data_stream_index = -1;
    for (int j=0; j<MAX_STREAMS; j++) {
        decoder_context->audio_stream_index[j] = -1;
        decoder_context->audio_last_dts[j] = AV_NOPTS_VALUE;
    }

    decoder_context->format_context = avformat_alloc_context();
    if (!decoder_context->format_context) {
        elv_err("Could not allocate memory for Format Context, url=%s", url);
        return eav_mem_alloc;
    }

    const AVIOInterruptCB int_cb = { decode_interrupt_cb, (void*)decoder_context};
    decoder_context->format_context->interrupt_callback = int_cb;

    decoder_context->live_proto = find_live_proto(inctx);

    /*
     * Rewrite rtp:// to udp:// so ffmpeg uses the MPEGTS demuxer directly.
     * This ensures stream IDs and indexes are detected deterministically.
     * The live_proto remains avp_proto_rtp so all avpipe logic is unchanged.
     */
    if (decoder_context->live_proto == avp_proto_rtp && inctx->alt_url) {
        snprintf(inctx->alt_url, MAX_URL_SIZE, "udp://%s", inctx->url + 6);
        elv_log("Rewriting RTP URL for ffmpeg: %s -> %s", inctx->url, inctx->alt_url);
    }

    /* Set our custom reader */
    prepare_input(in_handlers, inctx, decoder_context, seekable);

    AVDictionary *opts = NULL;
    if (params && params->listen && is_live_source(decoder_context))
        av_dict_set(&opts, "listen", "1" , 0);

    if (params->listen && params->connection_timeout > 0) {
        char timeout[32];
        int64_t connection_timeout_micros = MICRO_IN_SEC * (int64_t)params->connection_timeout;

        switch(decoder_context->live_proto) {
        case avp_proto_rtmp:
            sprintf(timeout, "%d", params->connection_timeout);
            av_dict_set(&opts, "timeout", timeout, 0);
            break;
        case avp_proto_srt:
            /* SRT timeout is in microseconds */
            sprintf(timeout, "%"PRId64, connection_timeout_micros);
            av_dict_set(&opts, "listen_timeout", timeout, 0);
            break;
        case avp_proto_rtp:
            // RTP timeout is in microseconds
            sprintf(timeout, "%"PRId64, connection_timeout_micros);
            av_dict_set(&opts, "timeout", timeout, 0);
            break;
        default:
            // No special timeout options
            break;
        }
    }

    if (is_live_source(decoder_context)) {
        av_dict_set(&opts, "probesize", "300M", 0);  // bytes
        av_dict_set(&opts, "analyzeduration", "30000000", 0);  // microseconds
    }

    /* Allocate AVFormatContext in format_context and find input file format */
    const char *open_url = (inctx->alt_url && inctx->alt_url[0]) ? inctx->alt_url : inctx->url;
    rc = avformat_open_input(&decoder_context->format_context, open_url, NULL, &opts);
    if (rc != 0) {
        elv_err("Could not open input file, err=%s (%d), url=%s", av_err2str(rc), rc, url);
        if (rc == AVERROR_EXIT)
            return eav_cancelled;
        return eav_open_input;
    }

    /*
     * Disable ffmpeg timestamp correction for MPEG TS (it doesn't handle it correctly).
     * Keep the ffmpeg correction for probe (even when mepgts) and all other streams.
     */
    int is_mpegts = decoder_context->format_context->iformat &&
        decoder_context->format_context->iformat->name &&
        !strcmp(decoder_context->format_context->iformat->name, "mpegts");
    decoder_context->format_context->correct_ts_overflow =
        !(use_custom_pts_unwrap && is_mpegts);

    /* Retrieve stream information */
    if (avformat_find_stream_info(decoder_context->format_context,  NULL) < 0) {
        /* The interrupt callback (decode_interrupt_cb) can abort this call the same way it aborts
         * avformat_open_input() above. Check the cancellation flag directly instead of the ffmpeg return code,
         * since avformat_find_stream_info() isn't guaranteed to propagate AVERROR_EXIT verbatim through all of
         * its internal probing paths. */
        if (decoder_context->cancelled)
            return eav_cancelled;
        elv_err("Could not get input stream info, url=%s", url);
        return eav_stream_info;
    }

    /* Precompute per-stream PTS/DTS wrap moduli now that pts_wrap_bits is known. */
    if (pts_unwrap_init(decoder_context) < 0)
        return eav_timebase;

    dump_streams(inctx->url, decoder_context->format_context);

    rc = check_input_stream(params, decoder_context);
    if (rc != eav_success) {
        return rc;
    }

    // Here we used to set 'is_mpegts' if the codec name was "mpegts", so effectively from here on 'is_mpegts'
    // was set for both MPEGTS and SRT.
    // The live_container will be MPEGTS for all the protocols that encapsulate MPEGTS
    decoder_context->live_container = find_live_container(decoder_context);

    for (int i = 0; i < decoder_context->format_context->nb_streams && i < MAX_STREAMS; i++) {

        switch (decoder_context->format_context->streams[i]->codecpar->codec_type) {
        case AVMEDIA_TYPE_VIDEO:
            /* Video, copy codec params from stream format context */
            decoder_context->codec_parameters[i] = decoder_context->format_context->streams[i]->codecpar;
            decoder_context->stream[i] = decoder_context->format_context->streams[i];

            /* If no stream ID specified - choose the first video stream encountered */
            if (params && (params->xc_type & xc_video) && params->stream_id < 0 && decoder_context->video_stream_index < 0) {
                decoder_context->video_stream_index = i;
                if (check_stream_index(params, decoder_context) != eav_success)
                    return eav_param;
            }
            elv_dbg("VIDEO STREAM %d, codec_id=%s, stream_id=%d, timebase=%d, xc_type=%d, url=%s",
                i, avcodec_get_name(decoder_context->codec_parameters[i]->codec_id), decoder_context->stream[i]->id,
                decoder_context->stream[i]->time_base.den, params ? params->xc_type : xc_none, url);

            if (decoder_context->video_stream_index == i && decoder_context->format_context->streams[i]->codecpar->width == 0) {
                /* This can sometimes happen when ffmpeg fails to decode any frames from the input
                 * within the default probe size. Default parameters are written, but this is a sign
                 * that the codec parameters have not been set. Downstream filter operations will
                 * fail in this case, as it assumes that height/width/pixel info is set accurately.
                 *
                 * In particular, this case can sometimes be triggered by the content-fabric
                 * integration test that tests live restarts. In that case, it's been observed that
                 * retrying the probe entirely fixes the issue.
                 *
                 * See libavformat/utils.c:has_codec_parameters for the checks in ffmpeg internals.
                 *
                 * A cancellation requested while the probe was still in progress (too little time for a real
                 * frame to arrive) is a common cause of this, so report it as such rather than as a stream-info
                 * failure. */
                if (decoder_context->cancelled)
                    return eav_cancelled;
                elv_err("avformat_find_stream_info failed to get input stream info");
                return eav_stream_info;
            }
            break;

        case AVMEDIA_TYPE_AUDIO:
            /* Audio, copy codec params from stream format context */
            decoder_context->codec_parameters[i] = decoder_context->format_context->streams[i]->codecpar;
            decoder_context->stream[i] = decoder_context->format_context->streams[i];

            /* If no stream ID specified - choose the first audio stream encountered */
            if (params && params->stream_id < 0 &&
                (selected_audio_index(params, i) >= 0 || (params->n_audio == 0 && decoder_context->n_audio == 0))) {
                decoder_context->audio_stream_index[decoder_context->n_audio] = i;
                decoder_context->n_audio++;
            }
            elv_dbg("AUDIO STREAM %d, codec_id=%s, stream_id=%d, timebase=%d, xc_type=%d, channels=%d, url=%s",
                i, avcodec_get_name(decoder_context->codec_parameters[i]->codec_id), decoder_context->stream[i]->id,
                decoder_context->stream[i]->time_base.den, params ? params->xc_type : xc_none,
                decoder_context->codec_parameters[i]->ch_layout.nb_channels, url);

            /* If the buffer size is too big, ffmpeg might assert in aviobuf.c:581
             * To avoid this assertion, reset the buffer size to something smaller.
             */
            {
                AVIOContext *avioctx = (AVIOContext *)decoder_context->format_context->pb;
                if (avioctx && avioctx->buffer_size > AUDIO_BUF_SIZE)
                    avioctx->buffer_size = AUDIO_BUF_SIZE;
            }
            break;

        case AVMEDIA_TYPE_DATA:
            decoder_context->codec_parameters[i] = decoder_context->format_context->streams[i]->codecpar;
            decoder_context->stream[i] = decoder_context->format_context->streams[i];

            switch (decoder_context->codec_parameters[i]->codec_id) {
            case AV_CODEC_ID_SCTE_35:
                decoder_context->data_scte35_stream_index = i;
                elv_dbg("DATA STREAM SCTE-35 %d, codec_id=%s, stream_id=%d, url=%s",
                    i, avcodec_get_name(decoder_context->codec_parameters[i]->codec_id),
                    decoder_context->stream[i]->id, url);
                if (check_stream_index(params, decoder_context) != eav_success)
                    return eav_param;
                break;
            case AV_CODEC_ID_SMPTE_2038:
                decoder_context->data_anc_stream_index = i;
                elv_dbg("DATA STREAM ST 2038 ANC %d, codec_id=%s, stream_id=%d, url=%s",
                    i, avcodec_get_name(decoder_context->codec_parameters[i]->codec_id),
                    decoder_context->stream[i]->id, url);
                if (check_stream_index(params, decoder_context) != eav_success)
                    return eav_param;
                break;
            default:
                if (params && params->anc_stream_id > 0 && decoder_context->stream[i]->id == params->anc_stream_id) {
                    // ST 2038 stream the PMT does not mark as such, named by the caller
                    decoder_context->data_anc_stream_index = i;
                    elv_dbg("DATA STREAM ST 2038 ANC BY ID %d, codec_id=%s, stream_id=%d, url=%s",
                        i, avcodec_get_name(decoder_context->codec_parameters[i]->codec_id),
                        decoder_context->stream[i]->id, url);
                } else {
                    // Unrecognized data stream
                    decoder_context->data_stream_index = i;
                    elv_dbg("DATA STREAM UNRECOGNIZED %d, codec_id=%s, stream_id=%d, url=%s",
                        i, avcodec_get_name(decoder_context->codec_parameters[i]->codec_id),
                        decoder_context->stream[i]->id, url);
                }
                if (check_stream_index(params, decoder_context) != eav_success)
                    return eav_param;
                break;
            }

            break;

        default:
            decoder_context->codec[i] = NULL;
            elv_dbg("UNKNOWN STREAM type=%d, url=%s",
                decoder_context->format_context->streams[i]->codecpar->codec_type, url);
            continue;
        }

        /* Is this the stream selected for transcoding? */
        int selected_stream = 0;
        int this_stream_id =  decoder_context->live_proto == avp_proto_rtmp ? i : decoder_context->stream[i]->id;
        if (params && this_stream_id == params->stream_id) {
            elv_log("STREAM MATCH stream_id=%d, stream_index=%d, xc_type=%d, url=%s",
                params->stream_id, i, params->xc_type, url);
            stream_id_index = i;
            selected_stream = 1;
        }

        if (params && this_stream_id == params->sync_audio_to_stream_id) {
            if (decoder_context->stream[i]->codecpar->codec_type != AVMEDIA_TYPE_VIDEO) {
                elv_err("Syncing to non-video stream is not possible, sync_audio_to_stream_id=%d, url=%s",
                    params->sync_audio_to_stream_id, url);
                return eav_stream_index;
            }
            elv_log("STREAM MATCH sync_stream_id=%d stream_index=%d, url=%s",
                params->sync_audio_to_stream_id, i, url);
            sync_id_index = i;
        }

        /* If stream ID is not set - match audio_index */
        if (params && params->stream_id < 0 &&
            params->xc_type & xc_audio &&
            (selected_audio_index(params, i) >= 0 ||
                (decoder_context->n_audio > 0 && decoder_context->audio_stream_index[decoder_context->n_audio-1] == i))) {
            selected_stream = 1;
        }

        /*
         * Find decoder and initialize decoder context.
         * Pick params->dcodec if this is the selected stream (stream_id or audio_index)
         */
        if (params != NULL && params->dcodec != NULL && params->dcodec[0] != '\0' &&
            decoder_context->format_context->streams[i]->codecpar->codec_type == AVMEDIA_TYPE_VIDEO) {
            elv_log("STREAM SELECTED this_stream_id=%d, id=%d idx=%d xc_type=%d dcodec=%s, url=%s",
                this_stream_id, decoder_context->stream[i]->id, i, params->xc_type, params->dcodec, url);
            decoder_context->codec[i] = avcodec_find_decoder_by_name(params->dcodec);
        } else if (params != NULL && params->dcodec2 != NULL && params->dcodec2[0] != '\0' && selected_stream &&
            decoder_context->format_context->streams[i]->codecpar->codec_type == AVMEDIA_TYPE_AUDIO) {
            elv_log("STREAM SELECTED this_stream_id=%d, id=%d idx=%d xc_type=%d dcodec2=%s, url=%s",
                this_stream_id, decoder_context->stream[i]->id, i, params->xc_type, params->dcodec2, url);
            decoder_context->codec[i] = avcodec_find_decoder_by_name(params->dcodec2);
        } else {
            decoder_context->codec[i] = avcodec_find_decoder(decoder_context->codec_parameters[i]->codec_id);
        }

        if (decoder_context->codec_parameters[i]->codec_type != AVMEDIA_TYPE_DATA && !decoder_context->codec[i]) {
            /*
             * No decoder is available for this stream
             *
             * This is only fatal if the stream is one we have to decode: the stream_id / audio_index
             * selection or the auto-selected video stream. Any other stream (including the audio sync
             * stream, which is only inspected at the packet level) is kept as an undecodable stream
             * (codec[i] == NULL, like a data stream) so that probe can still report it and transcoding
             * of the remaining streams proceeds; the read loop skips its packets.
             */
            int needs_decoder = selected_stream || i == decoder_context->video_stream_index;
            if (needs_decoder) {
                elv_err("Unsupported decoder codec param=%s, codec_id=%d, url=%s",
                    params ? params->dcodec : "", decoder_context->codec_parameters[i]->codec_id, url);
                return eav_codec_param;
            }
            char codec_tag[AV_FOURCC_MAX_STRING_SIZE];
            elv_log("No decoder for stream, it will not be decoded, stream_index=%d, stream_id=%d, codec_type=%s, "
                "codec_id=%d, codec_tag=%s, url=%s",
                i, decoder_context->stream[i]->id,
                av_get_media_type_string(decoder_context->codec_parameters[i]->codec_type),
                decoder_context->codec_parameters[i]->codec_id,
                av_fourcc_make_string(codec_tag, decoder_context->codec_parameters[i]->codec_tag), url);
        }

        decoder_context->codec_context[i] = avcodec_alloc_context3(decoder_context->codec[i]);
        if (!decoder_context->codec_context[i]) {
            elv_err("Failed to allocated memory for AVCodecContext, url=%s", url);
            return eav_mem_alloc;
        }

        if (avcodec_parameters_to_context(decoder_context->codec_context[i], decoder_context->codec_parameters[i]) < 0) {
            elv_err("Failed to copy codec params to codec context, url=%s", url);
            return eav_codec_param;
        }

        /* Enable multi-threading - if thread_count is 0 the library will determine number of threads as a
         * function of the number of CPUs
         * By observation the default active_thread_type is 0 which disables multi-threading and
         * furher thread_count is 1 which forces 1 thread.
         */
        decoder_context->codec_context[i]->active_thread_type = 1;
        if (is_live_source(decoder_context))
            decoder_context->codec_context[i]->thread_count = MPEGTS_THREAD_COUNT;
        else
            decoder_context->codec_context[i]->thread_count = DEFAULT_THREAD_COUNT;

        /* Open the decoder (initialize the decoder codec_context[i] using given codec[i]).
         * codec[i] is NULL for data streams and for streams without a decoder, so don't open. */
        if (decoder_context->codec[i] &&
             (rc = avcodec_open2(decoder_context->codec_context[i], decoder_context->codec[i], NULL)) < 0) {
            elv_err("Failed to open codec through avcodec_open2, err=%d, param=%s, codec_id=%s, url=%s",
                rc, params->dcodec, avcodec_get_name(decoder_context->codec_parameters[i]->codec_id), url);
            return eav_open_codec;
        }

        elv_log("Input stream=%d pixel_format=%s, timebase=%d, sample_fmt=%s, frame_size=%d, url=%s",
            i,
            av_get_pix_fmt_name(decoder_context->codec_context[i]->pix_fmt),
            decoder_context->stream[i]->time_base.den,
            av_get_sample_fmt_name(decoder_context->codec_context[i]->sample_fmt),
            decoder_context->codec_context[i]->frame_size, url);

        /* Video - set context parameters manually */
        /* Setting the frame_rate here causes slight changes to rates - leaving it unset works perfectly
          decoder_context->codec_context[i]->framerate = av_guess_frame_rate(
            decoder_context->format_context, decoder_context->format_context->streams[i], NULL);
        */

        /*
         * Force codec timebase to be the same as the input stream.  This is not required in principle but
         * downstream logic relies on it.
         *
         * NOTE: Don't change the input stream or input codec_context timebase to 1/sample_rate.
         * This will break transcoding audio if the input timebase doesn't match with output timebase. (-RM)
         */
        decoder_context->codec_context[i]->time_base = decoder_context->stream[i]->time_base;

        dump_stream(decoder_context->stream[i]);
        dump_codec_parameters(decoder_context->codec_parameters[i]);
        dump_codec_context(decoder_context->codec_context[i]);

        /* Log source color metadata for video streams (taken from the demuxer codecpar
         * which reflects mp4 'colr' atom or bitstream VUI as applicable). */
        if (decoder_context->codec_parameters[i]->codec_type == AVMEDIA_TYPE_VIDEO) {
            AVCodecParameters *cp = decoder_context->codec_parameters[i];
            log_color_metadata("decode", i,
                cp->color_primaries, cp->color_trc, cp->color_space, cp->color_range, url);
        }
    }

    /* If it couldn't find identified stream with params->stream_id, then return an error */
    if (params && params->stream_id >= 0 && stream_id_index < 0) {
        elv_err("Invalid stream_id=%d, url=%s", params->stream_id, url);
        return eav_param;
    }

    if (stream_id_index >= 0) {
        if (decoder_context->format_context->streams[stream_id_index]->codecpar->codec_type == AVMEDIA_TYPE_VIDEO) {
            decoder_context->video_stream_index = stream_id_index;
            params->xc_type = xc_video;
        } else if (decoder_context->format_context->streams[stream_id_index]->codecpar->codec_type == AVMEDIA_TYPE_AUDIO) {
            decoder_context->audio_stream_index[decoder_context->n_audio] = stream_id_index;
            decoder_context->n_audio++;
            params->xc_type = xc_audio;

            if (sync_id_index >= 0)
                decoder_context->video_stream_index = sync_id_index;
        }
    } else if (params && (params->n_audio == 1) &&
            (params->audio_index[0] < decoder_context->format_context->nb_streams)) {
        decoder_context->audio_stream_index[0] = params->audio_index[0];
        decoder_context->n_audio = 1;

    }
    elv_dbg("prepare_decoder xc_type=%d, video_stream_index=%d, audio_stream_index=%d, n_audio=%d, nb_streams=%d, url=%s",
        params ? params->xc_type : 0,
        decoder_context->video_stream_index,
        decoder_context->audio_stream_index[decoder_context->n_audio-1],
        decoder_context->n_audio,
        decoder_context->format_context->nb_streams,
        url);

    dump_decoder(inctx->url, decoder_context);

    /*
     * If params->force_equal_fduration is set, then initialize decoder_context->frame_duration.
     * This only applies to transcoding frames with format fmp4-segment (creating mezzanines).
     * If decoder_context->frame_duration is initialized (>0), then all the decoded frames would have
     * a frame duration equal to decoder_context->frame_duration before filtering/encoding.
     * (This actually changes the PTS of a decoded frame so that the frame has a distance equal to
     * decoder_context->frame_duration from previous frame)
     * For video we have to become sure the calculation has no decimal, otherwise the video and audio would drift.
     */
    if (params && params->force_equal_fduration && !strcmp(params->format, "fmp4-segment")) {
        if (params->xc_type & xc_video) {
            if (decoder_context->format_context->streams[decoder_context->video_stream_index]->r_frame_rate.num == 0 ||
            (decoder_context->stream[decoder_context->video_stream_index]->time_base.den *
            decoder_context->format_context->streams[decoder_context->video_stream_index]->r_frame_rate.den %
            decoder_context->format_context->streams[decoder_context->video_stream_index]->r_frame_rate.num != 0)) {
                elv_err("Can not force equal frame duration, timebase=%d, frame_rate=%d/%d, url=%s",
                    decoder_context->stream[decoder_context->video_stream_index]->time_base.den,
                    decoder_context->format_context->streams[decoder_context->video_stream_index]->r_frame_rate.den,
                    decoder_context->format_context->streams[decoder_context->video_stream_index]->r_frame_rate.num,
                    url);
                return eav_timebase;
            }
            decoder_context->frame_duration = decoder_context->stream[decoder_context->video_stream_index]->time_base.den *
                decoder_context->format_context->streams[decoder_context->video_stream_index]->r_frame_rate.den /
                decoder_context->format_context->streams[decoder_context->video_stream_index]->r_frame_rate.num;
            elv_dbg("SET VIDEO FRAME DURATION, timebase=%d, frame_rate.den=%d, frame_rate.num=%d, duration=%d",
                decoder_context->stream[decoder_context->video_stream_index]->time_base.den,
                decoder_context->format_context->streams[decoder_context->video_stream_index]->r_frame_rate.den,
                decoder_context->format_context->streams[decoder_context->video_stream_index]->r_frame_rate.num,
                decoder_context->frame_duration);
        }
        /* PENDING(RM) Do we need this for audio? Because audio is based on resampling, it doesn't work like video. */
    }

    /* Reconcile video stream color metadata here - used for video buffer source filter and fixing frame color */
    if (decoder_context->video_stream_index >= 0)
        reconcile_decoder_video_color(decoder_context, decoder_context->video_stream_index, url);

    return 0;
}

static int
set_encoder_options(
    coderctx_t *encoder_context,
    coderctx_t *decoder_context,
    xcparams_t *params,
    int stream_index,
    int timebase)
{
    int i;

    if (timebase <= 0) {
        elv_err("Setting encoder options failed, invalid timebase=%d (check encoding params), url=%s",
            timebase, params->url);
        return eav_timebase;
    }

    /*
     * - frag_every_frame - necessary for low-latency playout (eg. LL-HLS) (could use frag_keyframe for regular HLS/DASH)
     * - empty_moov - moov atom at beginning for progressive playback (needed for fMP4 init segment)
     * - default_base_moof: omit base-data-offset in moof (simplifies segment parsing, CMAF-friendly)
     * - delay_moov: process the initial packets from all streams before writing the moov atom; required by the AC3 codec
     *
     * Note 'faststart' is not needed for segmented playout (HLS/DASH). Only used for progessive playout of mp4/mov files.
     */
    #define FRAG_OPTS "+frag_every_frame+empty_moov+default_base_moof"
    #define FRAG_OPTS_DELAY "+frag_every_frame+empty_moov+default_base_moof+delay_moov"
    /* write_colr forces the MP4 muxer to emit a 'colr' nclx box even when only
     * color_range is set (primaries/trc/space UNSPECIFIED). Without it the muxer
     * skips the box and the range is lost. */
    #define FRAG_OPTS_COLR FRAG_OPTS "+write_colr"

    /* Force the 'colr' box whenever any color field is worth preserving.
     * The muxer's default gate requires all three of primaries+trc+space to be
     * non-UNSPECIFIED, which drops range-only (or other partial) color info. */
    int write_colr = 0;
    if (stream_index == decoder_context->video_stream_index && decoder_context->stream[stream_index]) {
        AVCodecParameters *src = decoder_context->stream[stream_index]->codecpar;
        write_colr = src->color_range     != AVCOL_RANGE_UNSPECIFIED ||
                     src->color_primaries != AVCOL_PRI_UNSPECIFIED   ||
                     src->color_trc       != AVCOL_TRC_UNSPECIFIED   ||
                     src->color_space     != AVCOL_SPC_UNSPECIFIED;
    }

    if (!strcmp(params->format, "fmp4")) {
        if (stream_index == decoder_context->video_stream_index) {
            const char *opts = write_colr ? FRAG_OPTS_COLR : FRAG_OPTS;
            elv_dbg("set_encoder_options, fmp4 video, stream_index=%d, movflags=%s", stream_index, opts);
            av_opt_set(encoder_context->format_context->priv_data, "movflags", opts, 0);
        }
        if ((i = selected_decoded_audio(decoder_context, stream_index)) >= 0) {
            if ((params->ecodec2 && (!strcmp(params->ecodec2, "ac3") || !strcmp(params->ecodec2, "eac3")))) {
                elv_dbg("set_encoder_options, fmp4 audio, ac3/eac3, stream_index=%d, movflags="FRAG_OPTS_DELAY, stream_index);
                av_opt_set(encoder_context->format_context2[i]->priv_data, "movflags", FRAG_OPTS_DELAY, 0);
            } else {
                elv_dbg("set_encoder_options, fmp4 audio, stream_index=%d, movflags="FRAG_OPTS, stream_index);
                av_opt_set(encoder_context->format_context2[i]->priv_data, "movflags", FRAG_OPTS, 0);
            }
        }
    }

    // Segment duration (in ts) - notice it is set on the format context not codec
    if (params->audio_seg_duration_ts > 0 && (!strcmp(params->format, "dash") || !strcmp(params->format, "hls"))) {
        if ((i = selected_decoded_audio(decoder_context, stream_index)) >= 0)
            av_opt_set_int(encoder_context->format_context2[i]->priv_data, "seg_duration_ts", params->audio_seg_duration_ts,
                AV_OPT_FLAG_ENCODING_PARAM | AV_OPT_SEARCH_CHILDREN);
    }

    if (params->video_seg_duration_ts > 0 && (!strcmp(params->format, "dash") || !strcmp(params->format, "hls"))) {
        if (stream_index == decoder_context->video_stream_index)
            av_opt_set_int(encoder_context->format_context->priv_data, "seg_duration_ts", params->video_seg_duration_ts,
                AV_OPT_FLAG_ENCODING_PARAM | AV_OPT_SEARCH_CHILDREN);
    }

    if ((i = selected_decoded_audio(decoder_context, stream_index)) >= 0) {
        if (!(params->xc_type & xc_audio)) {
            elv_err("Failed to set audio encoder options, stream_index=%d, xc_type=%d, url=%s",
                stream_index, params->xc_type, params->url);
            return eav_param;
        }
        av_opt_set_int(encoder_context->format_context2[i]->priv_data, "start_fragment_index", params->start_fragment_index,
            AV_OPT_FLAG_ENCODING_PARAM | AV_OPT_SEARCH_CHILDREN);
        av_opt_set(encoder_context->format_context2[i]->priv_data, "start_segment", params->start_segment_str, 0);
    }

    if (stream_index == decoder_context->video_stream_index) {
        if (!(params->xc_type & xc_video)) {
            elv_err("Failed to set video encoder options, stream_index=%d, xc_type=%d, url=%s",
                stream_index, params->xc_type, params->url);
            return eav_param;
        }
        av_opt_set_int(encoder_context->format_context->priv_data, "start_fragment_index", params->start_fragment_index,
            AV_OPT_FLAG_ENCODING_PARAM | AV_OPT_SEARCH_CHILDREN);
        av_opt_set(encoder_context->format_context->priv_data, "start_segment", params->start_segment_str, 0);

        if (is_bypass_bframes(decoder_context, params, stream_index)) {
            int rc = av_opt_set_int(encoder_context->format_context->priv_data, "avpipe_bypass_bframes", 1,
                AV_OPT_FLAG_ENCODING_PARAM | AV_OPT_SEARCH_CHILDREN);
            if (rc < 0) {
                elv_err("Failed to set DASH muxer option avpipe_bypass_bframes, rc=%d, url=%s", rc, params->url);
                return eav_param;
            }
        }
    }

    if (!strcmp(params->format, "fmp4-segment") || !strcmp(params->format, "segment")) {
        int64_t seg_duration_ts = 0;
        float seg_duration = 0;
        /* Precalculate seg_duration_ts based on seg_duration if seg_duration is set */
        if (params->seg_duration) {
            seg_duration = atof(params->seg_duration);
            if (stream_index == decoder_context->video_stream_index)
                timebase = calc_timebase(params, 1, timebase);
            seg_duration_ts = seg_duration * timebase;
        }
        if ((i = selected_decoded_audio(decoder_context, stream_index)) >= 0) {
            if (params->audio_seg_duration_ts > 0)
                seg_duration_ts = params->audio_seg_duration_ts;
            av_opt_set_int(encoder_context->format_context2[i]->priv_data, "segment_duration_ts", seg_duration_ts, 0);
            /* If audio_seg_duration_ts is not set, set it now */
            if (params->audio_seg_duration_ts <= 0)
                params->audio_seg_duration_ts = seg_duration_ts;
            elv_dbg("setting \"fmp4-segment\" audio segment_time to %s, seg_duration_ts=%"PRId64", url=%s",
                params->seg_duration, seg_duration_ts, params->url);
            av_opt_set(encoder_context->format_context2[i]->priv_data, "reset_timestamps", "on", 0);
        }
        if (stream_index == decoder_context->video_stream_index) {
            if (params->video_seg_duration_ts > 0)
                seg_duration_ts = params->video_seg_duration_ts;
            av_opt_set_int(encoder_context->format_context->priv_data, "segment_duration_ts", seg_duration_ts, 0);
            /* If video_seg_duration_ts is not set, set it now */
            if (params->video_seg_duration_ts <= 0)
                params->video_seg_duration_ts = seg_duration_ts;
            elv_dbg("setting \"fmp4-segment\" video segment_time to %s, seg_duration_ts=%"PRId64", url=%s",
                params->seg_duration, seg_duration_ts, params->url);
            av_opt_set(encoder_context->format_context->priv_data, "reset_timestamps", "on", 0);
        }

        if (!strcmp(params->format, "fmp4-segment")) {
            if ((i = selected_decoded_audio(decoder_context, stream_index)) >= 0) {
                if ((params->ecodec2 && (!strcmp(params->ecodec2, "ac3") || !strcmp(params->ecodec2, "eac3")))) {
                    elv_dbg("set_encoder_options, fmp4-segment audio, ac3/eac3, stream_index=%d, movflags="FRAG_OPTS_DELAY, stream_index);
                    av_opt_set(encoder_context->format_context2[i]->priv_data, "segment_format_options", "movflags="FRAG_OPTS_DELAY, 0);
                } else {
                    elv_dbg("set_encoder_options, fmp4-segment audio, stream_index=%d, movflags="FRAG_OPTS, stream_index);
                    av_opt_set(encoder_context->format_context2[i]->priv_data, "segment_format_options", "movflags="FRAG_OPTS, 0);
                }
            }
            if (stream_index == decoder_context->video_stream_index) {
                const char *seg_opts = write_colr ? "movflags="FRAG_OPTS_COLR : "movflags="FRAG_OPTS;
                elv_dbg("set_encoder_options, fmp4-segment video, stream_index=%d, %s", stream_index, seg_opts);
                av_opt_set(encoder_context->format_context->priv_data, "segment_format_options", seg_opts, 0);
            }
        }
    }

    return 0;
}

/*
 * AVCodecContext.refs is read by every encoder wrapper. What reaches the SPS:
 *   libx264 (encoder/set.c): num_ref_frames = max_dec_frame_buffering
 *       = MAX(refs, 1 + num_reorder_frames, pyramid ? 4 : 1, dpb_size),
 *       i.e. refs for avpipe's bframes=0 encodes.
 *   libx265 (encoder/level.cpp): maxDecPicBuffering = MIN(MAX_NUM_REF,
 *       MAX(numReorderPics + 2, refs) + 1), so sps_max_dec_pic_buffering_minus1
 *       is refs once refs >= 2.
 * Other encoders are unverified, hence the warning.
 */
static void
set_video_refs(
    AVCodecContext *encoder_codec_context,
    xcparams_t *params)
{
    if (params->video_refs <= 0)
        return;

    encoder_codec_context->refs = params->video_refs;

    if (strcmp(params->ecodec, "libx264") && strcmp(params->ecodec, "libx265")) {
        elv_warn("video_refs=%d applied to %s - only libx264 and libx265 are verified to carry it into the SPS, url=%s",
            params->video_refs, params->ecodec, params->url);
    } else {
        elv_dbg("video_refs set from params refs=%d ecodec=%s url=%s",
            params->video_refs, params->ecodec, params->url);
    }
}

/*
 * Set H264 specific params profile, and level based on encoding height.
 * Called only from prepare_video_encoder, which has already validated that
 * video_stream_index >= 0 and that decoder_context->stream[index] and
 * encoder_context->codec_context[index] are non-NULL.
 */
static void
set_h264_params(
    coderctx_t *encoder_context,
    coderctx_t *decoder_context,
    xcparams_t *params)
{
    int index = decoder_context->video_stream_index;
    AVCodecContext *encoder_codec_context = encoder_context->codec_context[index];
    int framerate = 0;

    if (avpipe_h264_profile(params->profile) > 0) {
        /* If there is a valid parameter for profile use it */
        encoder_codec_context->profile = avpipe_h264_profile(params->profile);
    } else {
        /* Codec level and profile must be set correctly per H264 spec */
        encoder_codec_context->profile = avpipe_h264_guess_profile(params->bitdepth,
            encoder_codec_context->width, encoder_codec_context->height);
    }

    if (encoder_codec_context->framerate.den != 0)
        framerate = encoder_codec_context->framerate.num/encoder_codec_context->framerate.den;

    if (params->level > 0) {
        encoder_codec_context->level = params->level;
    } else {
        encoder_codec_context->level = avpipe_h264_guess_level(
                                                encoder_codec_context->profile,
                                                encoder_codec_context->bit_rate,
                                                framerate,
                                                encoder_codec_context->width,
                                                encoder_codec_context->height);
    }

    char x264_params[128];
    int off = snprintf(x264_params, sizeof(x264_params), "stitchable=1");
    if (params->video_layout == video_layout_sbs)
        off += snprintf(x264_params + off, sizeof(x264_params) - off,
            ":frame-packing=%d", video_layout_sbs);
    /* Color metadata (range/primaries/trc/matrix) is already set on the encoder
     * context by copy_source_color_to_output(), so no x264-params fullrange option is needed. */
    av_opt_set(encoder_codec_context->priv_data, "x264-params", x264_params, 0);
}

/*
 * Set H265 specific params profile, and level based on encoding height.
 * Called only from prepare_video_encoder, which has already validated that
 * video_stream_index >= 0 and that decoder_context->stream[index] and
 * encoder_context->codec_context[index] are non-NULL.
 */
static int
set_h265_params(
    coderctx_t *encoder_context,
    coderctx_t *decoder_context,
    xcparams_t *params,
    const hdr10_metadata_t *hdr10_metadata)
{
    int index = decoder_context->video_stream_index;
    int rc;
    AVCodecContext *encoder_codec_context = encoder_context->codec_context[index];

    /*
     * The Main profile allows for a bit depth of 8-bits per sample with 4:2:0 chroma sampling,
     * which is the most common type of video used with consumer devices
     * For HDR10 we need MAIN 10 that supports 10 bit profile.
     */
    if (hdr10_metadata->enabled) {
        av_opt_set(encoder_codec_context->priv_data, "profile", "main10", 0);
    } else if (params->profile != NULL && strlen(params->profile) > 0) {
        /* Can be only main or main10 profiles */
        av_opt_set(encoder_codec_context->priv_data, "profile", params->profile, 0);
    } else if (params->bitdepth == 8) {
        av_opt_set(encoder_codec_context->priv_data, "profile", "main", 0);
    } else if (params->bitdepth == 10) {
        av_opt_set(encoder_codec_context->priv_data, "profile", "main10", 0);
    } else if (params->bitdepth == 12) {
        av_opt_set(encoder_codec_context->priv_data, "profile", "main12", 0);
    }

    if (params->preserve_dolby_vision) {
        rc = av_opt_set_int(encoder_codec_context->priv_data, "dolbyvision", 1, 0);
        if (rc < 0) {
            elv_err("Failed to enable Dolby Vision preservation, err=%s (%d), url=%s",
                av_err2str(rc), rc, params->url);
            return eav_param;
        }
    }

    /* Build x265-params as a single colon-separated string */
    char x265_params[512] = {0};
    size_t off = 0;

    /* avpipe_codec has already attached common container side data.
     * libx265 also needs its private options to emit HDR10 SEI/VUI. */
    if (hdr10_metadata->enabled) {
        off += snprintf(x265_params + off, sizeof(x265_params) - off,
            "hdr10=1:hdr10-opt=1:repeat-headers=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc");
        if (hdr10_metadata->master_display[0] != '\0') {
            rc = av_opt_set(encoder_codec_context->priv_data, "master-display",
                            hdr10_metadata->master_display, 0);
            if (rc < 0) {
                elv_err("Failed to set libx265 master-display, err=%s (%d), url=%s",
                    av_err2str(rc), rc, params->url);
                return eav_param;
            }
        }
        if (hdr10_metadata->max_cll[0] != '\0') {
            rc = av_opt_set(encoder_codec_context->priv_data, "max-cll",
                            hdr10_metadata->max_cll, 0);
            if (rc < 0) {
                elv_err("Failed to set libx265 max-cll, err=%s (%d), url=%s",
                    av_err2str(rc), rc, params->url);
                return eav_param;
            }
        }
    }

    /* Stereoscopic frame packing (HEVC SEI: Frame Packing Arrangement SEI) */
    if (params->video_layout == video_layout_sbs) {
        off += snprintf(x265_params + off, sizeof(x265_params) - off,
            "%sframe-packing=%d", off > 0 ? ":" : "", video_layout_sbs);
    }

    /* Explicitly signal color range in the SPS VUI for both SDR and HDR.
     * Without this, libx265 doesn't write the range to the VUI even when
     * AVCodecContext.color_range is set, so probes of the output get UNSPECIFIED.
     * Prefer the encoder's range (may have been forced above for HDR) over the
     * source decoder's range. */
    enum AVColorRange cr = encoder_codec_context->color_range != AVCOL_RANGE_UNSPECIFIED
        ? encoder_codec_context->color_range
        : decoder_context->stream[index]->codecpar->color_range;
    if (cr != AVCOL_RANGE_UNSPECIFIED) {
        off += snprintf(x265_params + off, sizeof(x265_params) - off,
            "%srange=%s", off > 0 ? ":" : "",
            cr == AVCOL_RANGE_JPEG ? "full" : "limited");
    }

    /*
     * libx265 does not read AVCodecContext.level, so the level goes through
     * x265-params. params->level uses HEVC's native units (30x the level number,
     * 4.1 -> 123), the value Probe reports; x265's level-idc is 10x, so divide by 3.
     *
     * Without a level, x265 chooses one from the resolution, frame rate, bitrate and
     * DPB size - so a re-encode can end up declaring a different level than the init
     * segment it has to play against (more refs means a bigger DPB, which can push it
     * up). With a level, x265 keeps that level and lowers the reference count if it
     * does not fit, logging "Lowering max references ... to meet level requirement".
     *
     * Don't want to fail previously un-validated profiles, so an unsupported combination
     * is dropped with a warning and x265 will pick the level.
     */
    if (params->level > 0) {
        double fps = encoder_codec_context->framerate.den > 0
            ? av_q2d(encoder_codec_context->framerate) : 0;
        if (avpipe_hevc_level_fits(params->level, encoder_codec_context->width,
                encoder_codec_context->height, fps) == 0) {
            elv_warn("Ignoring level %d for libx265 - %dx%d at %.3g fps does not fit HEVC level %d.%d; "
                "x265 picks the level, url=%s",
                params->level, encoder_codec_context->width, encoder_codec_context->height, fps,
                params->level / 30, (params->level % 30) / 3, params->url);
        } else {
            off += snprintf(x265_params + off, sizeof(x265_params) - off,
                "%slevel-idc=%d", off > 0 ? ":" : "", params->level / 3);
        }
    }

    if (off > 0)
        av_opt_set(encoder_codec_context->priv_data, "x265-params", x265_params, 0);

    /* Set the number of bframes to 0 and avoid having bframes */
    av_opt_set_int(encoder_codec_context->priv_data, "bframes", 0, 0);

    return 0;
}

static void
set_netint_h264_params(
    coderctx_t *encoder_context,
    coderctx_t *decoder_context,
    xcparams_t *params)
{
    char enc_params[256];
    int index = decoder_context->video_stream_index;
    AVCodecContext *encoder_codec_context = encoder_context->codec_context[index];
    AVStream *s = decoder_context->stream[decoder_context->video_stream_index];
    AVRational frame_rate = params->deinterlace != dif_none
        ? encoder_codec_context->framerate : s->avg_frame_rate;
    int max_frame_size = 1554000; /* Some constant that is big enough for most of the cases */

    if (s->codecpar)
        max_frame_size = (s->codecpar->width * s->codecpar->height)/2;

    if (params->force_keyint > 0) {
        if (!strcmp(params->ecodec, "h264_ni_quadra_enc"))
            /* gopPresetIdx=9 is recommended by Netint when encoding using h264_ni_quadra_enc */
            sprintf(enc_params, "gopPresetIdx=9:lowDelay=1:frameRate=%d:frameRateDenom=%d:intraPeriod=%d:maxFrameSize=%d",
                frame_rate.num, frame_rate.den, params->force_keyint, max_frame_size);
        else
            sprintf(enc_params, "gopPresetIdx=2:lowDelay=1:frameRate=%d:frameRateDenom=%d:intraPeriod=%d",
                frame_rate.num, frame_rate.den, params->force_keyint);
    } else {
        if (!strcmp(params->ecodec, "h264_ni_quadra_enc"))
            sprintf(enc_params, "gopPresetIdx=9:lowDelay=1:frameRate=%d:frameRateDenom=%d:maxFrameSize=%d",
                frame_rate.num, frame_rate.den, max_frame_size);
        else
            sprintf(enc_params, "gopPresetIdx=2:lowDelay=1:frameRate=%d:frameRateDenom=%d",
                frame_rate.num, frame_rate.den);
    }
    elv_dbg("set_netint_h264_params encoding params=%s, url=%s", enc_params, params->url);
    av_opt_set(encoder_codec_context->priv_data, "xcoder-params", enc_params, 0);
}

static void
set_netint_h265_params(
    coderctx_t *encoder_context,
    coderctx_t *decoder_context,
    xcparams_t *params)
{
    char enc_params[256];
    int profile;
    int index = decoder_context->video_stream_index;
    AVCodecContext *encoder_codec_context = encoder_context->codec_context[index];
    AVStream *s = decoder_context->stream[decoder_context->video_stream_index];
    AVRational frame_rate = params->deinterlace != dif_none
        ? encoder_codec_context->framerate : s->avg_frame_rate;

    /*
     * netint only supports bitdepth of 8 and 10 for h265.
     * 1 = profile main, for bitdepth 8
     * 2 = profile main10, for bitdepth 10
     */
    if (params->bitdepth == 8)
        profile = 1;
    else
        profile = 2;
    sprintf(enc_params, "gopPresetIdx=2:lowDelay=1:profile=%d:frameRate=%d:frameRateDenom=%d",
        profile, frame_rate.num, frame_rate.den);
    elv_dbg("set_netint_h265_params encoding params=%s, url=%s", enc_params, params->url);
    av_opt_set(encoder_codec_context->priv_data, "xcoder-params", enc_params, 0);
}

/* Borrowed from libavcodec/nvenc.h since it is not exposed */
enum {
    PRESET_DEFAULT = 0,
    PRESET_SLOW,
    PRESET_MEDIUM,
    PRESET_FAST,
    PRESET_HP,
    PRESET_HQ,
    PRESET_BD ,
    PRESET_LOW_LATENCY_DEFAULT ,
    PRESET_LOW_LATENCY_HQ ,
    PRESET_LOW_LATENCY_HP,
    PRESET_LOSSLESS_DEFAULT, // lossless presets must be the last ones
    PRESET_LOSSLESS_HP,
};

static const char *
normalize_nvidia_preset(
    const char *preset)
{
    if (!preset || preset[0] == '\0' || !strcmp(preset, "medium"))
        return "p4";
    if (!strcmp(preset, "p1") || !strcmp(preset, "p2") ||
        !strcmp(preset, "p3") || !strcmp(preset, "p4") ||
        !strcmp(preset, "p5") || !strcmp(preset, "p6") ||
        !strcmp(preset, "p7"))
        return preset;
    if (!strcmp(preset, "ultrafast") || !strcmp(preset, "superfast"))
        return "p1";
    if (!strcmp(preset, "veryfast") || !strcmp(preset, "faster"))
        return "p2";
    if (!strcmp(preset, "fast"))
        return "p3";
    if (!strcmp(preset, "slow"))
        return "p5";
    if (!strcmp(preset, "slower"))
        return "p6";
    if (!strcmp(preset, "veryslow"))
        return "p7";
    return NULL;
}

static int
set_nvidia_quality_params(
    AVCodecContext *encoder_codec_context,
    xcparams_t *params)
{
    const char *preset = normalize_nvidia_preset(params->preset);
    int rc;

    if (!preset) {
        elv_err("Invalid NVIDIA preset=%s; expected p1-p7 or an x26x speed preset, url=%s",
            params->preset ? params->preset : "", params->url);
        return eav_param;
    }

    rc = av_opt_set(encoder_codec_context->priv_data, "preset", preset, 0); // Valid: p1-p7
    if (rc < 0) {
        elv_err("Failed to set NVIDIA preset=%s, err=%s (%d), url=%s",
            preset, av_err2str(rc), rc, params->url);
        return eav_param;
    }
    rc = av_opt_set(encoder_codec_context->priv_data, "tune", "hq", 0);
    if (rc < 0) {
        elv_err("Failed to set NVIDIA tune=hq, err=%s (%d), url=%s",
            av_err2str(rc), rc, params->url);
        return eav_param;
    }

    if (!strcmp(preset, "p6") || !strcmp(preset, "p7")) {
        av_opt_set(encoder_codec_context->priv_data, "spatial_aq", "on", 0);
        av_opt_set(encoder_codec_context->priv_data, "temporal_aq", "on", 0);
    }

    elv_log("NVIDIA preset requested=%s normalized=%s, url=%s",
        params->preset ? params->preset : "", preset, params->url);
    return eav_success;
}

static int
set_nvidia_h264_params(
    coderctx_t *encoder_context,
    coderctx_t *decoder_context,
    xcparams_t *params)
{
    int index = decoder_context->video_stream_index;
    AVCodecContext *encoder_codec_context = encoder_context->codec_context[index];

    av_opt_set(encoder_codec_context->priv_data, "forced-idr", "on", 0);

    if (params->gpu_index >= 0)
        av_opt_set_int(encoder_codec_context->priv_data, "gpu", params->gpu_index, 0);

    if (params->profile != NULL && strlen(params->profile) > 0) {
        av_opt_set(encoder_codec_context->priv_data, "profile", params->profile, 0);
    }

/*
    For nvidia let the encoder to pick the level, in some cases level is different from h264 encoder and
    avpipe_h264_guess_level() function would not pick the right level for nvidia.

    if (encoder_codec_context->framerate.den != 0)
        framerate = encoder_codec_context->framerate.num/encoder_codec_context->framerate.den;

    encoder_codec_context->level = avpipe_h264_guess_level(
                                                encoder_codec_context->profile,
                                                encoder_codec_context->bit_rate,
                                                framerate,
                                                encoder_codec_context->width,
                                                encoder_codec_context->height);
    av_opt_set_int(encoder_codec_context->priv_data, "level", encoder_codec_context->level, 0);
*/

    if (set_nvidia_quality_params(encoder_codec_context, params) != eav_success)
        return eav_param;

    /*
     * We might want to set one of the following options in future:
     *
     * av_opt_set(encoder_codec_context->priv_data, "bluray-compat", "on", 0);
     * av_opt_set(encoder_codec_context->priv_data, "strict_gop", "on", 0);
     * av_opt_set(encoder_codec_context->priv_data, "b_adapt", "off", 0);
     * av_opt_set(encoder_codec_context->priv_data, "nonref_p", "on", 0);
     * av_opt_set(encoder_codec_context->priv_data, "2pass", "on", 0);
     *
     * Constant quantization parameter rate control method
     * av_opt_set_int(encoder_codec_context->priv_data, "qp", 15, 0);
     * av_opt_set_int(encoder_codec_context->priv_data, "init_qpB", 20, 0);
     * av_opt_set_int(encoder_codec_context->priv_data, "init_qpP", 20, 0);
     * av_opt_set_int(encoder_codec_context->priv_data, "init_qpI", 20, 0);

     * char level[10];
     * sprintf(level, "%d.", 15);
     * av_opt_set(encoder_codec_context->priv_data, "cq", level, 0);
     */
    return eav_success;
}

static int
set_nvidia_hevc_params(
    coderctx_t *encoder_context,
    coderctx_t *decoder_context,
    xcparams_t *params,
    const hdr10_metadata_t *hdr10_metadata)
{
    int index = decoder_context->video_stream_index;
    AVCodecContext *encoder_codec_context = encoder_context->codec_context[index];

    av_opt_set(encoder_codec_context->priv_data, "forced-idr", "on", 0);

    if (params->gpu_index >= 0)
        av_opt_set_int(encoder_codec_context->priv_data, "gpu", params->gpu_index, 0);

    if (hdr10_metadata->enabled) {
        av_opt_set(encoder_codec_context->priv_data, "profile", "main10", 0);
        av_opt_set(encoder_codec_context->priv_data, "tier", "high", 0);
    } else {
        if (params->profile != NULL && params->profile[0] != '\0') {
            av_opt_set(encoder_codec_context->priv_data, "profile", params->profile, 0);
        } else if (params->bitdepth == 8) {
            av_opt_set(encoder_codec_context->priv_data, "profile", "main", 0);
            av_opt_set(encoder_codec_context->priv_data, "tier", "high", 0);
        } else if (params->bitdepth >= 10) {
            av_opt_set(encoder_codec_context->priv_data, "profile", "main10", 0);
            av_opt_set(encoder_codec_context->priv_data, "tier", "high", 0);
        }
    }

    return set_nvidia_quality_params(encoder_codec_context, params);
}

static int
set_pixel_fmt(
    AVCodecContext *encoder_codec_context,
    xcparams_t *params)
{
    if (encoder_codec_context->codec_id == AV_CODEC_ID_MJPEG) {
        //                               AV_PIX_FMT_YUV420P does not work
        encoder_codec_context->pix_fmt = AV_PIX_FMT_YUVJ420P;
        return 0;
    }

    /* Using the spec in https://en.wikipedia.org/wiki/High_Efficiency_Video_Coding */
    switch (params->bitdepth) {
    case 8:
        encoder_codec_context->pix_fmt = AV_PIX_FMT_YUV420P;
        break;
    case 10:
        /* NVENC accepts semiplanar p010le for HEVC Main10, while software
         * encoders use planar yuv420p10le. */
        encoder_codec_context->pix_fmt = !strcmp(params->ecodec, "hevc_nvenc") ?
            AV_PIX_FMT_P010 : AV_PIX_FMT_YUV420P10LE;
        break;
    case 12:
        if (!strcmp(params->ecodec, "libx265")) {
            /* AV_PIX_FMT_YUV422P12LE: 24bpp, (1 Cr & Cb sample per 2x1 Y samples), little-endian */
            //encoder_codec_context->pix_fmt = AV_PIX_FMT_YUV422P12LE;
            encoder_codec_context->pix_fmt = AV_PIX_FMT_YUV420P12LE;
            break;
        }

        /* x264 doesn't support 12 bitdepth pixel format */
    default:
        elv_err("Invalid bitdepth=%d, url=%s", params->bitdepth, params->url);
        return eav_param;
    }

    return 0;
}

static int
prepare_video_encoder(
    coderctx_t *encoder_context,
    coderctx_t *decoder_context,
    xcparams_t *params)
{
    int rc = 0;
    int index = decoder_context->video_stream_index;
    hdr10_metadata_t hdr10_metadata = {0};

    if (index < 0) {
        elv_dbg("No video stream detected by decoder.");
        return eav_stream_index;
    }

    encoder_context->video_stream_index = index;
    encoder_context->video_last_dts = AV_NOPTS_VALUE;
    encoder_context->stream[index] = avformat_new_stream(encoder_context->format_context, NULL);
    encoder_context->codec[index] = avcodec_find_encoder_by_name(params->ecodec);

    /* Custom output buffer */
    encoder_context->format_context->io_open = elv_io_open;
    encoder_context->format_context->io_close2 = elv_io_close;

    if (!encoder_context->codec[index]) {
        elv_err("could not find the proper codec");
        return eav_codec_context;
    }
    elv_log("Found encoder index=%d, %s", index, params->ecodec);

    /*
     * PENDING(SS) WIP hack to force bypass transcode for MV-HEVC inputs.
     *
     * Image extraction is exempt: it must decode and encode to images, and
     * bypass would instead write compressed HEVC packets as the "images". The
     * HEVC decoder outputs only the base view by default, which is what a
     * thumbnail needs, so video_layout is irrelevant there.
     */
    if (is_mvhevc(decoder_context->stream[index]) && !is_image_extraction(params)) {
        if (params->video_layout != video_layout_mvhevc) {
            elv_err("MV-HEVC input detected but video_layout is not mvhevc; set video_layout=%d, url=%s",
                video_layout_mvhevc, params->url);
            return eav_param;
        }
        if (!params->bypass_transcoding) {
            elv_warn("MV-HEVC input detected but bypass not set; forcing bypass_transcoding=1, url=%s", params->url);
        }
        params->bypass_transcoding = 1;
    }

    /*
     * Checked here rather than in check_params() so it also catches bypass
     * forced above: bypass would write compressed packets as the "images".
     */
    if (params->bypass_transcoding && is_image_extraction(params)) {
        elv_err("Incompatible params - image extraction requires transcoding (bypass must be disabled), url=%s",
            params->url);
        return eav_param;
    }

    if (params->bypass_transcoding) {
        AVStream *in_stream = decoder_context->stream[index];
        AVStream *out_stream = encoder_context->stream[index];
        AVCodecParameters *in_codecpar = in_stream->codecpar;

        rc = avcodec_parameters_copy(out_stream->codecpar, in_codecpar);
        if (rc < 0) {
            elv_err("BYPASS failed to copy codec parameters, url=%s", params->url);
            return eav_codec_param;
        }

        /* Copy any additional stream-level side data (e.g., stereo 3D info for MV-HEVC) */
        rc = copy_stream_side_data(out_stream, in_stream);
        if (rc < 0) {
            elv_err("BYPASS failed to copy stream side data, url=%s", params->url);
            return eav_codec_param;
        }

        /* Copy stream disposition flags (includes AV_DISPOSITION_MULTILAYER for MV-HEVC) */
        out_stream->disposition = in_stream->disposition;

        if (is_mvhevc(in_stream)) {
            elv_log("BYPASS MV-HEVC detected, profile=%d, url=%s", in_codecpar->profile, params->url);

            /* Ensure the multilayer disposition is set on the output stream (so MP4 muxer writes to lhvC atom) */
            out_stream->disposition |= AV_DISPOSITION_MULTILAYER;

            /* Tell/allow muxer to write 3d metadata (st3d, sv3d, vexu, eyes) */
             encoder_context->format_context->strict_std_compliance = FF_COMPLIANCE_UNOFFICIAL;
        }

        if (is_dovi(in_stream)) {
            elv_log("BYPASS Dolby Vision detected, url=%s", params->url);
            /* Allow muxer to write dvvC/dvwC box (requires unofficial compliance) */
            encoder_context->format_context->strict_std_compliance = FF_COMPLIANCE_UNOFFICIAL;
        }

        /* Set output stream timebase when bypass encoding */
        if (params->video_time_base > 0)
            out_stream->time_base = (AVRational) {1, params->video_time_base};
        else
            out_stream->time_base = in_stream->time_base;

        out_stream->avg_frame_rate = decoder_context->format_context->streams[decoder_context->video_stream_index]->avg_frame_rate;

        /* Preserve codec_tag for HEVC to keep hvc1/hev1 tag (needed for MV-HEVC) */
        if (in_codecpar->codec_id == AV_CODEC_ID_HEVC)
            out_stream->codecpar->codec_tag = in_codecpar->codec_tag;
        else
            out_stream->codecpar->codec_tag = 0;

        rc = set_encoder_options(encoder_context, decoder_context, params, decoder_context->video_stream_index,
            out_stream->time_base.den);
        if (rc < 0) {
            elv_err("Failed to set video encoder options with bypass, url=%s", params->url);
            return rc;
        }

        /* For DASH/HLS, inject BT.709 defaults when only color_range is set so
         * movenc writes the colr box (write_colr can't reach dashenc's inner contexts). */
        dash_synthesize_color_defaults(params, out_stream->codecpar);

        /* Bypass: codec params (including color metadata) were copied from the source stream
         * via avcodec_parameters_copy above, so the mp4 'colr' atom and any elementary stream
         * VUI signaling are passed through unchanged. */
        log_color_metadata("encode/bypass", index,
            out_stream->codecpar->color_primaries,
            out_stream->codecpar->color_trc,
            out_stream->codecpar->color_space,
            out_stream->codecpar->color_range,
            params->url);
        return 0;
    }

    encoder_context->codec_context[index] = avcodec_alloc_context3(encoder_context->codec[index]);
    if (!encoder_context->codec_context[index]) {
        elv_err("could not allocated memory for codec context");
        return eav_codec_context;
    }

    AVCodecContext *encoder_codec_context = encoder_context->codec_context[index];

    /* Set encoder parameters (directly in the coder context priv_data dictionary) */

    /* Added to fix/improve encoding quality of the first frame - PENDING(SSS) research */
    if ( params->crf_str && strlen(params->crf_str) > 0 ) {
        /* The 'crf' option may be overriden by rate control options - 'crf_max' is used as a safety net */
        av_opt_set(encoder_codec_context->priv_data, "crf", params->crf_str, AV_OPT_FLAG_ENCODING_PARAM | AV_OPT_SEARCH_CHILDREN);
        // av_opt_set(encoder_codec_context->priv_data, "crf_max", params->crf_str, AV_OPT_FLAG_ENCODING_PARAM | AV_OPT_SEARCH_CHILDREN);
    }

    /* NVENC presets are normalized and applied by the codec-specific setup. */
    if (params->preset && strlen(params->preset) > 0 &&
        strcmp(params->ecodec, "h264_nvenc") && strcmp(params->ecodec, "hevc_nvenc")) {
        av_opt_set(encoder_codec_context->priv_data, "preset", params->preset, AV_OPT_FLAG_ENCODING_PARAM | AV_OPT_SEARCH_CHILDREN);
    }

    // TODO: Add a parameter for b-frames instead of using format
    if (!strcmp(params->format, "fmp4-segment") || !strcmp(params->format, "fmp4") ||
        !strcmp(params->format, "dash") || !strcmp(params->format, "hls")) {
        encoder_codec_context->max_b_frames = 0;
    }

    set_video_refs(encoder_codec_context, params);

    if (params->force_keyint > 0) {
        encoder_codec_context->gop_size = params->force_keyint;
    }

    /* Set codec context parameters */
    encoder_codec_context->height = params->enc_height != -1 ? params->enc_height : decoder_context->codec_context[index]->height;
    encoder_codec_context->width = params->enc_width != -1 ? params->enc_width : decoder_context->codec_context[index]->width;

    /* If the rotation param is set to 90 or 270 degree then change width and hight */
    if (params->rotate == 90 || params->rotate == 270) {
        encoder_codec_context->height = params->enc_height != -1 ? params->enc_height : decoder_context->codec_context[index]->width;
        encoder_codec_context->width = params->enc_width != -1 ? params->enc_width : decoder_context->codec_context[index]->height;
    }
    /* If vertical crop is set, encoder width must match crop output */
    if (params->vertical) {
        encoder_codec_context->width = crop_calc_width(encoder_codec_context->height);
    }
    if (params->video_time_base > 0) {
        encoder_codec_context->time_base = (AVRational) {1, params->video_time_base};
    } else if (decoder_context->codec_context[index]->time_base.num > 0) {
        encoder_codec_context->time_base = decoder_context->codec_context[index]->time_base;
    } else {
        elv_err("Decoder video codec_context->time_base is not set (%d/%d), url=%s",
            decoder_context->codec_context[index]->time_base.num,
            decoder_context->codec_context[index]->time_base.den, params->url);
        return eav_codec_context;
    }

    encoder_codec_context->sample_aspect_ratio = decoder_context->codec_context[index]->sample_aspect_ratio;
    if (params->video_bitrate > 0)
        encoder_codec_context->bit_rate = params->video_bitrate;
    if (params->rc_buffer_size > 0)
        encoder_codec_context->rc_buffer_size = params->rc_buffer_size;
    if (params->rc_max_rate > 0)
        encoder_codec_context->rc_max_rate = params->rc_max_rate;

    encoder_codec_context->framerate = decoder_context->codec_context[index]->framerate;
    /* Might be safer to use av_guess_frame_rate when decoder framerate is not explicit:
     * encoder_codec_context->framerate = av_guess_frame_rate(
     *     decoder_context->format_context, decoder_context->stream[index], NULL);
     */
    if (params->deinterlace == dif_bwdif)
        encoder_codec_context->framerate = av_mul_q(encoder_codec_context->framerate, (AVRational){2, 1});

    if ((rc = check_video_timebase(encoder_codec_context, decoder_context, params)) != eav_success)
        return rc;

    // This needs to be set before open (ffmpeg samples have it wrong)
    if (encoder_context->format_context->oformat->flags & AVFMT_GLOBALHEADER) {
        encoder_codec_context->flags |= AV_CODEC_FLAG_GLOBAL_HEADER;
    }

    /* Enable hls playlist format if output format is set to "hls" */
    if (!strcmp(params->format, "hls"))
        av_opt_set(encoder_context->format_context->priv_data, "hls_playlist", "1", 0);

#if 0
    /*
     * This part is disabled to prevent having YUV422 as output if we have some videos with pixel format YUV422.
     * YUV422 pixel format has problem in playing on mac.
     */
    int found_pix_fmt = 0;
    int i;
    /* Search for input pixel format in list of encoder pixel formats. */
    const enum AVPixelFormat *supported_pix_fmts = NULL;
    if (avcodec_get_supported_config(NULL, encoder_context->codec[index],
            AV_CODEC_CONFIG_PIX_FORMAT, 0,
            (const void **)&supported_pix_fmts, NULL) >= 0 && supported_pix_fmts) {
        for (i = 0; supported_pix_fmts[i] >= 0; i++) {
            if (supported_pix_fmts[i] == decoder_context->codec_context[index]->pix_fmt)
                found_pix_fmt = 1;
        }
    }

    /* If the codec is nvenc, or format is fmp4-segment set pixel format to AV_PIX_FMT_YUV420P. */
    if (!strcmp(params->format, "fmp4-segment") || !strcmp(params->ecodec, "h264_nvenc"))
        encoder_codec_context->pix_fmt = AV_PIX_FMT_YUV420P;
    else if (found_pix_fmt)
        /* If encoder supports the input pixel format then keep it */
        encoder_codec_context->pix_fmt = decoder_context->codec_context[index]->pix_fmt;
    else
        /* otherwise set encoder pixel format to AV_PIX_FMT_YUV420P. */
        encoder_codec_context->pix_fmt = AV_PIX_FMT_YUV420P;
#endif
    /* Resolve and apply HDR10 once for both supported HEVC encoders. This must
     * precede pixel-format selection because HDR10 promotes the output to
     * 10-bit; encoder-specific setup below only supplies private options. */
    if (!strcmp(params->ecodec, "libx265") ||
        !strcmp(params->ecodec, "hevc_nvenc")) {
        rc = resolve_hdr10_metadata(decoder_context->stream[index],
                                    decoder_context->codec_context[index],
                                    params, &hdr10_metadata);
        if (rc != eav_success)
            return rc;
        rc = configure_hdr10_encoder_context(encoder_codec_context,
                                              params, &hdr10_metadata);
        if (rc != eav_success)
            return rc;
        if (hdr10_metadata.enabled)
            verify_hdr_source_color(decoder_context, params);
    }

    if ((rc = set_pixel_fmt(encoder_codec_context, params)) != eav_success)
        return rc;

    if (!strcmp(params->ecodec, "h264_nvenc")) {
        if ((rc = set_nvidia_h264_params(encoder_context, decoder_context, params)) != eav_success)
            return rc;
    }
    else if (!strcmp(params->ecodec, "hevc_nvenc")) {
        if ((rc = set_nvidia_hevc_params(encoder_context, decoder_context, params,
                                         &hdr10_metadata)) != eav_success)
            return rc;
    } else if (!strcmp(params->ecodec, "libx265")) {
        if ((rc = set_h265_params(encoder_context, decoder_context, params,
                                  &hdr10_metadata)) != eav_success)
            return rc;
    } else if (!strcmp(params->ecodec, "h264_ni_enc") || !strcmp(params->ecodec, "h264_ni_quadra_enc"))
        set_netint_h264_params(encoder_context, decoder_context, params);
    else if (!strcmp(params->ecodec, "h265_ni_enc"))
        set_netint_h265_params(encoder_context, decoder_context, params);
    else
        set_h264_params(encoder_context, decoder_context, params);

    /* Preserve source color metadata for non-HDR. The shared HDR path has
     * already applied canonical BT.2020/PQ signaling for either HEVC encoder. */
    int source_color_copied = 0;
    if (!hdr10_metadata.enabled) {
        copy_source_color_to_output(encoder_context, decoder_context);
        source_color_copied = 1;
    }

    elv_log("Output pixel_format=%s, codec=%s, profile=%d, level=%d, color_copied=%d",
        av_get_pix_fmt_name(encoder_codec_context->pix_fmt),
        params->ecodec,
        encoder_codec_context->profile,
        encoder_codec_context->level,
        source_color_copied);

    /* Set encoder options after setting all codec context parameters */
    rc = set_encoder_options(encoder_context, decoder_context, params, decoder_context->video_stream_index,
        encoder_codec_context->time_base.den);
    if (rc < 0) {
        elv_err("Failed to set video encoder options, url=%s", params->url);
        return rc;
    }

    /* Open video encoder (initialize the encoder codec_context[i] using given codec[i]). */
    if ((rc = avcodec_open2(encoder_context->codec_context[index], encoder_context->codec[index], NULL)) < 0) {
        elv_err("Could not open encoder for video, err=%d", rc);
        return eav_open_codec;
    }

    /* Set stream parameters after avcodec_open2() */
    if (avcodec_parameters_from_context(
            encoder_context->stream[index]->codecpar,
            encoder_context->codec_context[index]) < 0) {
        elv_err("could not copy encoder parameters to output stream");
        return eav_codec_param;
    }

    /* For DASH/HLS, inject BT.709 defaults when only color_range is set so
     * movenc writes the colr box (write_colr can't reach dashenc's inner contexts). */
    dash_synthesize_color_defaults(params, encoder_context->stream[index]->codecpar);

    log_color_metadata("encode", index,
        encoder_context->stream[index]->codecpar->color_primaries,
        encoder_context->stream[index]->codecpar->color_trc,
        encoder_context->stream[index]->codecpar->color_space,
        encoder_context->stream[index]->codecpar->color_range,
        params->url);

    /* For stereoscopic video - add AV_PKT_DATA_STEREO3D (stvi box) */
    if (params->video_layout == video_layout_sbs) {
        AVPacketSideData *sd = av_packet_side_data_new(
            &encoder_context->stream[index]->codecpar->coded_side_data,
            &encoder_context->stream[index]->codecpar->nb_coded_side_data,
            AV_PKT_DATA_STEREO3D, sizeof(AVStereo3D), 0);
        if (sd) {
            AVStereo3D *s3d = (AVStereo3D *)sd->data;
            memset(s3d, 0, sizeof(*s3d));
            s3d->type = AV_STEREO3D_SIDEBYSIDE;
            /* view=PACKED + no flags: left view in left half, right view in right half */
            s3d->view = AV_STEREO3D_VIEW_PACKED;
        } else {
            elv_warn("Failed to attach stereo3d side data to output stream");
        }
    }

    encoder_context->stream[index]->time_base = encoder_codec_context->time_base;
    encoder_context->stream[index]->avg_frame_rate = decoder_context->stream[decoder_context->video_stream_index]->avg_frame_rate;
    if (params->deinterlace != dif_none)
        encoder_context->stream[index]->avg_frame_rate = encoder_codec_context->framerate;

    return 0;
}

static int
is_valid_aac_sample_rate(
    int sample_rate)
{
    int valid_sample_rates[] = {8000, 12000, 16000, 22050, 24000, 32000, 44100, 48000, 88200, 96000};

    for (int i=0; i<sizeof(valid_sample_rates)/sizeof(int); i++) {
        if (sample_rate == valid_sample_rates[i])
            return 1;
    }

    return 0;
}

static int
prepare_audio_encoder(
    coderctx_t *encoder_context,
    coderctx_t *decoder_context,
    xcparams_t *params)
{
    int n_audio = encoder_context->n_audio_output;
    char *ecodec;
    AVFormatContext *format_context;
    int rc;
    AVCodecContext *dec_codec_ctx, *enc_codec_ctx;
    uint64_t channel_layout_mask;

    if (params->xc_type == xc_audio_merge ||
        params->xc_type == xc_audio_join ||
        params->xc_type == xc_audio_pan) {
        // Only we have one output audio in these cases
        n_audio = 1;
    }

    for (int i=0; i<n_audio; i++) {
        int stream_index = decoder_context->audio_stream_index[i];
        int output_stream_index = stream_index;

        if (params->xc_type == xc_audio_merge ||
            params->xc_type == xc_audio_join ||
            params->xc_type == xc_audio_pan) {
            // Only we have one output audio in these cases
            output_stream_index = 0;
        }

        if (stream_index < 0) {
            elv_dbg("No audio stream detected by decoder.");
            return eav_stream_index;
        }

        if (!decoder_context->codec_context[stream_index]) {
            elv_err("Decoder codec context is NULL! stream_index=%d, url=%s", stream_index, params->url);
            return eav_codec_context;
        }
        dec_codec_ctx = decoder_context->codec_context[stream_index];

        /* PENDING(SS) WIP hack to force bypass transcode for Dolby Atmos inputs */
        if (is_dolby_atmos(decoder_context->stream[stream_index])) {
            if (!params->bypass_transcoding) {
                elv_warn("Dolby Atmos input detected but bypass not set; forcing bypass_transcoding=1, url=%s", params->url);
            }
            params->bypass_transcoding = 1;
            params->ecodec2 = strdup("eac3");
        }

        /* If there are more than 1 audio streams to encode, we can't do bypass */
        if (params && params->bypass_transcoding && decoder_context->n_audio > 1) {
            elv_err("Can not bypass multiple audio streams, n_audio=%d, url=%s", decoder_context->n_audio, params->url);
            return eav_num_streams;
        }

        format_context = encoder_context->format_context2[i];
        ecodec = params->ecodec2;
        encoder_context->audio_last_dts[i] = AV_NOPTS_VALUE;

        encoder_context->audio_stream_index[output_stream_index] = output_stream_index;
        encoder_context->n_audio = 1;

        encoder_context->stream[output_stream_index] = avformat_new_stream(format_context, NULL);
        if (params->bypass_transcoding)
            encoder_context->codec[output_stream_index] = avcodec_find_encoder(decoder_context->codec_context[stream_index]->codec_id);
        else
            encoder_context->codec[output_stream_index] = avcodec_find_encoder_by_name(ecodec);
        if (!encoder_context->codec[output_stream_index]) {
            elv_err("Codec not found, codec_id=%s, url=%s",
                avcodec_get_name(decoder_context->codec_context[stream_index]->codec_id), params->url);
            return eav_codec_context;
        }

        format_context->io_open = elv_io_open;
        format_context->io_close2 = elv_io_close;

        enc_codec_ctx = avcodec_alloc_context3(encoder_context->codec[output_stream_index]);
        encoder_context->codec_context[output_stream_index] = enc_codec_ctx;

        /* By default use decoder parameters */
        encoder_context->codec_context[output_stream_index]->sample_rate = decoder_context->codec_context[stream_index]->sample_rate;

        /* Set the default time_base based on input sample_rate */
        encoder_context->codec_context[output_stream_index]->time_base = (AVRational){1, encoder_context->codec_context[output_stream_index]->sample_rate};
        encoder_context->stream[output_stream_index]->time_base = encoder_context->codec_context[output_stream_index]->time_base;

        const enum AVSampleFormat *supported_sample_fmts = NULL;
        if (params->bypass_transcoding && decoder_context->codec[stream_index] &&
            avcodec_get_supported_config(NULL, decoder_context->codec[stream_index],
                AV_CODEC_CONFIG_SAMPLE_FORMAT, 0,
                (const void **)&supported_sample_fmts, NULL) >= 0 && supported_sample_fmts)
            encoder_context->codec_context[output_stream_index]->sample_fmt = supported_sample_fmts[0];
        else if (avcodec_get_supported_config(NULL, encoder_context->codec[output_stream_index],
                AV_CODEC_CONFIG_SAMPLE_FORMAT, 0,
                (const void **)&supported_sample_fmts, NULL) >= 0 && supported_sample_fmts &&
                supported_sample_fmts[0] != AV_SAMPLE_FMT_NONE)
            encoder_context->codec_context[output_stream_index]->sample_fmt = supported_sample_fmts[0];
        else
            encoder_context->codec_context[output_stream_index]->sample_fmt = AV_SAMPLE_FMT_FLTP;

        if (params->channel_layout > 0) {
            channel_layout_mask = params->channel_layout;
        } else {
            channel_layout_mask = get_channel_layout_for_encoder(
                dec_codec_ctx->ch_layout.order == AV_CHANNEL_ORDER_NATIVE
                    ? dec_codec_ctx->ch_layout.u.mask : 0);
        }
        rc = av_channel_layout_from_mask(&enc_codec_ctx->ch_layout, channel_layout_mask);
        if (rc) {
            elv_err("Invalid channel_layout, rc=%d, channel_layout=%llu, url=%s",
                rc, channel_layout_mask, params->url);
            return eav_param;
        }
        const char *channel_name = avpipe_channel_name(
            enc_codec_ctx->ch_layout.nb_channels, enc_codec_ctx->ch_layout.u.mask);

        /* If decoder channel layout is DOWNMIX and params->ecodec == "aac" and channel_layout is not set
         * then set the channel layout to STEREO. Preserve the channel layout otherwise.
         */
        if (dec_codec_ctx->ch_layout.order == AV_CHANNEL_ORDER_NATIVE &&
            dec_codec_ctx->ch_layout.u.mask == AV_CH_LAYOUT_STEREO_DOWNMIX &&
            !strcmp(ecodec, "aac") &&
            !params->channel_layout) {
            /* This encoder is prepared specifically for AAC, therefore set the channel layout to AV_CH_LAYOUT_STEREO */
            av_channel_layout_copy(&enc_codec_ctx->ch_layout, &(AVChannelLayout)AV_CHANNEL_LAYOUT_STEREO);
        }

        int sample_rate = params->sample_rate;
        if (!strcmp(ecodec, "aac") &&
            !is_valid_aac_sample_rate(encoder_context->codec_context[output_stream_index]->sample_rate) &&
            sample_rate <= 0)
            sample_rate = DEFAULT_ACC_SAMPLE_RATE;

        /*
         *  If sample_rate is set and
         *      - encoder is not "aac" or
         *      - if encoder is "aac" and encoder sample_rate is not valid and transcoding is pan/merge/join
         *  then
         *      - set encoder sample_rate to the specified sample_rate.
         */
        if (sample_rate > 0 &&
            (strcmp(ecodec, "aac") || !is_valid_aac_sample_rate(encoder_context->codec_context[output_stream_index]->sample_rate))) {
            /*
             * Audio resampling, which is active for aac encoder, needs more work to adjust sampling properly
             * when input sample rate is different from output sample rate. (--RM)
             */
            encoder_context->codec_context[output_stream_index]->sample_rate = sample_rate;
            /* Update timebase for the new sample rate */
            encoder_context->codec_context[output_stream_index]->time_base = (AVRational){1, sample_rate};
            encoder_context->stream[output_stream_index]->time_base = (AVRational){1, sample_rate};
        }

        elv_dbg("ENCODER channels=%d, channel_layout=%d (%s), sample_fmt=%s, sample_rate=%d",
            enc_codec_ctx->ch_layout.nb_channels,
            enc_codec_ctx->ch_layout.u.mask,
            avpipe_channel_layout_name(enc_codec_ctx->ch_layout.u.mask),
            av_get_sample_fmt_name(encoder_context->codec_context[output_stream_index]->sample_fmt),
            encoder_context->codec_context[output_stream_index]->sample_rate);

        encoder_context->codec_context[output_stream_index]->bit_rate = params->audio_bitrate;

        /* Allow the use of the experimental AAC encoder. */
        encoder_context->codec_context[output_stream_index]->strict_std_compliance = FF_COMPLIANCE_EXPERIMENTAL;

        rc = set_encoder_options(encoder_context, decoder_context, params, decoder_context->audio_stream_index[i],
            encoder_context->stream[output_stream_index]->time_base.den);
        if (rc < 0) {
            elv_err("Failed to set audio encoder options, url=%s", params->url);
            return rc;
        }

        /* Some container formats (like MP4) require global headers to be present.
         * Mark the encoder so that it behaves accordingly. */
        if (format_context->oformat->flags & AVFMT_GLOBALHEADER)
            enc_codec_ctx->flags |= AV_CODEC_FLAG_GLOBAL_HEADER;

        /* Open audio encoder codec */
        if (avcodec_open2(encoder_context->codec_context[output_stream_index], encoder_context->codec[output_stream_index], NULL) < 0) {
            elv_err("Could not open encoder for audio, stream_index=%d", stream_index);
            return eav_open_codec;
        }

        elv_dbg("encoder audio stream index=%d, bitrate=%d, sample_fmts=%s, timebase=%d, output frame_size=%d, sample_rate=%d, channel_layout=%s",
            stream_index, encoder_context->codec_context[output_stream_index]->bit_rate,
            av_get_sample_fmt_name(encoder_context->codec_context[output_stream_index]->sample_fmt),
            encoder_context->codec_context[output_stream_index]->time_base.den, encoder_context->codec_context[output_stream_index]->frame_size,
            encoder_context->codec_context[output_stream_index]->sample_rate,
    	    channel_name);

        if (avcodec_parameters_from_context(
            encoder_context->stream[output_stream_index]->codecpar,
            encoder_context->codec_context[output_stream_index]) < 0) {
            elv_err("Failed to copy encoder parameters to output stream, url=%s", params->url);
            return eav_codec_param;

        }
    }

    return 0;
}

static int
prepare_encoder(
    coderctx_t *encoder_context,
    coderctx_t *decoder_context,
    avpipe_io_handler_t *out_handlers,
    ioctx_t *inctx,
    xcparams_t *params)
{
    out_tracker_t *out_tracker;
    char *filename = "";
    char *filename2 = "";
    char *format = params->format;
    int rc = 0;

    encoder_context->live_proto = decoder_context->live_proto;
    encoder_context->live_container = decoder_context->live_container;
    encoder_context->out_handlers = out_handlers;
    /*
     * TODO: passing "hls" format needs some development in FF to produce stream index for audio/video.
     * I will keep hls as before to go to dashenc.c
     */
    if (!strcmp(params->format, "hls"))
        format = "dash";
    else if (!strcmp(params->format, "mp4")) {
        filename = "mp4-stream.mp4";
        if (params->xc_type == xc_all)
            filename2 = "mp4-astream.mp4";
    } else if (!strcmp(params->format, "fmp4")) {
        filename = "fmp4-stream.mp4";
        /* fmp4 is actually mp4 format with a fragmented flag */
        format = "mp4";
        if (params->xc_type == xc_all)
            filename2 = "fmp4-astream.mp4";
    } else if (!strcmp(params->format, "segment")) {
        filename = "segment-%05d.mp4";
        if (params->xc_type == xc_all)
            filename2 = "segment-audio-%05d.mp4";
    } else if (!strcmp(params->format, "fmp4-segment")) {
        /* Fragmented mp4 segment */
        format = "segment";
        if (params->xc_type & xc_video)
            filename = "fsegment-video-%05d.mp4";
        if (params->xc_type & xc_audio)
            filename2 = "fsegment-audio-%05d.mp4";
    } else if (!strcmp(params->format, "image2")) {
        filename = "%d.jpeg";
    }

    /*
     * Allocate an AVFormatContext for output.
     * Setting 3th paramter to "dash" determines the output file format and avoids guessing
     * output file format using filename in ffmpeg library.
     */
    if (params->xc_type & xc_video) {
        avformat_alloc_output_context2(&encoder_context->format_context, NULL, format, filename);
        if (!encoder_context->format_context) {
            elv_dbg("could not allocate memory for output format");
            return eav_codec_context;
        }
    }
    if (params->xc_type & xc_audio) {
        encoder_context->n_audio_output = num_audio_output(decoder_context, params);
        for (int i=0; i<encoder_context->n_audio_output; i++) {
            if (!strcmp(params->format, "hls") || !strcmp(params->format, "dash")) {
                avformat_alloc_output_context2(&encoder_context->format_context2[i], NULL, format, filename2);
            } else {
                snprintf(encoder_context->filename2[i], MAX_AVFILENAME_LEN, "fsegment-audio%d-%s.mp4", i, "%05d");
                avformat_alloc_output_context2(&encoder_context->format_context2[i], NULL, format, encoder_context->filename2[i]);
            }
            if (!encoder_context->format_context2[i]) {
                elv_dbg("could not allocate memory for audio output format stream_index=%d", params->audio_index[i]);
                return eav_codec_context;
            }
        }
    }

    if (is_image_extraction(params)) {
        // Tell the image2 muxer to expand the filename with PTS instead of sequential numbering
        av_opt_set(encoder_context->format_context->priv_data, "frame_pts", "true", 0);
    }

    // Encryption applies to both audio and video
    // PENDING (RM) Set the keys for audio if xc_type == xc_all
    switch (params->crypt_scheme) {
    case crypt_aes128:
        if (params->xc_type & xc_video) {
            av_opt_set(encoder_context->format_context->priv_data, "hls_enc", "1", 0);
            if (params->crypt_iv != NULL)
                av_opt_set(encoder_context->format_context->priv_data, "hls_enc_iv",
                           params->crypt_iv, 0);
            if (params->crypt_key != NULL)
                av_opt_set(encoder_context->format_context->priv_data,
                           "hls_enc_key", params->crypt_key, 0);
            if (params->crypt_key_url != NULL)
                av_opt_set(encoder_context->format_context->priv_data,
                           "hls_enc_key_url", params->crypt_key_url, 0);
        }
        if (params->xc_type & xc_audio) {
            for (int i=0; i<encoder_context->n_audio_output; i++) {
                av_opt_set(encoder_context->format_context2[i]->priv_data, "hls_enc", "1", 0);
                if (params->crypt_iv != NULL)
                    av_opt_set(encoder_context->format_context2[i]->priv_data, "hls_enc_iv",
                        params->crypt_iv, 0);
                if (params->crypt_key != NULL)
                    av_opt_set(encoder_context->format_context2[i]->priv_data,
                       "hls_enc_key", params->crypt_key, 0);
                if (params->crypt_key_url != NULL)
                    av_opt_set(encoder_context->format_context2[i]->priv_data,
                       "hls_enc_key_url", params->crypt_key_url, 0);
            }
        }
        break;
    case crypt_cenc:
        /* PENDING (RM) after debugging cbcs we can remove old encryption scheme names. */
        if (params->xc_type & xc_video) {
            av_opt_set(encoder_context->format_context->priv_data,
                      "encryption_scheme", "cenc", 0);
            av_opt_set(encoder_context->format_context->priv_data,
                       "encryption_scheme", "cenc-aes-ctr", 0);
        }
        if (params->xc_type & xc_audio) {
            for (int i=0; i<encoder_context->n_audio_output; i++) {
                av_opt_set(encoder_context->format_context2[i]->priv_data,
                      "encryption_scheme", "cenc", 0);
                av_opt_set(encoder_context->format_context2[i]->priv_data,
                       "encryption_scheme", "cenc-aes-ctr", 0);
            }
        }
        break;
    case crypt_cbc1:
        if (params->xc_type & xc_video) {
            av_opt_set(encoder_context->format_context->priv_data,
                       "encryption_scheme", "cbc1", 0);
            av_opt_set(encoder_context->format_context->priv_data,
                       "encryption_scheme", "cenc-aes-cbc", 0);
        }
        if (params->xc_type & xc_audio) {
            for (int i=0; i<encoder_context->n_audio_output; i++) {
                av_opt_set(encoder_context->format_context2[i]->priv_data,
                       "encryption_scheme", "cbc1", 0);
                av_opt_set(encoder_context->format_context2[i]->priv_data,
                       "encryption_scheme", "cenc-aes-cbc", 0);
            }
        }
        break;
    case crypt_cens:
        if (params->xc_type & xc_video) {
            av_opt_set(encoder_context->format_context->priv_data,
                       "encryption_scheme", "cens", 0);
            av_opt_set(encoder_context->format_context->priv_data,
                       "encryption_scheme", "cenc-aes-ctr-pattern", 0);
        }
        if (params->xc_type & xc_audio) {
            for (int i=0; i<encoder_context->n_audio_output; i++) {
                av_opt_set(encoder_context->format_context2[i]->priv_data,
                       "encryption_scheme", "cens", 0);
                av_opt_set(encoder_context->format_context2[i]->priv_data,
                       "encryption_scheme", "cenc-aes-ctr-pattern", 0);
            }
        }
        break;
    case crypt_cbcs:
        if (params->xc_type & xc_video) {
            av_opt_set(encoder_context->format_context->priv_data,
                       "encryption_scheme", "cbcs", 0);
            av_opt_set(encoder_context->format_context->priv_data,
                       "encryption_scheme", "cenc-aes-cbc-pattern", 0);
            av_opt_set(encoder_context->format_context->priv_data, "encryption_iv",
                params->crypt_iv, 0);
            av_opt_set(encoder_context->format_context->priv_data, "hls_enc_iv",        /* To remove */
                params->crypt_iv, 0);
        }
        if (params->xc_type & xc_audio) {
            for (int i=0; i<encoder_context->n_audio_output; i++) {
                av_opt_set(encoder_context->format_context2[i]->priv_data,
                       "encryption_scheme", "cbcs", 0);
                av_opt_set(encoder_context->format_context2[i]->priv_data,
                       "encryption_scheme", "cenc-aes-cbc-pattern", 0);
                av_opt_set(encoder_context->format_context2[i]->priv_data, "encryption_iv",
                        params->crypt_iv, 0);
                av_opt_set(encoder_context->format_context2[i]->priv_data, "hls_enc_iv",        /* To remove */
                        params->crypt_iv, 0);
            }
        }
        break;
    case crypt_none:
        break;
    default:
        elv_err("Unimplemented crypt scheme: %d, url=%s", params->crypt_scheme, params->url);
    }

    switch (params->crypt_scheme) {
    case crypt_cenc:
    case crypt_cbc1:
    case crypt_cens:
    case crypt_cbcs:
        if (params->xc_type & xc_video) {
            av_opt_set(encoder_context->format_context->priv_data, "encryption_kid",
                       params->crypt_kid, 0);
            av_opt_set(encoder_context->format_context->priv_data, "encryption_key",
                       params->crypt_key, 0);
        }
        if (params->xc_type & xc_audio) {
            for (int i=0; i<encoder_context->n_audio_output; i++) {
                av_opt_set(encoder_context->format_context2[i]->priv_data, "encryption_kid",
                       params->crypt_kid, 0);
                av_opt_set(encoder_context->format_context2[i]->priv_data, "encryption_key",
                       params->crypt_key, 0);
            }
        }
    default:
        break;
    }

    if (params->xc_type & xc_video) {
        if ((rc = prepare_video_encoder(encoder_context, decoder_context, params)) != eav_success) {
            elv_err("Failure in preparing video encoder, rc=%d, url=%s", rc, params->url);
            return rc;
        }
    }

    if (params->xc_type & xc_audio) {
        //for (int i=0; i<MAX_STREAMS; i++) CLEAN
        //    encoder_context->audio_enc_stream_index[i] = -1;
        if ((rc = prepare_audio_encoder(encoder_context, decoder_context, params)) != eav_success) {
            elv_err("Failure in preparing audio encoder, rc=%d, url=%s", rc, params->url);
            return rc;
        }
    }

    /*
     * Allocate an array of MAX_STREAMS out_handler_t: one for video and one for each audio output stream.
     * Needs to allocate up to number of streams when transcoding multiple streams at the same time.
     */
    if (params->xc_type & xc_video) {
        out_tracker = (out_tracker_t *) calloc(1, sizeof(out_tracker_t));
        out_tracker->out_handlers = out_handlers;
        out_tracker->inctx = inctx;
        out_tracker->video_stream_index = decoder_context->video_stream_index;
        out_tracker->audio_stream_index = decoder_context->audio_stream_index[0];
        out_tracker->seg_index = atoi(params->start_segment_str);
        out_tracker->encoder_ctx = encoder_context;
        out_tracker->xc_type = xc_video;
        encoder_context->format_context->avpipe_opaque = out_tracker;
    }

    if (params->xc_type & xc_audio) {
        for (int j=0; j<encoder_context->n_audio_output; j++) {
            out_tracker = (out_tracker_t *) calloc(1, sizeof(out_tracker_t));
            out_tracker->out_handlers = out_handlers;
            out_tracker->inctx = inctx;
            out_tracker->video_stream_index = decoder_context->video_stream_index;
            out_tracker->audio_stream_index = decoder_context->audio_stream_index[j];
            out_tracker->seg_index = atoi(params->start_segment_str);
            out_tracker->encoder_ctx = encoder_context;
            out_tracker->xc_type = xc_audio;
            out_tracker->output_stream_index = j;
            encoder_context->format_context2[j]->avpipe_opaque = out_tracker;
        }
    }

    dump_encoder(inctx->url, encoder_context->format_context, params);
    dump_codec_context(encoder_context->codec_context[encoder_context->video_stream_index]);
    for (int i=0; i < encoder_context->n_audio_output; i ++) {
        dump_encoder(inctx->url, encoder_context->format_context2[0], params);
    }
    dump_codec_context(encoder_context->codec_context[encoder_context->audio_stream_index[0]]);

    return 0;
}

static void
set_idr_frame_key_flag(
    AVFrame *frame,
    coderctx_t *decoder_context,
    coderctx_t *encoder_context,
    xcparams_t *params,
    int debug_frame_level)
{
    if (!frame)
        return;

    /* No need to set IDR key frame if the xc_type is not xc_video. */
    if ((params->xc_type & xc_video) == 0)
        return;

#if 1
    /*
     * If format is "dash" or "hls" then don't clear the flag, because dash/hls uses pict_type to determine end of segment.
     * The reset of the formats would be good to clear before encoding (see doc/examples/transcoding.c).
     */
    if (strcmp(params->format, "dash") && strcmp(params->format, "hls"))
#else
    /*
     * If decoder is prores or jpeg2000, then clear pict_type key frame flag and let the encoder to decide for that.
     */
    if (decoder_context->codec_parameters[decoder_context->video_stream_index]->codec_id == 147 ||
        decoder_context->codec_parameters[decoder_context->video_stream_index]->codec_id == 88)
#endif
        frame->pict_type = AV_PICTURE_TYPE_NONE;

    /*
     * Set key frame in the beginning of every abr segment.
     */
    if (!strcmp(params->format, "dash") || !strcmp(params->format, "hls")) {
        if (frame->pts >= encoder_context->last_key_frame + params->video_seg_duration_ts) {
            int64_t diff = frame->pts - (encoder_context->last_key_frame + params->video_seg_duration_ts);
            int missing_frames = 0;
            /* We can have some missing_frames only when transcoding a UDP live source */
            if (is_live_source_udp(encoder_context) && encoder_context->calculated_frame_duration > 0)
                missing_frames = diff / encoder_context->calculated_frame_duration;
            if (debug_frame_level) {
                elv_dbg("FRAME SET KEY flag, seg_duration_ts=%d pts=%"PRId64", missing_frames=%d, last_key_frame_pts=%"PRId64,
                    params->video_seg_duration_ts, frame->pts, missing_frames, encoder_context->last_key_frame);
            }
            frame->pict_type = AV_PICTURE_TYPE_I;
            encoder_context->last_key_frame = frame->pts - missing_frames * encoder_context->calculated_frame_duration;
            encoder_context->forced_keyint_countdown = params->force_keyint - missing_frames;
        }
    }

    if (params->force_keyint > 0) {
        if (encoder_context->forced_keyint_countdown <= 0) {
            if (debug_frame_level) {
                elv_log("FRAME SET KEY flag, forced_keyint=%d lastkeyframe=%"PRId64" pts=%"PRId64", forced_keyint_countdown=%d",
                    params->force_keyint, encoder_context->last_key_frame, frame->pts, encoder_context->forced_keyint_countdown);
            }
            if (encoder_context->forced_keyint_countdown < 0)
                elv_log("force_keyint_countdown=%d", encoder_context->forced_keyint_countdown);
            frame->pict_type = AV_PICTURE_TYPE_I;
            encoder_context->last_key_frame = frame->pts;
            encoder_context->forced_keyint_countdown += params->force_keyint;
        }
        encoder_context->forced_keyint_countdown --;
    }
}

static int
is_frame_extraction_done(coderctx_t *encoder_context,
    xcparams_t *p)
{
    if (!is_image_extraction(p))
        return 1;

    if (p->extract_images_sz > 0) {
        for (int i = 0; i < p->extract_images_sz; i++) {
            const int64_t wanted = p->extract_images_ts[i];
            if (wanted > encoder_context->video_last_pts_sent_encode) {
                return 0;
            }
        }
    } else {
        // TBD - It's a little harder to check when extracting intervals, and
        // there is no code that uses this right now
        return 0;
    }
    return 1;
}

/*
 * should_extract_frame checks when frames should be encoded when
 * xc_extract_images is set. Either extracts given a list of of exact pts
 * extract_images_ts, or at an interval extract_image_interval_ts.
 */
static int
should_extract_frame(
    coderctx_t *decoder_context,
    coderctx_t *encoder_context,
    xcparams_t *p,
    AVFrame *frame)
{
    if (p->xc_type == xc_extract_all_images)
        return 1;

    if (p->xc_type != xc_extract_images)
        return 0;

    if (p->extract_images_sz > 0) {
        /* Extract specified frames */
        for (int i = 0; i < p->extract_images_sz; i++) {
            const int64_t wanted = p->extract_images_ts[i];
            // Time is right && We didn't already extract for this time
            if (frame->pts >= wanted && wanted > encoder_context->video_last_pts_sent_encode) {
                return 1;
            }
        }
    } else {
        /* Wait for the specified interval between encoding images/frames */
        int64_t interval = p->extract_image_interval_ts;
        if (interval < 0) {
            interval = DEFAULT_FRAME_INTERVAL_S *
                decoder_context->stream[decoder_context->video_stream_index]->time_base.den;
        }
        const int64_t time_past = frame->pts - encoder_context->video_last_pts_sent_encode;
        if (time_past >= interval || encoder_context->first_encoding_video_pts == -1) {
            return 1;
        }
    }
    return 0;
}

static int
should_skip_encoding(
    coderctx_t *decoder_context,
    coderctx_t *encoder_context,
    int stream_index,
    xcparams_t *p,
    AVFrame *frame)
{
    if (!frame ||
        p->xc_type == xc_audio_join ||
        p->xc_type == xc_audio_merge)
        return 0;

    int64_t frame_in_pts_offset;

    /*
     * If the input frame's PTS and DTS are not set, don't encode the frame.
     * This situation seems to happen sometimes with mpeg-ts streams.
     */
    if (frame->pts == AV_NOPTS_VALUE && frame->pkt_dts == AV_NOPTS_VALUE) {
        char *url = "";
        if (decoder_context->inctx && decoder_context->inctx->url)
            url = decoder_context->inctx->url;
        elv_warn("ENCODE SKIP invalid frame, stream_index=%d, url=%s, video_last_pts_read=%"PRId64", audio_last_pts_read=%"PRId64,
            stream_index, url,
            encoder_context->video_last_pts_read, encoder_context->audio_last_pts_read[stream_index]);
        return 1;
    }

    if (selected_decoded_audio(decoder_context, stream_index) >= 0)
        frame_in_pts_offset = frame->pts - decoder_context->audio_input_start_pts[stream_index];
    else
        frame_in_pts_offset = frame->pts - decoder_context->video_input_start_pts;

    int tolerance = segmentation_tolerance(decoder_context, stream_index);

    /* Drop frames before the desired 'start_time'
     * If the format is dash or hls, we skip the frames in skip_until_start_time_pts()
     * without decoding the frame.
     */
    if (p->skip_decoding) {
        if (p->start_time_ts > 0 &&
            frame_in_pts_offset + tolerance < p->start_time_ts &&
            strcmp(p->format, "dash") &&
            strcmp(p->format, "hls")) {
            elv_dbg("ENCODE SKIP frame early pts=%" PRId64 ", frame_in_pts_offset=%" PRId64 ", start_time_ts=%" PRId64,
                frame->pts, frame_in_pts_offset, p->start_time_ts);
            return 1;
        }
    } else if (p->start_time_ts > 0 && frame_in_pts_offset + tolerance < p->start_time_ts) {
        elv_dbg("ENCODE SKIP frame early pts=%" PRId64 ", frame_in_pts_offset=%" PRId64 ", start_time_ts=%" PRId64,
            frame->pts, frame_in_pts_offset, p->start_time_ts);
        return 1;
    }

    /* To allow for packet reordering frames can come with pts past the desired duration */
    if (p->duration_ts > 0) {
        const int64_t max_valid_ts = p->start_time_ts + p->duration_ts;
        if (frame_in_pts_offset >= max_valid_ts) {
            elv_dbg("ENCODE SKIP frame late pts=%" PRId64 ", frame_in_pts_offset=%" PRId64 ", max_valid_ts=%" PRId64,
                frame->pts, frame_in_pts_offset, max_valid_ts);
            return 1;
        }
    }

    if (is_image_extraction(p)) {
        return !should_extract_frame(decoder_context, encoder_context, p, frame);
    }

    return 0;
}

/*
 * encode_frame() encodes the frame and writes it to the output.
 * If the incoming stream is a mpeg-ts or a rtmp stream, encode_frame() adjusts the
 * frame pts and dts before sending the frame to the encoder.
 * It returns eav_success if encoding is successful and returns appropriate error
 * if error happens.
 */
static int
encode_frame(
    coderctx_t *decoder_context,
    coderctx_t *encoder_context,
    AVFrame *frame,
    int stream_index,
    xcparams_t *params,
    int debug_frame_level)
{
    int ret;
    int index = stream_index;
    int rc = eav_success;
    AVFormatContext *format_context = encoder_context->format_context;
    AVCodecContext *codec_context = encoder_context->codec_context[stream_index];
    out_tracker_t *out_tracker;
    avpipe_io_handler_t *out_handlers;
    ioctx_t *outctx;

    if (params->xc_type == xc_audio_merge ||
        params->xc_type == xc_audio_join ||
        params->xc_type == xc_audio_pan) {
        index = 0;
    }
    codec_context = encoder_context->codec_context[index];

    int i = -1;
    if ((i = selected_decoded_audio(decoder_context, stream_index)) >= 0) {
        if (params->xc_type == xc_audio_merge ||
            params->xc_type == xc_audio_join ||
            params->xc_type == xc_audio_pan) {
            i = 0;
        }
        format_context = encoder_context->format_context2[i];
    }

    int skip = should_skip_encoding(decoder_context, encoder_context, stream_index, params, frame);
    if (skip)
        return eav_success;

    // Prepare packet before encoding - adjust PTS and IDR frame signaling
    if (frame) {

        const char *st = stream_type_str(decoder_context, stream_index);

        // Adjust PTS if input stream starts at an arbitrary value (i.e mostly for MPEG-TS/RTMP)
        if ( is_live_source(decoder_context) && (!strcmp(params->format, "fmp4-segment"))) {
            if (stream_index == decoder_context->video_stream_index) {
                if (encoder_context->first_encoding_video_pts == -1) {
                    /* Remember the first video PTS to use as an offset later */
                    encoder_context->first_encoding_video_pts = frame->pts;
                    elv_log("PTS first_encoding_video_pts=%"PRId64" dec=%"PRId64" pktdts=%"PRId64" first_read_packet_pts=%"PRId64" stream=%d:%s",
                        encoder_context->first_encoding_video_pts,
                        decoder_context->first_decoding_video_pts,
                        frame->pkt_dts,
                        encoder_context->first_read_packet_pts[stream_index], stream_index, st);
                }

                // Adjust video frame pts such that first frame sent to the encoder has PTS 0
                if (frame->pts != AV_NOPTS_VALUE)
                    frame->pts -= encoder_context->first_encoding_video_pts;
                if (frame->pkt_dts != AV_NOPTS_VALUE)
                    frame->pkt_dts -= encoder_context->first_encoding_video_pts;
                if (frame->best_effort_timestamp != AV_NOPTS_VALUE)
                    frame->best_effort_timestamp -= encoder_context->first_encoding_video_pts;
            }
            else if (selected_decoded_audio(decoder_context, stream_index) >= 0) {
                if (encoder_context->first_encoding_audio_pts[stream_index] == AV_NOPTS_VALUE) {
                    /* Remember the first audio PTS to use as an offset later */
                    encoder_context->first_encoding_audio_pts[stream_index] = frame->pts;
                    elv_log("PTS stream_index=%d first_encoding_audio_pts=%"PRId64" dec=%"PRId64" first_read_packet_pts=%"PRId64" stream=%d:%s",
                        stream_index,
                        encoder_context->first_encoding_audio_pts[stream_index],
                        decoder_context->first_decoding_audio_pts[stream_index],
                        encoder_context->first_read_packet_pts[stream_index], stream_index, st);
                }

                // Adjust audio frame pts such that first frame sent to the encoder has PTS 0
                if (frame->pts != AV_NOPTS_VALUE) {
                    frame->pts -= encoder_context->first_encoding_audio_pts[stream_index];
                    frame->pkt_dts = frame->pts;
                }
                if (frame->best_effort_timestamp != AV_NOPTS_VALUE)
                    frame->best_effort_timestamp -= encoder_context->first_encoding_audio_pts[stream_index];
            }
        }

        // Signal if we need IDR frames
        if (params->xc_type & xc_video &&
            stream_index == decoder_context->video_stream_index) {
            set_idr_frame_key_flag(frame, decoder_context, encoder_context, params, debug_frame_level);
        }

        // Avoid NVENC crash (#248) - remove MAX CLL if 0
        if (params->xc_type & xc_video &&
            stream_index == decoder_context->video_stream_index &&
            params->ecodec && !strcmp(params->ecodec, "hevc_nvenc"))
            strip_disabled_nvenc_zero_cll(codec_context, frame, params);

        // Special case to extract the first frame image
        if (params->xc_type == xc_extract_images &&
            params->extract_images_sz == 0 &&
            encoder_context->first_encoding_video_pts == -1) {
            encoder_context->first_encoding_video_pts = frame->pts;
        }

        if (params->xc_type & xc_audio &&
            selected_decoded_audio(decoder_context, stream_index) >= 0)
            frame->duration = 0;

        dump_frame(selected_decoded_audio(decoder_context, stream_index) >= 0, stream_index,
            "TOENC ", codec_context->frame_num, frame, debug_frame_level);
    }

    // Send the frame to the encoder
    ret = avcodec_send_frame(codec_context, frame);
    if (ret < 0) {
        elv_err("Failed to send frame for encoding err=%d, url=%s", ret, params->url);
    }

    if (frame) {
        if (params->xc_type & xc_audio && selected_decoded_audio(decoder_context, stream_index) >= 0)
            encoder_context->audio_last_pts_sent_encode[stream_index] = frame->pts;
        else if (params->xc_type & xc_video && stream_index == decoder_context->video_stream_index)
            encoder_context->video_last_pts_sent_encode = frame->pts;
    }

    AVPacket *output_packet = av_packet_alloc();
    if (!output_packet) {
        elv_dbg("could not allocate memory for output packet");
        return eav_mem_alloc;
    }

    while (ret >= 0) {
        // Get the output packet from encoder
        ret = avcodec_receive_packet(codec_context, output_packet);

        if (ret == AVERROR(EAGAIN) || ret == AVERROR_EOF) {
            if (debug_frame_level)
                elv_dbg("encode_frame() EAGAIN in receiving packet, url=%s", params->url);
            break;
        } else if (ret < 0) {
            elv_err("Failure while receiving a packet from the encoder: %s, url=%s", av_err2str(ret), params->url);
            rc = eav_receive_packet;
            goto end_encode_frame;
        }

        /*
         * Sometimes the first audio frame comes out from encoder with a negative pts (i.e replay rtmp with ffmpeg),
         * and after rescaling it becomes pretty big number which causes audio sync problem.
         * The only solution that I could come up for this was skipping this frame. (-RM)
         */
        /*
         * PENDING(SS): must discard the samples that the codec requires be skipped using audio_skip_samples()
         * and forward this frame to the muxer (don't skip here - the negative PTS will work correctly),
         */
        if (selected_decoded_audio(decoder_context, stream_index) >= 0 && output_packet->pts < 0) {
            elv_log("Skipping encoded packet with negative pts %"PRId64, output_packet->pts);
            goto end_encode_frame;
        }

        /*
         * Set output_packet->stream_index to zero if output format only has one stream.
         * Preserve the stream index if output_packet->stream_index fits in output format.
         * Otherwise return error.
         */
        if (format_context->nb_streams == 1) {
            output_packet->stream_index = 0;
        } else if (output_packet->stream_index >= format_context->nb_streams) {
            elv_err("Output packet stream_index=%d is more than the number of streams=%d in output format, url=%s",
                output_packet->stream_index, format_context->nb_streams, params->url);
            rc = eav_stream_index;
            goto end_encode_frame;
        }

        /*
         * Set packet duration manually if not set by the encoder.
         * The logic is borrowed from dashenc.c dash_write_packet.
         * The main problem not having a packet duration is the calculation of the track length which
         * always ends up one packet short and then all rate and duration calculcations are slightly skewed.
         * See get_cluster_duration()
         */
        if (params->xc_type == xc_video)
            assert(output_packet->duration == 0); /* Only to notice if this ever gets set */
        if (selected_decoded_audio(decoder_context, stream_index) >= 0 && params->xc_type == xc_all) {
            if (!output_packet->duration && encoder_context->audio_last_dts[stream_index] != AV_NOPTS_VALUE)
                output_packet->duration = output_packet->dts - encoder_context->audio_last_dts[stream_index];
            encoder_context->audio_last_dts[stream_index] = output_packet->dts;
            encoder_context->audio_last_pts_encoded[stream_index] = output_packet->pts;
        } else {
            if (!output_packet->duration && encoder_context->video_last_dts != AV_NOPTS_VALUE)
                output_packet->duration = output_packet->dts - encoder_context->video_last_dts;
            encoder_context->video_last_dts = output_packet->dts;
            encoder_context->video_last_pts_encoded = output_packet->pts;
        }

        output_packet->pts += params->start_pts;
        output_packet->dts += params->start_pts;

        /* calculated_frame_duration uses muxer timebase and packets here use encoder timebase
         * These differ for small values when ffmpeg translates to >10,000 so translate expected 'gap'
         */
        int64_t gap_frame_duration = 0;
        if (stream_index == decoder_context->video_stream_index)
            gap_frame_duration = av_rescale_q(encoder_context->calculated_frame_duration,
                encoder_context->stream[index]->time_base, codec_context->time_base);

        // Detect missing frames for UDP-based live sources
        if ((is_live_source_udp(decoder_context)) &&
            encoder_context->video_encoder_prev_pts > 0 &&
            stream_index == decoder_context->video_stream_index &&
            gap_frame_duration > 0 &&
            output_packet->pts != AV_NOPTS_VALUE &&
            output_packet->pts - encoder_context->video_encoder_prev_pts >=
                2*gap_frame_duration &&
            !is_image_extraction(params)) {

            int fc = (output_packet->pts - encoder_context->video_encoder_prev_pts)/gap_frame_duration - 1;
            encoder_context->forced_keyint_countdown -= fc;

            elv_log("GAP detected packet->pts=%"PRId64" video_encoder_prev_pts=%"PRId64" count=%d keying_count=%d url=%s",
                output_packet->pts, encoder_context->video_encoder_prev_pts, fc, encoder_context->forced_keyint_countdown, params->url);
        }

        if (stream_index == decoder_context->video_stream_index &&
            output_packet->pts != AV_NOPTS_VALUE)
            encoder_context->video_encoder_prev_pts = output_packet->pts;

        // Diagnostic only - detect missing audio frames for UDP-based live sources, mirroring the video GAP detection, so
        // packet-loss-caused audio duration anomalies can be correlated against a logged pts gap
        {
            int sel = selected_decoded_audio(decoder_context, stream_index);
            int out_idx = (sel >= 0) ? audio_output_stream_index(decoder_context, params, sel) : -1;
            AVCodecContext *audio_codec_ctx =
                (out_idx >= 0) ? encoder_context->codec_context[out_idx] : NULL;

            if (is_live_source_udp(decoder_context) &&
                audio_codec_ctx != NULL &&
                encoder_context->audio_encoder_prev_pts[stream_index] > 0 &&
                audio_codec_ctx->frame_size > 0 &&
                output_packet->pts != AV_NOPTS_VALUE &&
                output_packet->pts - encoder_context->audio_encoder_prev_pts[stream_index] >=
                    2*audio_codec_ctx->frame_size) {

                int afc = (output_packet->pts - encoder_context->audio_encoder_prev_pts[stream_index]) /
                    audio_codec_ctx->frame_size - 1;

                elv_log("AUDIO GAP detected stream_index=%d packet->pts=%"PRId64" audio_encoder_prev_pts=%"PRId64" count=%d url=%s",
                    stream_index, output_packet->pts, encoder_context->audio_encoder_prev_pts[stream_index], afc, params->url);
            }

            if (sel >= 0 && output_packet->pts != AV_NOPTS_VALUE)
                encoder_context->audio_encoder_prev_pts[stream_index] = output_packet->pts;
        }

        /*
         * Rescale video packets from encoder codec_context timebase to the output stream timebase.
         * The muxer may adjust stream timebase during avformat_write_header (e.g. from {1001,60000} to {1,60000}).
         * Packets must be in the stream timebase for the segment duration_ts comparison
         */
        if (stream_index == decoder_context->video_stream_index) {
            AVRational codec_tb = encoder_context->codec_context[index]->time_base;
            AVRational stream_tb = encoder_context->stream[index]->time_base;
            if (codec_tb.num != stream_tb.num || codec_tb.den != stream_tb.den) {
                av_packet_rescale_ts(output_packet, codec_tb, stream_tb);
            }
        }

        if (selected_decoded_audio(decoder_context, stream_index) >= 0) {
            /* Set the packet duration if it is not the first audio packet */
            if (encoder_context->audio_pts[stream_index] != AV_NOPTS_VALUE) {
                output_packet->duration = output_packet->pts - encoder_context->audio_pts[stream_index];
                if (!strcmp(params->ecodec2, "aac"))
                    output_packet->duration = 1024;
            } else
                output_packet->duration = 0;
            encoder_context->audio_pts[stream_index] = output_packet->pts;
            encoder_context->audio_frames_written[stream_index]++;
        } else {
            if (encoder_context->video_pts != AV_NOPTS_VALUE)
                output_packet->duration = output_packet->pts - encoder_context->video_pts;
            else
                output_packet->duration = 0;
            encoder_context->video_pts = output_packet->pts;
            encoder_context->video_frames_written++;
        }

        /* If params->video_frame_duration_ts > 0, then set
           output packet duration and pts/dts regardless of previous calculations */
        if (stream_index == decoder_context->video_stream_index &&
            params->video_frame_duration_ts > 0) {
            output_packet->pts = output_packet->dts = params->start_pts + (encoder_context->video_frames_written - 1) * params->video_frame_duration_ts;
            output_packet->duration = params->video_frame_duration_ts;
            if (debug_frame_level)
                elv_dbg("output_packet->pts=%"PRId64", frame_number=%d",
                    output_packet->pts, encoder_context->video_frames_written);
        }

        dump_packet(selected_decoded_audio(decoder_context, stream_index) >= 0,
            "OUT ", output_packet, debug_frame_level);

        if (output_packet->pts == AV_NOPTS_VALUE ||
            output_packet->dts == AV_NOPTS_VALUE ||
            output_packet->data == NULL) {
            char *url = "";
            if (decoder_context->inctx && decoder_context->inctx->url)
                url = decoder_context->inctx->url;
            elv_warn("INVALID %s PACKET url=%s pts=%"PRId64" dts=%"PRId64" duration=%"PRId64" pos=%"PRId64" size=%d stream_index=%d flags=%x data=%p\n",
                selected_decoded_audio(decoder_context, stream_index) >= 0? "AUDIO" : "VIDEO", url,
                output_packet->pts, output_packet->dts, output_packet->duration,
                output_packet->pos, output_packet->size, output_packet->stream_index,
                output_packet->flags, output_packet->data);
        }

        /*
         * Update the stats before writing the packet to avoid a crash.
         * The outctx might be freed in av_interleaved_write_frame()
         */
        out_tracker = (out_tracker_t *) format_context->avpipe_opaque;
        out_handlers = out_tracker->out_handlers;
        outctx = out_tracker->last_outctx;

        if (out_handlers->avpipe_stater && outctx) {
            if (stream_index == decoder_context->video_stream_index)
                outctx->total_frames_written = encoder_context->video_frames_written;
            else
                outctx->total_frames_written = encoder_context->audio_frames_written[stream_index];
            outctx->frames_written++;
            outctx->last_pts = output_packet->pts;
            outctx->last_time_base = format_context->streams[output_packet->stream_index]->time_base;
            out_handlers->avpipe_stater(outctx, stream_index, out_stat_frame_written);
        }

        /* mux encoded frame; a segment the muxer opens for it starts at its pts (see out_tracker_t) */
        out_tracker->writing_pts = output_packet->pts;
        out_tracker->writing = format_context->nb_streams == 1;
        ret = av_interleaved_write_frame(format_context, output_packet);
        out_tracker->writing = 0;
        if (ret != 0) {
            elv_err("Error %d writing output packet index=%d into stream_index=%d: %s, url=%s",
                ret, output_packet->stream_index, stream_index, av_err2str(ret), params->url);
            rc = eav_write_frame;
            break;
        }

        /* Reset the packet to receive the next frame */
        av_packet_unref(output_packet);
    }

end_encode_frame:
    av_packet_unref(output_packet);
    av_packet_free(&output_packet);
    return rc;
}

static int
do_bypass(
    int is_audio,
    coderctx_t *decoder_context,
    coderctx_t *encoder_context,
    AVPacket *packet,
    xcparams_t *p,
    int debug_frame_level)
{
    av_packet_rescale_ts(packet,
        decoder_context->stream[packet->stream_index]->time_base,
        encoder_context->stream[packet->stream_index]->time_base);

    packet->pts += p->start_pts;
    packet->dts += p->start_pts;

    dump_packet(is_audio, "BYPASS ", packet, debug_frame_level);

    AVFormatContext *format_context;

    if (is_audio) {
        int i = selected_decoded_audio(decoder_context, packet->stream_index);
        format_context = encoder_context->format_context2[i];
    } else
        format_context = encoder_context->format_context;

    /*
     * Remap packet stream_index for the output format context. Currently nb_straems is always 1 for outputs.
     */
    if (format_context->nb_streams == 1) {
        packet->stream_index = 0;
    } else if (packet->stream_index >= format_context->nb_streams) {
        elv_err("Bypass packet stream_index=%d exceeds output nb_streams=%d, url=%s",
            packet->stream_index, format_context->nb_streams, p->url);
        return eav_stream_index;
    }

    if (packet->pts == AV_NOPTS_VALUE ||
        packet->dts == AV_NOPTS_VALUE ||
        packet->data == NULL) {
        char *url = "";
        if (decoder_context->inctx && decoder_context->inctx->url)
            url = decoder_context->inctx->url;
        elv_warn("INVALID %s PACKET (BYPASS) url=%s pts=%"PRId64" dts=%"PRId64" duration=%"PRId64" pos=%"PRId64" size=%d stream_index=%d flags=%x data=%p\n",
            is_audio ? "AUDIO" : "VIDEO", url,
            packet->pts, packet->dts, packet->duration,
            packet->pos, packet->size, packet->stream_index,
            packet->flags, packet->data);
    } else {
        /* The write takes the packet and leaves it blank: keep what the stat reports */
        const int64_t written_pts = packet->pts;
        const AVRational written_time_base = format_context->streams[packet->stream_index]->time_base;

        /* A segment the muxer opens for the packet starts at its pts (see out_tracker_t) */
        out_tracker_t *out_tracker = (out_tracker_t *) format_context->avpipe_opaque;
        out_tracker->writing_pts = written_pts;
        out_tracker->writing = format_context->nb_streams == 1;
        int rc = av_interleaved_write_frame(format_context, packet);
        out_tracker->writing = 0;
        if (rc < 0) {
            elv_err("Failure in copying bypass packet xc_type=%d error=%s (%d) url=%s", p->xc_type, av_err2str(rc), rc, p->url);
            return eav_write_frame;
        }

        avpipe_io_handler_t *out_handlers = out_tracker->out_handlers;
        ioctx_t *outctx = out_tracker->last_outctx;

        if (out_handlers->avpipe_stater && outctx) {
            if (is_audio) {
                if (outctx->type != avpipe_audio_init_stream)
                    encoder_context->audio_frames_written[packet->stream_index]++;
                encoder_context->audio_last_pts_sent_encode[packet->stream_index] = packet->pts;
                outctx->total_frames_written = encoder_context->audio_frames_written[packet->stream_index];
            } else {
                if (outctx->type != avpipe_video_init_stream)
                    encoder_context->video_frames_written++;
                encoder_context->video_last_pts_sent_encode = packet->pts;
                outctx->total_frames_written = encoder_context->video_frames_written;
            }
            outctx->frames_written++;
            outctx->last_pts = written_pts;
            outctx->last_time_base = written_time_base;
            out_handlers->avpipe_stater(outctx, packet->stream_index, out_stat_frame_written);
        }
    }

    return eav_success;
}

static int
transcode_audio(
    coderctx_t *decoder_context,
    coderctx_t *encoder_context,
    AVPacket *packet,
    AVFrame *frame,
    AVFrame *filt_frame,
    int stream_index,
    xcparams_t *params,
    int debug_frame_level)
{
    int ret;
    AVCodecContext *codec_context = decoder_context->codec_context[stream_index];
    int i = selected_decoded_audio(decoder_context, stream_index);
    int output_stream_index = audio_output_stream_index(decoder_context, params, i);
    int response;

    if (i < 0) {
        /* audio index was already checked before sending the frame to the audio transcoder */
        elv_err("Assertion failure - unexpected bad audio stream index %d url=%d", stream_index, params->url);
        return eav_stream_index;
    }

    AVCodecContext *enc_codec_context = encoder_context->codec_context[output_stream_index];


    if (debug_frame_level)
        elv_dbg("DECODE stream_index=%d send_packet pts=%"PRId64" dts=%"PRId64
            " duration=%d, input frame_size=%d, output frame_size=%d, audio_output_pts=%"PRId64,
            stream_index, packet->pts, packet->dts, packet->duration, codec_context->frame_size,
            enc_codec_context->frame_size, decoder_context->audio_output_pts);

    if (params->bypass_transcoding) {
        return do_bypass(1, decoder_context, encoder_context, packet, params, debug_frame_level);
    }

    // Send the packet to the decoder
    response = avcodec_send_packet(codec_context, packet);
    if (response < 0) {
        /*
         * AVERROR_INVALIDDATA means the frame is invalid (mostly because of bad header).
         * Ignore the error and continue.
         */
        elv_err("Failure while sending an audio packet to the decoder: err=%d, %s, url=%s",
            response, av_err2str(response), params->url);
        // Ignore the error and continue
        return eav_success;
    }

    while (response >= 0) {
        // Get decoded frame
        response = avcodec_receive_frame(codec_context, frame);
        if (response == AVERROR(EAGAIN) || response == AVERROR_EOF) {
            break;
        } else if (response < 0) {
            elv_err("Failure while receiving a frame from the decoder: %s, url=%s",
                av_err2str(response), params->url);
            return eav_receive_frame;
        }

        if (decoder_context->first_decoding_audio_pts[stream_index] == AV_NOPTS_VALUE) {
            decoder_context->first_decoding_audio_pts[stream_index] = frame->pts;
            avpipe_io_handler_t *in_handlers = decoder_context->in_handlers;
            decoder_context->inctx->decoding_start_pts = decoder_context->first_decoding_audio_pts[stream_index];
            elv_log("stream_index=%d first_decoding_audio_pts=%"PRId64,
                stream_index, decoder_context->first_decoding_audio_pts[stream_index]);
            if (in_handlers->avpipe_stater)
                in_handlers->avpipe_stater(decoder_context->inctx, stream_index, in_stat_decoding_audio_start_pts);
        }

        dump_frame(1, stream_index, "IN ", codec_context->frame_num, frame, debug_frame_level);

        decoder_context->audio_pts[stream_index] = packet->pts;

        /* Rescale frame before sending to the filter (filter is initialized with the encoder timebase) */
        frame_rescale_time_base(frame, codec_context->time_base, enc_codec_context->time_base);

        /* push the decoded frame into the filtergraph */
        if (av_buffersrc_add_frame_flags(decoder_context->audio_buffersrc_ctx[i], frame, AV_BUFFERSRC_FLAG_KEEP_REF) < 0) {
            elv_err("Failure in feeding into audio filtergraph source %d, url=%s", i, params->url);
            break;
        }

        /* pull filtered frames from the filtergraph */
        while (1) {
            /* For audio join, merge or pan there is only one buffer sink (0) */
            if (params->xc_type == xc_audio_join ||
                params->xc_type == xc_audio_merge ||
                params->xc_type == xc_audio_pan)
                i = 0;
            ret = av_buffersink_get_frame(decoder_context->audio_buffersink_ctx[i], filt_frame);
            if (ret == AVERROR(EAGAIN) || ret == AVERROR_EOF) {
                //elv_dbg("av_buffersink_get_frame() ret=EAGAIN");
                break;
            }

            if (ret < 0) {
                elv_err("Failed to execute audio frame filter ret=%d, url=%s", ret, params->url);
                return eav_receive_filter_frame;
            }

            dump_frame(1, stream_index, "FILT ", codec_context->frame_num, filt_frame, debug_frame_level);
            ret = encode_frame(decoder_context, encoder_context, filt_frame, packet->stream_index, params, debug_frame_level);
            av_frame_unref(filt_frame);
            if (ret == eav_write_frame) {
                av_frame_unref(frame);
                return ret;
            }
        }

        av_frame_unref(frame);
    }
    return eav_success;
}

static int
prep_video_frame_before_encode(
    coderctx_t *decoder_context,
    coderctx_t *encoder_context,
    AVFilterContext *buffersink_ctx,
    AVFrame *frame,
    int stream_index,
    xcparams_t *p)
{
    /* Ensure frame timestamp uses encoder timebase (filters may change timebase eg. deinterlacing) */
    frame_rescale_time_base(frame, av_buffersink_get_time_base(buffersink_ctx),
        encoder_context->codec_context[stream_index]->time_base);

    /* Ensuer frame DTS is consistent with their new PTS. */
    frame->pkt_dts = frame->pts;

    /* Reject repeated/backward PTS after rescaling to protect the encoder. */
    if (frame->pts <= decoder_context->video_duration) {
        elv_log("ENCODE SKIP video frame pts=%"PRId64", duration=%"PRId64", url=%s",
            frame->pts, decoder_context->video_duration, p->url);
        return 0;
    }
    decoder_context->video_duration = frame->pts;
    return 1;
}

static int
transcode_video(
    coderctx_t *decoder_context,
    coderctx_t *encoder_context,
    AVPacket *packet,
    AVFrame *frame,
    AVFrame *filt_frame,
    int stream_index,
    xcparams_t *p,
    int do_instrument,
    int debug_frame_level)
{
    int ret;
    struct timeval tv;
    u_int64_t since;
    AVCodecContext *codec_context = decoder_context->codec_context[stream_index];
    int response;

    if (debug_frame_level)
        elv_dbg("DECODE stream_index=%d send_packet pts=%"PRId64" dts=%"PRId64" duration=%d",
            stream_index, packet->pts, packet->dts, packet->duration);

    if (p->bypass_transcoding) {
        /*
         * The following code does an estimation of next pts and dts, but it is not accurate and
         * causes player to hang when avpipe bypasses transcoding:
         *
         *  AVStream *in_stream = decoder_context->stream[packet->stream_index];
         *  AVStream *out_stream = encoder_context->stream[packet->stream_index];
         *  packet->pts = av_rescale_q_rnd(packet->pts, in_stream->time_base, out_stream->time_base, AV_ROUND_NEAR_INF|AV_ROUND_PASS_MINMAX);
         *  packet->dts = av_rescale_q_rnd(packet->dts, in_stream->time_base, out_stream->time_base, AV_ROUND_NEAR_INF|AV_ROUND_PASS_MINMAX);
         *  packet->duration = av_rescale_q(packet->duration, in_stream->time_base, out_stream->time_base);
         *
         * This function returns frame time stamp (but needs frame):
         *  - av_frame_get_best_effort_timestamp()
         *
         * The following fields are interesting (but not initialized yet properly):
         *  - in_stream->start_time
         *  - in_stream->time_base // it always 1
         *
         * The following fields are valid at this point:
         *  - in_stream->avg_frame_rate.num
         *  - in_stream->avg_frame_rate.den
         *  - packet->duration
         *
         */

        return do_bypass(0, decoder_context, encoder_context, packet, p, debug_frame_level);
    }

    /* send packet to decoder */
    response = avcodec_send_packet(codec_context, packet);
    if (response < 0) {
        elv_err("Failure while sending a video packet to the decoder: %s (%d), url=%s",
            av_err2str(response), response, p->url);
        if (response == AVERROR_INVALIDDATA)
            /*
             * AVERROR_INVALIDDATA means the frame is invalid (mostly because of bad header).
             * To avoid premature termination jump over the bad frame and continue decoding.
             */
            return eav_success;
        return eav_send_packet;
    }

    while (response >= 0) {
        elv_get_time(&tv);

        /* read decoded frame from decoder */
        response = avcodec_receive_frame(codec_context, frame);
        if (response == AVERROR(EAGAIN) || response == AVERROR_EOF) {
            break;
        } else if (response < 0) {
            elv_err("Failure while receiving a frame from the decoder: %s, url=%s",
                av_err2str(response), p->url);
            return eav_receive_frame;
        }

        if (decoder_context->first_decoding_video_pts == AV_NOPTS_VALUE) {
            decoder_context->first_decoding_video_pts = frame->pts;
            avpipe_io_handler_t *in_handlers = decoder_context->in_handlers;
            decoder_context->inctx->decoding_start_pts = decoder_context->first_decoding_video_pts;
            elv_log("first_decoding_video_pts=%"PRId64" pktdts=%"PRId64,
                decoder_context->first_decoding_video_pts, frame->pkt_dts);
            if (in_handlers->avpipe_stater)
                in_handlers->avpipe_stater(decoder_context->inctx, stream_index, in_stat_decoding_video_start_pts);
        }

        /* If force_equal_fduration is set then frame_duration > 0 is true */
        if (decoder_context->frame_duration > 0) {
            elv_dbg("SET VIDEO PTS frame_num=%d, old_pts=%"PRId64", new_pts=%"PRId64", diff=%"PRId64", dts=%"PRId64,
                codec_context->frame_num,
                frame->pts,
                decoder_context->first_decoding_video_pts + decoder_context->frame_duration * (codec_context->frame_num - 1),
                decoder_context->first_decoding_video_pts + decoder_context->frame_duration * (codec_context->frame_num - 1) - frame->pts,
                frame->pkt_dts);
            /* Set the PTS and DTS of the frame to equalize frame durations */
            frame->pts = decoder_context->first_decoding_video_pts +
                decoder_context->frame_duration * (codec_context->frame_num - 1);
            frame->pkt_dts = frame->pts;
        }

        fix_video_frame_color(decoder_context, frame);
        dump_frame(0, stream_index, "IN ", codec_context->frame_num, frame, debug_frame_level);

        if (do_instrument) {
            elv_since(&tv, &since);
            elv_log("INSTRMNT avcodec_receive_frame time=%"PRId64, since);
        }

        decoder_context->video_pts = packet->pts;

        /* Send crop x command per frame for vertical video */
        ret = crop_send_command(decoder_context, encoder_context, p);
        if (ret != eav_success)
            return ret;

        /* The overlay matches events to the frame pts in the stream time base, so apply before rescaling */
        ret = overlay_apply(decoder_context, p, frame);
        if (ret != eav_success) {
            av_frame_unref(frame);
            return ret;
        }

        /* Rescale video frame to encoder timebase before sending to the filter
         * (filter is initialized with the encoder timebase).
         * Use stream time_base (not codec_context time_base) because in ffmpeg 8.x
         * video decoder codec_context->time_base is not set (remains 0/1). */
        frame_rescale_time_base(frame,
            decoder_context->stream[stream_index]->time_base,
            encoder_context->codec_context[stream_index]->time_base);

        /* push the decoded frame into the filtergraph */
        elv_get_time(&tv);
        if (av_buffersrc_add_frame_flags(decoder_context->video_buffersrc_ctx, frame, AV_BUFFERSRC_FLAG_KEEP_REF) < 0) {
            elv_err("Failure in feeding the filtergraph, url=%s", p->url);
            break;
        }

        ret = overlay_push_canvas(decoder_context, p, frame);
        if (ret != eav_success) {
            av_frame_unref(frame);
            return ret;
        }

        if (do_instrument) {
            elv_since(&tv, &since);
            elv_log("INSTRMNT av_buffersrc_add_frame_flags time=%"PRId64", url=%s", since, p->url);
        }

        /* pull filtered frames from the filtergraph */
        while (1) {
            elv_get_time(&tv);
            ret = av_buffersink_get_frame(decoder_context->video_buffersink_ctx, filt_frame);
            if (ret == AVERROR(EAGAIN) || ret == AVERROR_EOF) {
                //elv_dbg("av_buffersink_get_frame() ret=EAGAIN");
                break;
            }

            if (ret < 0) {
                elv_err("Failed to execute frame filter ret=%d, url=%s", ret, p->url);
                return eav_receive_filter_frame;
            }

            if (do_instrument) {
                elv_since(&tv, &since);
                elv_log("INSTRMNT av_buffersink_get_frame time=%"PRId64, since);
            }

#if 0
            // TEST ONLY - save gray scale frame
            save_gray_frame(filt_frame->data[0], filt_frame->linesize[0], filt_frame->width, filt_frame->height,
            "frame-filt", codec_context->frame_num);
#endif

            int should_encode = prep_video_frame_before_encode(decoder_context, encoder_context,
                decoder_context->video_buffersink_ctx, filt_frame, stream_index, p);
            dump_frame(0, stream_index, "FILT ", codec_context->frame_num, filt_frame, debug_frame_level);

            elv_get_time(&tv);
            if (should_encode) {
                ret = encode_frame(decoder_context, encoder_context, filt_frame, stream_index, p, debug_frame_level);
                if (ret == eav_write_frame) {
                    av_frame_unref(filt_frame);
                    av_frame_unref(frame);
                    return ret;
                }
            }

            if (do_instrument) {
                elv_since(&tv, &since);
                elv_log("INSTRMNT encode_frame time=%"PRId64", url=%s", since, p->url);
            }

            av_frame_unref(filt_frame);
        }
        av_frame_unref(frame);
    }
    return eav_success;
}

void *
transcode_video_func(
    void *p)
{
    xctx_t *xctx = (xctx_t *) p;
    coderctx_t *decoder_context = &xctx->decoder_ctx;
    coderctx_t *encoder_context = &xctx->encoder_ctx;
    xcparams_t *params = xctx->params;
    xc_frame_t *xc_frame;
    int err = 0;

    if (xctx->associate_thread != NULL) {
        xctx->associate_thread(xctx->handle);
    }

    AVFrame *frame = av_frame_alloc();
    AVFrame *filt_frame = av_frame_alloc();

    while (!xctx->stop || elv_channel_size(xctx->vc) > 0) {

        xc_frame = elv_channel_receive(xctx->vc);
        if (!xc_frame) {
            elv_dbg("transcode_video_func, there is no frame, url=%s", params->url);
            continue;
        }

        AVPacket *packet = xc_frame->packet;
        if (!packet) {
            elv_err("transcode_video_func, packet is NULL, url=%s", params->url);
            free(xc_frame);
            continue;
        }

        // Image extraction optimization is possible here: By skipping the
        // decoder unless the packet, 1) contains a keyframe, and 2) is not
        // within the specified interval after the last frame was extracted.
        // However, this flag might not be set reliably for all input video
        // formats/codecs).
        //
        // else if (!(packet->flags & AV_PKT_FLAG_KEY) ...) {
        //     continue;
        // }
        if (is_image_extraction(params)) {
            if (is_frame_extraction_done(encoder_context, params)) {
                elv_dbg("all frames already extracted, url=%s", params->url);
                av_packet_free(&packet);
                free(xc_frame);
                break;
            }
        }

        dump_packet(0, "IN THREAD", packet, xctx->debug_frame_level);

        err = transcode_video(
                decoder_context,
                encoder_context,
                packet,
                frame,
                filt_frame,
                packet->stream_index,
                params,
                xctx->do_instrument,
                xctx->debug_frame_level
            );

        av_frame_unref(frame);
        av_frame_unref(filt_frame);
        av_packet_unref(packet);
        av_packet_free(&packet);
        free(xc_frame);

        if (err != eav_success) {
            elv_err("Stop video transcoding, err=%d, url=%s", err, params->url);
            break;
        }
    }

    av_frame_free(&frame);
    av_frame_free(&filt_frame);
    if (!xctx->err)
        xctx->err = err;

    elv_channel_close(xctx->vc, 0);
    elv_dbg("transcode_video_func err=%d, stop=%d, url=%s", err, xctx->stop, params->url);

    return NULL;
}

void *
transcode_audio_func(
    void *p)
{
    xctx_t *xctx = (xctx_t *) p;
    coderctx_t *decoder_context = &xctx->decoder_ctx;
    coderctx_t *encoder_context = &xctx->encoder_ctx;
    xcparams_t *params = xctx->params;
    xc_frame_t *xc_frame;
    int err = 0;

    if (xctx->associate_thread != NULL) {
        xctx->associate_thread(xctx->handle);
    }

    AVFrame *frame = av_frame_alloc();
    AVFrame *filt_frame = av_frame_alloc();

    while (!xctx->stop || elv_channel_size(xctx->ac) > 0) {

        xc_frame = elv_channel_receive(xctx->ac);
        if (!xc_frame) {
            elv_dbg("trancode_audio_func, there is no frame, url=%s", params->url);
            continue;
        }

        AVPacket *packet = xc_frame->packet;
        if (!packet) {
            elv_err("transcode_audio_func, packet is NULL, url=%s", params->url);
            free(xc_frame);
            continue;
        }

        dump_packet(1, "IN THREAD", packet, xctx->debug_frame_level);

        err = transcode_audio(
            decoder_context,
            encoder_context,
            packet,
            frame,
            filt_frame,
            packet->stream_index,
            params,
            xctx->debug_frame_level);
        av_frame_unref(filt_frame);
        av_frame_unref(frame);
        av_packet_free(&packet);
        free(xc_frame);

        if (err != eav_success) {
            elv_err("Stop audio transcoding, err=%d, url=%s", err, params->url);
            break;
        }

    }

    av_frame_free(&frame);
    av_frame_free(&filt_frame);
    if (!xctx->err)
        xctx->err = err;

    elv_channel_close(xctx->ac, 0);
    elv_dbg("transcode_audio_func err=%d, xctx->err=%d, stop=%d", err, xctx->err, xctx->stop);

    return NULL;
}

static int
flush_decoder(
    coderctx_t *decoder_context,
    coderctx_t *encoder_context,
    int stream_index,
    xcparams_t *p,
    int debug_frame_level)
{
    int ret;
    int crop_rc = eav_success;  /* first vertical-data failure during the flush, reported once drained */
    int i = selected_decoded_audio(decoder_context, stream_index);
    AVFrame *frame, *filt_frame;
    AVFilterContext *buffersink_ctx = decoder_context->video_buffersink_ctx;
    AVFilterContext *buffersrc_ctx = decoder_context->video_buffersrc_ctx;
    AVCodecContext *codec_context = decoder_context->codec_context[stream_index];

    int response = 0;

    if (codec_context == NULL)
        return eav_success;

    /* Discard delayed video if no frame decoded before flush (teardown will still happen correctly) */
    if (codec_context->codec_type == AVMEDIA_TYPE_VIDEO &&
        decoder_context->first_decoding_video_pts == AV_NOPTS_VALUE) {
        elv_warn("Skipping video decoder flush: no video frame decoded, url=%s", p->url);
        return eav_success;
    }

    response = avcodec_send_packet(codec_context, NULL);    /* Passing NULL means flush the decoder buffers */
    frame = av_frame_alloc();
    filt_frame = av_frame_alloc();

    if (!p->bypass_transcoding && (i >= 0)) {
        buffersrc_ctx = decoder_context->audio_buffersrc_ctx[i];
        buffersink_ctx = decoder_context->audio_buffersink_ctx[i];
    }

    while (response >=0) {
        response = avcodec_receive_frame(codec_context, frame);
        if (response == AVERROR(EAGAIN)) {
            break;
        }

        if (response == AVERROR_EOF) {
            elv_log("GOT EOF url=%s, xc_type=%d, format=%s", p->url, p->xc_type, p->format);
            continue; // PENDING(SSS) why continue and not break?
        }

        if (response < 0) {
            elv_warn("Failed to receive frame during decoder flush: %s, url=%s",
                av_err2str(response), p->url);
            break;
        }

        if (codec_context->codec_type == AVMEDIA_TYPE_VIDEO) {
            if (decoder_context->frame_duration > 0) {
                frame->pts = decoder_context->first_decoding_video_pts +
                    decoder_context->frame_duration * (codec_context->frame_num - 1);
                frame->pkt_dts = frame->pts;
            }
            fix_video_frame_color(decoder_context, frame);
            ret = crop_send_command(decoder_context, encoder_context, p);
            if (ret != eav_success) {
                /* Only a streaming vertical-data source fails here: its reader errored, or
                 * hit EOF before delivering any value (the buffer path never fails, and a
                 * rejected filter command is swallowed inside crop_send_command). With a
                 * last value in hand, finish the frames still in the decoder's reorder
                 * window at that position instead of dropping them, and report the error
                 * once the flush is drained - xc_done records it and still writes the
                 * trailer. Without a value there is nothing sensible to encode them at. */
                if (!decoder_context->vertical_data_has_last) {
                    av_frame_free(&filt_frame);
                    av_frame_free(&frame);
                    return ret;
                }
                if (crop_rc == eav_success && !decoder_context->cancelled)
                    elv_warn("Failed to read vertical data while flushing, keeping last crop position, ret=%d, url=%s",
                        ret, p->url);
                crop_rc = ret;
            }
        }

        dump_frame(i >= 0, stream_index,
            "IN FLUSH", codec_context->frame_num, frame, debug_frame_level);

        if (codec_context->codec_type == AVMEDIA_TYPE_VIDEO ||
            codec_context->codec_type == AVMEDIA_TYPE_AUDIO) {

            /* Rescale audio/video before sending to the filter (filter is initialized with the encoder timebase).
             * For video, use stream time_base because in ffmpeg 8.x decoder codec_context->time_base is 0/1. */
            if (i >= 0) {
                int output_stream_index = audio_output_stream_index(decoder_context, p, i);
                AVCodecContext *enc_codec_context = encoder_context->codec_context[output_stream_index];
                frame_rescale_time_base(frame, codec_context->time_base, enc_codec_context->time_base);
            } else {
                ret = overlay_apply(decoder_context, p, frame);
                if (ret != eav_success) {
                    av_frame_free(&filt_frame);
                    av_frame_free(&frame);
                    return ret;
                }
                AVRational dec_tb = decoder_context->stream[stream_index]->time_base;
                AVRational enc_tb = encoder_context->codec_context[stream_index]->time_base;
                frame_rescale_time_base(frame, dec_tb, enc_tb);
            }

            /* push the decoded frame into the filtergraph */
            if (av_buffersrc_add_frame_flags(buffersrc_ctx, frame, AV_BUFFERSRC_FLAG_KEEP_REF) < 0) {
                elv_err("Failure in feeding the filtergraph, url=%s", p->url);
                break;
            }

            if (i < 0) {
                ret = overlay_push_canvas(decoder_context, p, frame);
                if (ret != eav_success) {
                    av_frame_free(&filt_frame);
                    av_frame_free(&frame);
                    return ret;
                }
            }

            /* pull filtered frames from the filtergraph */
            while (1) {
                ret = av_buffersink_get_frame(buffersink_ctx, filt_frame);
                if (ret == AVERROR(EAGAIN)) {
                    break;
                }

                if (ret == AVERROR_EOF) {
                    elv_log("GOT EOF buffersink url=%s, xc_type=%d, format=%s", p->url, p->xc_type, p->format);
                    break;
                }
                if (ret < 0) {
                    av_frame_free(&filt_frame);
                    av_frame_free(&frame);
                    return eav_receive_filter_frame;
                }

                if (i < 0 && !prep_video_frame_before_encode(decoder_context, encoder_context,
                        buffersink_ctx, filt_frame, stream_index, p)) {
                    av_frame_unref(filt_frame);
                    continue;
                }

                dump_frame(i >= 0, stream_index,
                    "FILT ", codec_context->frame_num, filt_frame, debug_frame_level);

                ret = encode_frame(decoder_context, encoder_context, filt_frame, stream_index, p, debug_frame_level);
                av_frame_unref(filt_frame);
                if (ret == eav_write_frame) {
                    av_frame_free(&filt_frame);
                    av_frame_free(&frame);
                    return ret;
                }
            }
        }
        av_frame_unref(frame);
    }

    /* Specific draining for bwdif which still retains frames at EOF. */
    if (i < 0 && !p->bypass_transcoding && p->deinterlace != dif_none) {
        ret = av_buffersrc_add_frame_flags(buffersrc_ctx, NULL, 0);
        if (ret >= 0) {
            while ((ret = av_buffersink_get_frame(buffersink_ctx, filt_frame)) >= 0) {
                if (!prep_video_frame_before_encode(decoder_context, encoder_context,
                        buffersink_ctx, filt_frame, stream_index, p)) {
                    av_frame_unref(filt_frame);
                    continue;
                }
                ret = encode_frame(decoder_context, encoder_context, filt_frame, stream_index, p, debug_frame_level);
                av_frame_unref(filt_frame);
                if (ret != eav_success) {
                    av_frame_free(&filt_frame);
                    av_frame_free(&frame);
                    return ret;
                }
            }
        }
        if (ret < 0 && ret != AVERROR_EOF && ret != AVERROR(EAGAIN)) {
            av_frame_free(&filt_frame);
            av_frame_free(&frame);
            return eav_receive_filter_frame;
        }
    }

    /*
     * A two-input overlay holds the last frame until it knows the canvas has no later frame, so with an overlay
     * canvas both sources are closed here and the graph drained. Other graphs are left open, as before.
     */
    if (i < 0 && overlay_close_sources(decoder_context)) {
        while (1) {
            ret = av_buffersink_get_frame(buffersink_ctx, filt_frame);
            if (ret < 0) {
                if (ret != AVERROR_EOF && ret != AVERROR(EAGAIN))
                    elv_err("Failed to drain the filter graph ret=%d url=%s", ret, p->url);
                break;
            }
            if (!prep_video_frame_before_encode(decoder_context, encoder_context,
                    buffersink_ctx, filt_frame, stream_index, p)) {
                av_frame_unref(filt_frame);
                continue;
            }
            dump_frame(0, stream_index, "FILT DRAIN", codec_context->frame_num, filt_frame, debug_frame_level);
            ret = encode_frame(decoder_context, encoder_context, filt_frame, stream_index, p, debug_frame_level);
            av_frame_unref(filt_frame);
            if (ret == eav_write_frame) {
                av_frame_free(&filt_frame);
                av_frame_free(&frame);
                return ret;
            }
        }
    }

    av_frame_free(&filt_frame);
    av_frame_free(&frame);
    return crop_rc;
}

int
should_stop_decoding(
    AVPacket *input_packet,
    coderctx_t *decoder_context,
    coderctx_t *encoder_context,
    xcparams_t *params,
    int64_t audio_frames_read,
    int64_t video_frames_read,
    int *frames_read_past_duration,
    int frames_allowed_past_duration)
{
    int64_t input_packet_rel_pts = 0;
    int stream_index = input_packet->stream_index;

    if (decoder_context->cancelled)
        return 1;

    if (stream_index != decoder_context->video_stream_index &&
        selected_decoded_audio(decoder_context, stream_index) < 0)
        return 0;

    if (stream_index == decoder_context->video_stream_index &&
        (params->xc_type & xc_video)) {
        if (decoder_context->video_input_start_pts == AV_NOPTS_VALUE) {
            decoder_context->video_input_start_pts = input_packet->pts;
            elv_log("video_input_start_pts=%"PRId64" flags=%d dts=%"PRId64,
                decoder_context->video_input_start_pts, input_packet->flags, input_packet->dts);
        }

        input_packet_rel_pts = input_packet->pts - decoder_context->video_input_start_pts;
    } else if (selected_decoded_audio(decoder_context, stream_index) >= 0 &&
        params->xc_type & xc_audio) {
        if (decoder_context->audio_input_start_pts[stream_index] == AV_NOPTS_VALUE) {
            decoder_context->audio_input_start_pts[stream_index] = input_packet->pts;
            elv_log("stream_index=%d audio_input_start_pts=%"PRId64,
                stream_index, decoder_context->audio_input_start_pts[stream_index]);
        }

        input_packet_rel_pts = input_packet->pts - decoder_context->audio_input_start_pts[stream_index];
    }

    /* PENDING (RM) for some of the live feeds (like RTMP) we need to scale input_packet_rel_pts */
    if (params->duration_ts != -1 &&
        input_packet->pts != AV_NOPTS_VALUE &&
        input_packet_rel_pts >= params->start_time_ts + params->duration_ts) {

        (*frames_read_past_duration) ++;
        elv_dbg("DURATION OVER param start_time=%"PRId64" duration=%"PRId64" pkt pts=%"PRId64" rel_pts=%"PRId64" "
                "audio_frames_read=%"PRId64", video_frames_read=%"PRId64", past_duration=%d",
                params->start_time_ts, params->duration_ts, input_packet->pts, input_packet_rel_pts,
                audio_frames_read, video_frames_read, *frames_read_past_duration);

        /* If it is a bypass simply return since there is no decoding/encoding involved */
        if (params->bypass_transcoding)
            return 1;

        /* Allow decoding past specified duration to accommodate reordered packets */
        if (*frames_read_past_duration > frames_allowed_past_duration) {
            elv_dbg("frames_read_past_duration=%d, frames_allowed_past_duration=%d",
                        *frames_read_past_duration, frames_allowed_past_duration);
            return 1;
        }
    }

    if (input_packet->pts != AV_NOPTS_VALUE) {
        if (selected_decoded_audio(decoder_context, stream_index) >= 0 &&
            params->xc_type & xc_audio)
            encoder_context->audio_last_pts_read[stream_index] = input_packet->pts;
        else if (stream_index == decoder_context->video_stream_index &&
            params->xc_type & xc_video)
            encoder_context->video_last_pts_read = input_packet->pts;
    }
    return 0;
}

static int
skip_until_start_time_pts(
    coderctx_t *decoder_context,
    AVPacket *input_packet,
    xcparams_t *params)
{
    /* If start_time_ts > 0 and it is a bypass skip here
     * Also if start_time_ts > 0 and skip_decoding is set then skip here
     */
    if (params->start_time_ts <= 0 || (!params->skip_decoding && !params->bypass_transcoding))
        return 0;

    /* If the format is not dash/hls then return.
     * For dash/hls format, we know the mezzanines are generated by avpipe
     * and there is no BFrames in mezzanines. Therefore, it is safe to skip
     * the frame without decoding the frame.
     */
    if (strcmp(params->format, "dash") && strcmp(params->format, "hls"))
        return 0;

    int64_t input_start_pts;
    if (params->xc_type == xc_video)
        input_start_pts = decoder_context->video_input_start_pts;
    else
        input_start_pts = decoder_context->audio_input_start_pts[input_packet->stream_index];

    const int64_t packet_in_pts_offset = input_packet->pts - input_start_pts;

    int tolerance = segmentation_tolerance(decoder_context, input_packet->stream_index);

    /* Drop frames before the desired 'start_time' */
    if (packet_in_pts_offset + tolerance < params->start_time_ts) {
        elv_dbg("PREDECODE SKIP frame early stream_index=%d, pts=%" PRId64 ", start_time_ts=%" PRId64
            ", input_start_pts=%" PRId64 ", packet_in_pts_offset=%" PRId64,
            input_packet->stream_index,
            input_packet->pts, params->start_time_ts,
            input_start_pts, packet_in_pts_offset);
        return 1;
    }

    return 0;
}

static int
skip_for_sync(
    coderctx_t *decoder_context,
    AVPacket *input_packet,
    xcparams_t *params)
{
    if (params->sync_audio_to_stream_id < 0)
        return 0;

    /* No need to sync if:
     * - it is not a live source (mpegts, rtmp, srt, rtp)
     * - or it is already synced
     * - or format is not fmp4-segment.
     */
    if (!is_live_source(decoder_context) ||
        decoder_context->is_av_synced ||
        strcmp(params->format, "fmp4-segment"))
        return 0;

    /* Check if the packet is video and it is a key frame */
    if (input_packet->stream_index == decoder_context->video_stream_index) {
        /* first_key_frame_pts points to first video key frame. */
        if (decoder_context->first_key_frame_pts == AV_NOPTS_VALUE &&
            input_packet->flags == AV_PKT_FLAG_KEY) {
            avpipe_io_handler_t *in_handlers = decoder_context->in_handlers;
            decoder_context->first_key_frame_pts = input_packet->pts;
            decoder_context->inctx->first_key_frame_pts = decoder_context->first_key_frame_pts;
            elv_log("PTS first_key_frame_pts=%"PRId64" sidx=%d flags=%d dts=%"PRId64,
                decoder_context->first_key_frame_pts, input_packet->stream_index, input_packet->flags, input_packet->dts);

            if (in_handlers->avpipe_stater)
                in_handlers->avpipe_stater(decoder_context->inctx, input_packet->stream_index, in_stat_first_keyframe_pts);

            dump_packet(0, "SYNC ", input_packet, 1);
            return 0;
        }
        if (decoder_context->first_key_frame_pts == AV_NOPTS_VALUE) {
            dump_packet(0, "SYNC SKIP ", input_packet, 1);
            return 1;
        }
        return 0;
    }

    /* We are processing the audio packets now.
     * Skip until the audio PTS has reached the first video key frame PTS
     *
     * PENDING(SS) - this fails in several cases:
     * - if audio PTS is muxed ahead of video
     * - if audio and video PTS start right at the wrap point for example:
     *   - first video PTS: 8,589,927,600  (just before wrap)
     *   - first audio PTS:         2,788  (just after wrap)
     */
    if (decoder_context->first_key_frame_pts == AV_NOPTS_VALUE ||
        input_packet->pts < decoder_context->first_key_frame_pts) {
        elv_log("PTS SYNC SKIP audio_pts=%"PRId64" first_key_frame_pts=%"PRId64,
            input_packet->pts, decoder_context->first_key_frame_pts);
        dump_packet(1, "SYNC SKIP ", input_packet, 1);
        return 1;
    }

    decoder_context->is_av_synced = 1;
    elv_log("PTS first_audio_frame_pts=%"PRId64, input_packet->pts);
    return 0;
}


/**
 * @brief   formats a base64 encoded data url.
 *
 * @param   filt_buf            buffer to receive the base64 encoded data url, caller has to free the buffer
 * @param   filt_buf_size       size of output buffer
 * @param   img_buf             input buffer containing binary image data
 * @param   img_buf_size        size of input buffer
 * @param   img_type            value from enum image_type
 *
 * @return  Returns length of filt_buf if transcoding is successful, otherwise -1.
 */
static int
get_overlay_filter_string(
    char **filt_buf,
    char *img_buf,
    int img_buf_size,
    int img_type)
{
    const char* data_template = "data\\:%s;base64,%s";
    char* encoded_data = NULL;
    int encoded_data_length = base64encode_len(img_buf_size);
    int ret = 0;
    int n = 0;
    int filt_buf_size;

    encoded_data = malloc(encoded_data_length + 1);
    base64encode(encoded_data, img_buf, img_buf_size);

    ret = filt_buf_size = encoded_data_length + 128;
    *filt_buf = (char *) calloc(filt_buf_size, 1);
    switch(img_type){
        case png_image:
        {
            n = snprintf(*filt_buf, filt_buf_size, data_template, "image/png", encoded_data);
            if (n < 0 || n >= filt_buf_size){
                elv_err("snprintf overflow for png, need %u", n);
                ret = -1;
            }
            goto cleanup;
        }
        case jpg_image:
        {
            n = snprintf(*filt_buf, filt_buf_size, data_template, "image/jpg", encoded_data);
            if (n < 0 || n >= filt_buf_size){
                elv_err("snprintf overflow for jpg, need %u", n);
                ret = -1;
            }
            goto cleanup;
        }
        case gif_image:
        {
            snprintf(*filt_buf, filt_buf_size, data_template, "image/gif", encoded_data);
            if (n < 0 || n >= filt_buf_size){
                elv_err("snprintf overflow for gif, need %u", n);
                ret = -1;
            }
            goto cleanup;
        }
        default:
            elv_log("get_overlay_filter_string passed invalid type %d", img_type);
            ret = -1;
            goto cleanup;
    }
cleanup:
    free(encoded_data);
    return ret;
}

static int
get_filter_str(
    char **filter_str,
    coderctx_t *decoder_context,
    coderctx_t *encoder_context,
    xcparams_t *params)
{
    *filter_str = NULL;

    // Validate filter compatibility
    // Note these filters can theoretically be made to work together but not a real use case
    if (params->rotate > 0 || params->deinterlace != dif_none) {
        if ((params->watermark_text && *params->watermark_text != '\0') ||
            (params->watermark_overlay && params->watermark_overlay[0] != '\0')) {
            elv_err("Incompatible filter parameters - watermark not supported with rotate and deinterlacing");
            return eav_param;
        }
        if (params->rotate > 0 && params->deinterlace != dif_none) {
            elv_err("Incompatible filter parameters - both rotate and deinterlacing");
            return eav_param;
        }
    }

    //  General syntax for the bwdif filter:
    //  "bwdif=mode=send_frame:parity=auto:deint=all"
    switch (params->deinterlace) {
        case dif_bwdif:
            *filter_str = strdup("bwdif=mode=send_field");
            return eav_success;
        case dif_bwdif_frame:
            *filter_str = strdup("bwdif=mode=send_frame");
            return eav_success;
        default:
            // Nothing to do
            break;
    }

    if (params->rotate > 0) {
        switch (params->rotate) {
        case 90:
            *filter_str = strdup("transpose=1");                // 90 degree rotation
            return eav_success;
        case 180:
            *filter_str = strdup("transpose=1,transpose=1");    // 180 degree rotation
            return eav_success;
        case 270:
            *filter_str = strdup("transpose=2");                // 270 degree rotation
            return eav_success;
        default:
            elv_err("Invalid param rotate=%d", params->rotate);
            return eav_param;
        }
    }

    if ((params->watermark_text && *params->watermark_text != '\0') ||
            (params->watermark_timecode && *params->watermark_timecode != '\0')) {
        char local_filter_str[FILTER_STRING_SZ];
        int shadow_x = 0;
        int shadow_y = 0;
        int font_size = 0;
        const char* filterTemplate =
            "scale=%d:%d, drawtext=text='%s':fontcolor=%s:fontsize=%d:x=%s:y=%s:shadowx=%d:shadowy=%d:shadowcolor=%s:alpha=0.65";
        int ret = 0;

        /* Return an error if one of the watermark params is not set properly */
        if ((!params->watermark_font_color || *params->watermark_font_color == '\0') ||
            (!params->watermark_xloc || *params->watermark_xloc == '\0') ||
            (params->watermark_relative_sz > 1 || params->watermark_relative_sz < 0) ||
            (!params->watermark_yloc || *params->watermark_yloc == '\0') ||
            (params->watermark_shadow && (!params->watermark_shadow_color || *params->watermark_shadow_color == '\0'))) {
            elv_err("Watermark params are not set correctly. color=\"%s\", relative_size=\"%f\", xloc=\"%s\", yloc=\"%s\", shadow=%d, shadow_color=\"%s\", url=%s",
                params->watermark_font_color != NULL ? params->watermark_font_color : "",
                params->watermark_relative_sz,
                params->watermark_xloc != NULL ? params->watermark_xloc : "",
                params->watermark_yloc != NULL ? params->watermark_yloc : "",
                params->watermark_shadow,
                params->watermark_shadow_color != NULL ? params->watermark_shadow_color : "", params->url);
            return eav_filter_string_init;
        }

        font_size = (int) (params->watermark_relative_sz * encoder_context->codec_context[encoder_context->video_stream_index]->height);
        if (params->watermark_shadow) {
            /* Calculate shadow x and y */
            shadow_x = shadow_y = font_size*DRAW_TEXT_SHADOW_OFFSET;
        }

        /* If timecode params are set then apply them, otherwise apply text watermark params */
        if (params->watermark_timecode && *params->watermark_timecode != '\0') {
            filterTemplate = "scale=%d:%d, drawtext=timecode='%s':rate=%f:fontcolor=%s:fontsize=%d:x=%s:y=%s:shadowx=%d:shadowy=%d:shadowcolor=%s:alpha=0.65";

            if (params->watermark_timecode_rate <= 0) {
                elv_err("Watermark timecode params are not set correctly, rate=%f, url=%s", params->watermark_timecode_rate, params->url);
                return eav_filter_string_init;
            }

            ret = snprintf(local_filter_str, FILTER_STRING_SZ, filterTemplate,
                encoder_context->codec_context[encoder_context->video_stream_index]->width,
                encoder_context->codec_context[encoder_context->video_stream_index]->height,
                params->watermark_timecode, params->watermark_timecode_rate, params->watermark_font_color, font_size,
                params->watermark_xloc, params->watermark_yloc,
                shadow_x, shadow_y, params->watermark_shadow_color);
        } else {
            ret = snprintf(local_filter_str, FILTER_STRING_SZ, filterTemplate,
                encoder_context->codec_context[encoder_context->video_stream_index]->width,
                encoder_context->codec_context[encoder_context->video_stream_index]->height,
                params->watermark_text, params->watermark_font_color, font_size,
                params->watermark_xloc, params->watermark_yloc,
                shadow_x, shadow_y, params->watermark_shadow_color);
        }

        elv_dbg("filterstr=%s, len=%d, x=%s, y=%s, relative-size=%f, ret=%d",
            local_filter_str, strlen(local_filter_str), params->watermark_xloc,
            params->watermark_yloc, params->watermark_relative_sz, ret);
        if (ret < 0) {
            return eav_filter_string_init;
        } else if (ret >= FILTER_STRING_SZ) {
            elv_dbg("Not enough memory for watermark filter");
            return eav_filter_string_init;
        }
        *filter_str = (char *) calloc(strlen(local_filter_str)+1, 1);
        strcpy(*filter_str, local_filter_str);
    } else if (params->watermark_overlay && params->watermark_overlay[0] != '\0') {
        char *filt_buf = NULL;
        int filt_buf_size;
        int filt_str_len;

        /*
         * Create an overlay filter that expects the image be sized for the source video - apply the
         * overlay first and then scale the result.
         *
         * - movie='%s': overlay image, assumed same size as input
         * - scale=%d:%d: output resolution
         *
         * Previous filter:
         * "[in] scale=%d:%d [in-1]; movie='%s', setpts=PTS [over]; [in-1] setpts=PTS [in-1a]; [in-1a][over]  overlay='%s:%s:alpha=0.1' [out]";
         */
        const char * filt_template =
            "movie='%s', setpts=PTS[ov]; [in][ov] overlay=%s:%s:format=auto:alpha=0.1, scale=%d:%d [out]";

        /* Return an error if one of the watermark params is not set properly */
        if ((!params->watermark_xloc || *params->watermark_xloc == '\0') ||
            (params->watermark_overlay_type == unknown_image) ||
            (!params->watermark_yloc || *params->watermark_yloc == '\0')) {
            elv_err("Watermark overlay params are not set correctly. overlay_type=\"%d\", xloc=\"%s\", yloc=\"%s\", url=%s",
                params->watermark_overlay_type,
                params->watermark_xloc != NULL ? params->watermark_xloc : "",
                params->watermark_yloc != NULL ? params->watermark_yloc : "", params->url);
            return eav_filter_string_init;
        }

        filt_buf_size = get_overlay_filter_string(&filt_buf,
            params->watermark_overlay, params->watermark_overlay_len, params->watermark_overlay_type);
        if (filt_buf_size < 0)
            return eav_filter_string_init;

        filt_str_len = filt_buf_size+FILTER_STRING_SZ;
        *filter_str = (char *) calloc(filt_str_len, 1);
        int ret = snprintf(*filter_str, filt_str_len, filt_template,
                        filt_buf,
                        params->watermark_xloc, params->watermark_yloc,
                        encoder_context->codec_context[encoder_context->video_stream_index]->width,
                        encoder_context->codec_context[encoder_context->video_stream_index]->height);
        free(filt_buf);
        if (ret < 0) {
            free(*filter_str);
            return eav_filter_string_init;
        } else if (ret >= filt_str_len) {
            free(*filter_str);
            elv_dbg("Not enough memory for overlay watermark filter");
            return eav_filter_string_init;
        }
    } else {
        if (!encoder_context->codec_context[encoder_context->video_stream_index]) {
            elv_err("Failed to make filter string, invalid codec context (check params), url=%s", params->url);
            return eav_filter_string_init;
        }
        *filter_str = (char *) calloc(FILTER_STRING_SZ, 1);
        if (params->vertical) {
            int enc_height = encoder_context->codec_context[encoder_context->video_stream_index]->height;
            sprintf(*filter_str, "scale=-2:%d,crop=%d:ih:200:0",
                enc_height, crop_calc_width(enc_height));
        } else {
            sprintf(*filter_str, "scale=%d:%d",
                encoder_context->codec_context[encoder_context->video_stream_index]->width,
                encoder_context->codec_context[encoder_context->video_stream_index]->height);
        }
        int ret = append_fade_filter(*filter_str, FILTER_STRING_SZ, encoder_context, params);
        if (ret != 0) {
            free(*filter_str);
            return ret;
        }
        ret = overlay_append_filter(*filter_str, FILTER_STRING_SZ, decoder_context, encoder_context, params);
        if (ret != 0) {
            free(*filter_str);
            return ret;
        }
        elv_dbg("FILTER str=%s", *filter_str);
    }

    return 0;
}

/*
 * The general flow of transcoding:
 *
 * - read a packet from the input - the packet PTS/DTS is in the timebase of the source
 * - decode the packet into a frame - the frame PTS is in the timebase of the source (some decoders will preserve
 *   the DTS of the original packet in frame->packet_dts, also in the timebase of the source)
 * - rescale it to the desired timebase of the encoder using the decoder codec_context timebase as a source
 *   and the encoder codec_context timebase as a target
 * - send the frame to the filter (if applicable) - the filter will interpret the frame in the
 *   timebase specified in filter args (so filter args timebase must specify the timebase of the encoder)
 *   and will return the filtered frame in the timebase of the encoder
 * - send the frame to the encoder - the encoder will output the frame in its timebase
 * - in special cases where the output package format requires a specific timebase (for example MPEGTS
 *   requires 1/90000) so the frame can be rescaled before sending to the packager using the encoder
 *   codec context timebase as source and the output stream timebase as target
 */
int
avpipe_xc(
    xctx_t *xctx,
    int do_instrument)
{
    /* Set scale filter */
    char *filter_str = NULL;
    coderctx_t *decoder_context = &xctx->decoder_ctx;
    coderctx_t *encoder_context = &xctx->encoder_ctx;
    xcparams_t *params = xctx->params;
    int debug_frame_level = params->debug_frame_level;
    avpipe_io_handler_t *in_handlers = xctx->in_handlers;
    avpipe_io_handler_t *out_handlers = xctx->out_handlers;
    ioctx_t *inctx = xctx->inctx;
    int rc = 0;
    int av_read_frame_rc = 0;
    int nretries = 0;
    AVPacket *input_packet = NULL;

    /*
     * Cancelled before the run started (XcCancel between XcInit and XcRun) - return before opening the input
     */
    if (decoder_context->cancelled) {
        elv_dbg("avpipe_xc cancelled before start, url=%s", params->url ? params->url : "");
        return eav_cancelled;
    }

    if (!params->url || params->url[0] == '\0' ||
        in_handlers->avpipe_opener(params->url, inctx) < 0) {
        elv_err("Failed to open avpipe input \"%s\"", params->url != NULL ? params->url : "");
        rc = eav_open_input;
        return rc;
    }

    if ((rc = prepare_decoder(&xctx->decoder_ctx,
            in_handlers, inctx, params, params->seekable, 1)) != eav_success) {
        elv_err("Failure in preparing decoder, url=%s, rc=%d", params->url, rc);
        return rc;
    }

    // Set up "copy" (bypass) encoder for MPEGTS
    if (params->copy_mpegts) {
        cp_ctx_t *cp_ctx = &xctx->cp_ctx;

        rc = copy_mpegts_prepare_encoder(cp_ctx, &xctx->decoder_ctx, out_handlers, inctx, params);

        if (rc != eav_success) {
            elv_err("Failure in preparing copy encoder, url=%s, rc=%d", params->url, rc);
            return rc;
        }

        elv_channel_init(&cp_ctx->ch, 10000, (free_elem_f) av_packet_free);

        /* Create threads for the MPEGTS bypass encoder */
        pthread_create(&cp_ctx->thread_id, NULL, copy_mpegts_func, xctx);
    }

    if ((rc = prepare_encoder(&xctx->encoder_ctx,
        &xctx->decoder_ctx, out_handlers, inctx, params)) != eav_success) {
        elv_err("Failure in preparing encoder, url=%s, rc=%d", params->url, rc);
        return rc;
    }

    elv_channel_init(&xctx->vc, 10000, (free_elem_f) av_packet_free);
    elv_channel_init(&xctx->ac, 10000, (free_elem_f) av_packet_free);

    /* Create threads for decoder and encoder */
    pthread_create(&xctx->vthread_id, NULL, transcode_video_func, xctx);
    pthread_create(&xctx->athread_id, NULL, transcode_audio_func, xctx);

    if (!params->bypass_transcoding &&
        (params->xc_type & xc_video)) {
        if ((rc = overlay_prepare(decoder_context, encoder_context, params)) != eav_success) {
            goto xc_done;
        }

        if ((rc = get_filter_str(&filter_str, decoder_context, encoder_context, params)) != eav_success) {
            goto xc_done;
        }

        if ((rc = init_video_filters(filter_str, decoder_context, encoder_context, xctx->params)) != eav_success) {
            free(filter_str);
            elv_err("Failed to initialize video filter, url=%s", params->url);
            goto xc_done;
        }
        free(filter_str);

        /* Find and store crop filter context for per-frame send_command */
        if (params->vertical) {
            if ((rc = crop_get_context(decoder_context, params)) != 0) {
                goto xc_done;
            }
        }

        if ((rc = overlay_bind(decoder_context, params)) != eav_success) {
            goto xc_done;
        }
    }

    if (!params->bypass_transcoding &&
        (params->xc_type & xc_audio) &&
        params->xc_type != xc_audio_join &&
        params->xc_type != xc_audio_pan &&
        params->xc_type != xc_audio_merge &&
        (rc = init_audio_filters(decoder_context, encoder_context, xctx->params)) != eav_success) {
        elv_err("Failed to initialize audio filter, url=%s", params->url);
        goto xc_done;
    }

    if (!params->bypass_transcoding &&
        params->xc_type == xc_audio_pan &&
        (rc = init_audio_pan_filters(xctx->params->filter_descriptor, decoder_context, encoder_context)) != eav_success) {
        elv_err("Failed to initialize audio pan filter, url=%s", params->url);
        goto xc_done;
    }

    if (!params->bypass_transcoding &&
        params->xc_type == xc_audio_join &&
        (rc = init_audio_join_filters(decoder_context, encoder_context, xctx->params)) != eav_success) {
        elv_err("Failed to initialize audio join filter, url=%s", params->url);
        goto xc_done;
    }

    if (!params->bypass_transcoding &&
        params->xc_type == xc_audio_merge &&
        (rc = init_audio_merge_pan_filters(xctx->params->filter_descriptor, decoder_context, encoder_context)) != eav_success) {
        elv_err("Failed to initialize audio merge pan filter, url=%s", params->url);
        goto xc_done;
    }

    if ((params->xc_type & xc_video) &&
        avformat_write_header(encoder_context->format_context, NULL) != eav_success) {
        elv_err("Failed to write video output file header, url=%s", params->url);
        rc = eav_write_header;
        goto xc_done;
    }

    if (params->xc_type & xc_audio) {
        for (int i=0; i<encoder_context->n_audio_output; i++) {
            if (avformat_write_header(encoder_context->format_context2[i], NULL) != eav_success) {
                elv_err("Failed to write audio output file header, url=%s", params->url);
                rc = eav_write_header;
                goto xc_done;
            }
        }
    }

    if (params->copy_mpegts) {
        cp_ctx_t *cp_ctx = &xctx->cp_ctx;
        rc = avformat_write_header(cp_ctx->encoder_ctx.format_context, NULL);
        if (rc != eav_success) {
            rc = eav_write_header;
            goto xc_done;
        }

    }

    int video_stream_index = decoder_context->video_stream_index;
    if (params->xc_type & xc_video) {

        /* Use avg_frame_rate if available, otherwise fall back to r_frame_rate (e.g. MXF files) */
        AVRational dec_frame_rate = decoder_context->format_context->streams[video_stream_index]->avg_frame_rate;
        if (dec_frame_rate.num == 0)
            dec_frame_rate = decoder_context->format_context->streams[video_stream_index]->r_frame_rate;

        AVRational enc_frame_rate = encoder_context->format_context->streams[0]->avg_frame_rate;
        if (enc_frame_rate.num == 0)
            enc_frame_rate = dec_frame_rate;

        if (decoder_context->format_context->streams[video_stream_index]->avg_frame_rate.num != 0 &&
            av_cmp_q(decoder_context->format_context->streams[video_stream_index]->r_frame_rate, decoder_context->format_context->streams[video_stream_index]->avg_frame_rate)) {
            elv_warn("frame rate discrepancy r=%d/%d avg=%d/%d url=%s",
                decoder_context->format_context->streams[video_stream_index]->r_frame_rate.num, decoder_context->format_context->streams[video_stream_index]->r_frame_rate.den,
                decoder_context->format_context->streams[video_stream_index]->avg_frame_rate.num, decoder_context->format_context->streams[video_stream_index]->avg_frame_rate.den, params->url);
        }

        int enc_calc_frame_duration = 0;
        if (dec_frame_rate.num != 0 &&
            enc_frame_rate.num != 0 &&
            decoder_context->stream[video_stream_index]->time_base.num != 0 &&
            encoder_context->stream[video_stream_index]->time_base.num != 0) {

            AVRational enc_frame_duration_rat = av_mul_q(av_inv_q(encoder_context->stream[video_stream_index]->time_base), av_inv_q(enc_frame_rate));
            if (enc_frame_duration_rat.den != 1) {
                elv_warn("frame duration (encoder) not integer %d/%d", enc_frame_duration_rat.num, enc_frame_duration_rat.den);
            }

            AVRational dec_frame_duration_rat = av_mul_q(av_inv_q(decoder_context->stream[video_stream_index]->time_base), av_inv_q(dec_frame_rate));
            if (dec_frame_duration_rat.den != 1) {
                elv_warn("frame duration (decoder) not integer %d/%d", dec_frame_duration_rat.num, dec_frame_duration_rat.den);
            }

            encoder_context->calculated_frame_duration = enc_calc_frame_duration = enc_frame_duration_rat.num / enc_frame_duration_rat.den; // Possibly imprecise but warned above
            decoder_context->calculated_frame_duration = dec_frame_duration_rat.num / dec_frame_duration_rat.den; // Possibly imprecise but warned above

        } else {
            elv_err("frame rate and timebase not properly set dec timebase=%d/%d frame_rate=%d/%d enc timebase=%d/%d frame_rate=%d/%d",
                decoder_context->stream[video_stream_index]->time_base.num, decoder_context->stream[video_stream_index]->time_base.den,
                dec_frame_rate.num, dec_frame_rate.den,
                encoder_context->stream[video_stream_index]->time_base.num, encoder_context->stream[video_stream_index]->time_base.den,
                enc_frame_rate.num, enc_frame_rate.den);
            rc = eav_codec_context;
            goto xc_done;
        }

        if (params->video_frame_duration_ts > 0) {
            encoder_context->calculated_frame_duration = params->video_frame_duration_ts;
        }
        elv_log("calculated_frame_duration enc=%d (%d) dec=%d", encoder_context->calculated_frame_duration, enc_calc_frame_duration, decoder_context->calculated_frame_duration);
    }

    xctx->do_instrument = do_instrument;
    xctx->debug_frame_level = debug_frame_level;

#if INPUT_IS_SEEKABLE
    /* Seek to start position */
    if (params->start_time_ts > 0) {
        if (av_seek_frame(decoder_context->format_context,
                decoder_context->video_stream_index, params->start_time_ts, SEEK_SET) < 0) {
            elv_err("Failed seeking to desired start frame, url=%s", params->url);
            rc = eav_seek;
            goto xc_done;
        }
    }
#endif

    if (params->start_time_ts != -1) {
        if (params->xc_type == xc_video)
            encoder_context->format_context->start_time = params->start_time_ts;
        if (params->xc_type & xc_audio) {
            for (int i=0; i<encoder_context->n_audio_output; i++)
               encoder_context->format_context2[i]->start_time = params->start_time_ts;
        }
        /* PENDING (RM) add new start_time_ts for audio */
    }

    decoder_context->video_input_start_pts = AV_NOPTS_VALUE;
    decoder_context->video_duration = -1;
    encoder_context->audio_duration = -1;
    encoder_context->video_encoder_prev_pts = -1;
    decoder_context->first_decoding_video_pts = AV_NOPTS_VALUE;
    encoder_context->first_encoding_video_pts = -1;
    encoder_context->video_pts = AV_NOPTS_VALUE;

    for (int j=0; j<MAX_STREAMS; j++) {
        decoder_context->first_decoding_audio_pts[j] = AV_NOPTS_VALUE;
        encoder_context->first_encoding_audio_pts[j] = AV_NOPTS_VALUE;
        decoder_context->audio_input_start_pts[j] = AV_NOPTS_VALUE;
        encoder_context->audio_pts[j] = AV_NOPTS_VALUE;
        encoder_context->first_read_packet_pts[j] = AV_NOPTS_VALUE;
        encoder_context->audio_last_pts_sent_encode[j] = AV_NOPTS_VALUE;
        encoder_context->audio_last_pts_encoded[j] = AV_NOPTS_VALUE;
    }
    decoder_context->first_key_frame_pts = AV_NOPTS_VALUE;
    decoder_context->is_av_synced = 0;
    encoder_context->video_last_pts_sent_encode = -1;

    int64_t video_last_dts = 0;
    int frames_read_past_duration = 0;
    const int frames_allowed_past_duration = 5;

    /* If there is a transcoding error, break the main loop */
    while (!xctx->err) {
        input_packet = av_packet_alloc();
        if (!input_packet) {
            elv_err("Failed to allocated memory for AVPacket, url=%s", params->url);
            return eav_mem_alloc;
        }

        rc = av_read_frame(decoder_context->format_context, input_packet);

        if ((rc == AVERROR(EAGAIN) || rc == AVERROR_INVALIDDATA) && nretries < MAX_FRAME_READ_RETRIES) {
            if (nretries % 10 == 0) {
                elv_warn("packet unreadable or corrupt - %s (%d) retries=%d", av_err2str(rc), rc, nretries);
            }
            nretries ++;
            continue;
        }
        if (rc < 0) {
            av_packet_free(&input_packet);
            av_read_frame_rc = rc;
            if (rc == AVERROR_EOF || rc == -1) {
                elv_log("av_read_frame() EOF or -1 rc=%d, url=%s", rc, params->url);
                rc = eav_success;
            } else {
                elv_err("av_read_frame() rc=%d, url=%s", rc, params->url);
                if (rc == AVERROR(ETIMEDOUT))
                    rc = eav_io_timeout;
                else
                    rc = eav_read_input;
            }
            break;
        }
        nretries = 0;

        if (input_packet->flags & AV_PKT_FLAG_CORRUPT) {
            elv_warn("packet corrupt pts=%"PRId64, input_packet->pts);
            av_packet_free(&input_packet);
            continue;
        }

        const char *st = stream_type_str(encoder_context, input_packet->stream_index);
        int stream_index = input_packet->stream_index;

        /* Unwrap MPEGTS timestamps into a monotonic timeline */
        if (stream_index >= 0 && stream_index < MAX_STREAMS) {
            input_packet->pts = pts_unwrap(&decoder_context->pts_unwrapper[stream_index], input_packet->pts);
            input_packet->dts = pts_unwrap(&decoder_context->dts_unwrapper[stream_index], input_packet->dts);
        }

        // Record PTS of first frame read - excute only for the desired stream
        if ((stream_index == decoder_context->video_stream_index && (params->xc_type & xc_video)) ||
            (selected_decoded_audio(decoder_context, stream_index) >= 0 && (params->xc_type & xc_audio))) {

            if (encoder_context->first_read_packet_pts[stream_index] == AV_NOPTS_VALUE && input_packet->pts != AV_NOPTS_VALUE) {
                encoder_context->first_read_packet_pts[stream_index] = input_packet->pts;
                elv_log("PTS first_read_packet_pts=%"PRId64" stream=%d:%d:%s sidx=%d, url=%s",
                    encoder_context->first_read_packet_pts[stream_index], params->xc_type, params->stream_id,
                    st, stream_index, params->url);
            } else if (input_packet->pts != AV_NOPTS_VALUE && input_packet->pts < encoder_context->first_read_packet_pts[stream_index]) {
                /* Due to b-frame reordering */
                encoder_context->first_read_packet_pts[stream_index] = input_packet->pts;
                elv_log("PTS first_read_packet reorder new=%"PRId64" stream=%d:%d:%s, url=%s",
                    encoder_context->first_read_packet_pts, params->xc_type, params->stream_id, st, params->url);
            }
        }

        /* This is a very special case, sometimes pts is not set but dts has a value. */
        if (input_packet->pts == AV_NOPTS_VALUE &&
            input_packet->dts != AV_NOPTS_VALUE)
            input_packet->pts = input_packet->dts;

        /* Execute for both audio and video streams:
         * - used for syncing audio to first video key frame
         */
        if (input_packet->stream_index == decoder_context->video_stream_index ||
            selected_decoded_audio(decoder_context, input_packet->stream_index) >= 0) {
            if (skip_for_sync(decoder_context, input_packet, params)) {
                av_packet_unref(input_packet);
                av_packet_free(&input_packet);
                continue;
            }
        }

        // Excute only for the desired stream
        if ((input_packet->stream_index == decoder_context->video_stream_index && (params->xc_type & xc_video)) ||
            (selected_decoded_audio(decoder_context, input_packet->stream_index) >= 0 && (params->xc_type & xc_audio))) {
            // Stop when we reached the desired duration (duration -1 means 'entire input stream')
            // PENDING(SSS) - this logic can be done after decoding where we know concretely that we decoded all frames
            // we need to encode.
            if (should_stop_decoding(input_packet, decoder_context, encoder_context,
                    params, inctx->audio_frames_read, inctx->video_frames_read,
                    &frames_read_past_duration, frames_allowed_past_duration)) {
                av_packet_free(&input_packet);
                if (decoder_context->cancelled)
                    rc = eav_cancelled;
                break;
            }

            /*
             * Skip the input packet if the packet timestamp is smaller than start_time_ts.
             * The fact that avpipe mezzanine generated files don't have B-frames let us to skip before decoding.
             * The assumption here is that the input stream does not have any B-frames, otherwise we can not skip
             * the input packets without decoding.
             * Having this logic (here) before decoding increases the performance and saves CPU.
             * PENDING(RM) - add a validation to check input stream doesn't have any B-frames.
             */
            if (input_packet &&
                params->start_time_ts > 0 &&
                (params->xc_type == xc_video || params->xc_type == xc_audio) &&
                skip_until_start_time_pts(decoder_context, input_packet, params)) {
                    av_packet_unref(input_packet);
                    av_packet_free(&input_packet);
                    continue;
            }
        }

        // Copy MPEGTS first
        if (params->copy_mpegts) {
            xc_frame_t *xc_frame_cp = (xc_frame_t *) calloc(1, sizeof(xc_frame_t));
            (void)packet_clone(input_packet, &xc_frame_cp->packet);
            xc_frame_cp->stream_index = input_packet->stream_index;
            elv_channel_send(xctx->cp_ctx.ch, xc_frame_cp);
        }

        if (input_packet->stream_index == decoder_context->video_stream_index &&
            (params->xc_type & xc_video)) {
            // Video packet
            dump_packet(0, "IN ", input_packet, debug_frame_level);

            inctx->video_frames_read++;
            if (in_handlers->avpipe_stater)
                in_handlers->avpipe_stater(inctx, input_packet->stream_index, in_stat_video_frame_read);

            if (decoder_context->first_key_frame_pts == AV_NOPTS_VALUE &&
                    input_packet->flags == AV_PKT_FLAG_KEY) {
                decoder_context->first_key_frame_pts = input_packet->pts;
                decoder_context->inctx->first_key_frame_pts = decoder_context->first_key_frame_pts;
                elv_log("PTS first_key_frame_pts=%"PRId64" sidx=%d flags=%d dts=%"PRId64,
                    decoder_context->first_key_frame_pts, input_packet->stream_index, input_packet->flags, input_packet->dts);
                if (in_handlers->avpipe_stater)
                    in_handlers->avpipe_stater(decoder_context->inctx, input_packet->stream_index, in_stat_first_keyframe_pts);
            }

            // Assert DTS is growing as expected (accommodate non integer and irregular frame duration)
            if (video_last_dts + input_packet->duration * 1.5 < input_packet->dts &&
                video_last_dts != 0 && input_packet->duration > 0) {
                elv_log("Expected dts == last_dts + duration - video_last_dts=%" PRId64 " duration=%" PRId64 " dts=%" PRId64 " url=%s",
                    video_last_dts, input_packet->duration, input_packet->dts, params->url);
            }
            video_last_dts = input_packet->dts;

            xc_frame_t *xc_frame = (xc_frame_t *) calloc(1, sizeof(xc_frame_t));
            xc_frame->packet = input_packet;
            xc_frame->stream_index = input_packet->stream_index;
            elv_channel_send(xctx->vc, xc_frame);

        } else if (selected_decoded_audio(decoder_context, input_packet->stream_index) >= 0 &&
            params->xc_type & xc_audio) {

            encoder_context->audio_last_dts[input_packet->stream_index] = input_packet->dts;

            dump_packet(1, "IN ", input_packet, debug_frame_level);

            inctx->audio_frames_read++;
            if (in_handlers->avpipe_stater)
                in_handlers->avpipe_stater(inctx, input_packet->stream_index, in_stat_audio_frame_read);

            xc_frame_t *xc_frame = (xc_frame_t *) calloc(1, sizeof(xc_frame_t));
            xc_frame->packet = input_packet;
            xc_frame->stream_index = input_packet->stream_index;
            elv_channel_send(xctx->ac, xc_frame);

        } else {
            if (stream_index == decoder_context->data_scte35_stream_index) {
                uint8_t scte35_command_type;
                int res = parse_scte35_pkt(&scte35_command_type, input_packet);
                if (res < 0) {
                    elv_warn("SCTE [%d] fail to parse pts=%"PRId64" size=%d",
                        input_packet->stream_index, input_packet->pts, input_packet->size);
                } else {
                    char hex_str[2 * input_packet->size + 1];
                    switch (scte35_command_type) {
                    case 4:
                    case 5:
                    case 6:
                        hex_encode(input_packet->data, input_packet->size, hex_str);
                        elv_dbg("SCTE [%d] pts=%"PRId64" duration=%"PRId64" flag=%d size=%d "
                            "data=%s command=%d",
                            input_packet->stream_index, input_packet->pts, input_packet->duration,
                            input_packet->flags, input_packet->size,
                            hex_str, scte35_command_type);

                        if (in_handlers->avpipe_stater) {
                            inctx->data = (uint8_t *)hex_str;
                            in_handlers->avpipe_stater(inctx, input_packet->stream_index, in_stat_data_scte35);
                        }
                        break;
                    }
                }
            } else if (stream_index == decoder_context->data_anc_stream_index) {
                if (debug_frame_level)
                    elv_dbg("ANC [%d] pts=%"PRId64" dts=%"PRId64" size=%d url=%s",
                        stream_index, input_packet->pts, input_packet->dts, input_packet->size, params->url);
                if (in_handlers->avpipe_stater) {
                    AVRational tb = decoder_context->stream[stream_index]->time_base;
                    inctx->anc = (anc_packet_t){
                        .pts = input_packet->pts,
                        .dts = input_packet->dts,
                        .time_base_num = tb.num,
                        .time_base_den = tb.den,
                        .data = input_packet->data,
                        .size = input_packet->size,
                    };
                    in_handlers->avpipe_stater(inctx, stream_index, in_stat_data_anc);
                    inctx->anc = (anc_packet_t){0};  // the packet is freed below
                }
            } else {
                if (debug_frame_level)
                    elv_dbg("Skip stream - packet index=%d, pts=%"PRId64" dts=%"PRId64" url=%s",
                        input_packet->stream_index, input_packet->pts, input_packet->dts, params->url);
            }
            av_packet_free(&input_packet);
        }
    }

xc_done:
    elv_dbg("av_read_frame() av_read_frame_rc=%d, rc=%d, url=%s", av_read_frame_rc, rc, params->url);

    xctx->stop = 1;
    /* Don't purge the channels, let the receiver to drain it */
    elv_channel_close(xctx->vc, 0);
    elv_channel_close(xctx->ac, 0);
    pthread_join(xctx->vthread_id, NULL);
    pthread_join(xctx->athread_id, NULL);

    if (params->copy_mpegts) {
        cp_ctx_t *cp_ctx = &xctx->cp_ctx;
        elv_channel_close(cp_ctx->ch, 0);
        pthread_join(cp_ctx->thread_id, NULL);
    }

    /*
     * Flush all frames, first flush decoder buffers, then encoder buffers by passing NULL frame.
     */
    if (params->xc_type & xc_video && xctx->err != eav_write_frame) {
        int flush_rc = flush_decoder(decoder_context, encoder_context,
            encoder_context->video_stream_index, params, debug_frame_level);
        if (!xctx->err && flush_rc != eav_success)
            xctx->err = flush_rc;
    }
    if (params->xc_type & xc_audio && xctx->err != eav_write_frame) {
        for (int i=0; i<decoder_context->n_audio; i++)
            flush_decoder(decoder_context, encoder_context, encoder_context->audio_stream_index[i], params, debug_frame_level);
    }
    if (params->xc_type & xc_audio_join || params->xc_type & xc_audio_merge) {
        for (int i=0; i<decoder_context->n_audio; i++)
            flush_decoder(decoder_context, encoder_context, decoder_context->audio_stream_index[i], params, debug_frame_level);
    }

    if (!params->bypass_transcoding && (params->xc_type & xc_video) && xctx->err != eav_write_frame)
        encode_frame(decoder_context, encoder_context, NULL, decoder_context->video_stream_index, params, debug_frame_level);
    /* Loop through and flush all audio frames */
    if (!params->bypass_transcoding && params->xc_type & xc_audio && xctx->err != eav_write_frame) {
        for (int i=0; i<decoder_context->n_audio; i++)
            encode_frame(decoder_context, encoder_context, NULL, decoder_context->audio_stream_index[i], params, debug_frame_level);
    }

    dump_trackers(decoder_context->format_context, encoder_context->format_context);

    if ((params->xc_type & xc_video) && rc == eav_success)
        av_write_trailer(encoder_context->format_context);
    if ((params->xc_type & xc_audio) && rc == eav_success) {
        for (int i=0; i<encoder_context->n_audio_output; i++)
            av_write_trailer(encoder_context->format_context2[i]);
    }

    /* Purge the audio/video channels */
    elv_channel_close(xctx->vc, 1);
    elv_channel_close(xctx->ac, 1);

    char audio_last_dts_buf[(MAX_STREAMS + 1) * 20];
    char audio_input_start_pts_buf[(MAX_STREAMS + 1) * 20];
    char audio_last_pts_read_buf[(MAX_STREAMS + 1) * 20];
    char audio_last_pts_sent_encode_buf[(MAX_STREAMS + 1) * 20];
    char audio_last_pts_encoded_buf[(MAX_STREAMS + 1) * 20];
    audio_last_dts_buf[0] = '\0';
    audio_input_start_pts_buf[0] = '\0';
    audio_last_pts_read_buf[0] = '\0';
    audio_last_pts_sent_encode_buf[0] = '\0';
    audio_last_pts_encoded_buf[0] = '\0';
    for (int i=0; i<params->n_audio; i++) {
        char buf[32];
        int audio_index = params->audio_index[i];
        if (i > 0) {
            strncat(audio_last_dts_buf, ",", (MAX_STREAMS + 1) * 20 - strlen(audio_last_dts_buf));
            strncat(audio_input_start_pts_buf, ",", (MAX_STREAMS + 1) * 20 - strlen(audio_input_start_pts_buf));
            strncat(audio_last_pts_read_buf, ",", (MAX_STREAMS + 1) * 20 - strlen(audio_last_pts_read_buf));
            strncat(audio_last_pts_sent_encode_buf, ",", (MAX_STREAMS + 1) * 20 - strlen(audio_last_pts_sent_encode_buf));
            strncat(audio_last_pts_encoded_buf, ",", (MAX_STREAMS + 1) * 20 - strlen(audio_last_pts_encoded_buf));
        }
        sprintf(buf, "%"PRId64, encoder_context->audio_last_dts[audio_index]);
        strncat(audio_last_dts_buf, buf, (MAX_STREAMS + 1) * 20 - strlen(audio_last_dts_buf));
        sprintf(buf, "%"PRId64, encoder_context->audio_input_start_pts[audio_index]);
        strncat(audio_input_start_pts_buf, buf, (MAX_STREAMS + 1) * 20 - strlen(audio_input_start_pts_buf));
        sprintf(buf, "%"PRId64, encoder_context->audio_last_pts_read[audio_index]);
        strncat(audio_last_pts_read_buf, buf, (MAX_STREAMS + 1) * 20 - strlen(audio_last_pts_read_buf));
        sprintf(buf, "%"PRId64, encoder_context->audio_last_pts_sent_encode[audio_index]);
        strncat(audio_last_pts_sent_encode_buf, buf, (MAX_STREAMS + 1) * 20 - strlen(audio_last_pts_sent_encode_buf));
        sprintf(buf, "%"PRId64, encoder_context->audio_last_pts_encoded[audio_index]);
        strncat(audio_last_pts_encoded_buf, buf, (MAX_STREAMS + 1) * 20 - strlen(audio_last_pts_encoded_buf));
    }

    elv_log("avpipe_xc done url=%s, rc=%d, xctx->err=%d, xc-type=%d, "
        "last video_pts=%"PRId64" audio_pts=%"PRId64
        " video_input_start_pts=%"PRId64" audio_input_start_pts=[%s]"
        " video_last_dts=%"PRId64" audio_last_dts=[%s]"
        " video_last_pts_read=%"PRId64" audio_last_pts_read=[%s]"
        " video_pts_sent_encode=%"PRId64" audio_last_pts_sent_encode=[%s]"
        " last_pts_encoded=%"PRId64" audio_last_pts_encoded=[%s]",
        params->url,
        rc, xctx->err, params->xc_type,
        encoder_context->video_pts,
        encoder_context->audio_pts,
        encoder_context->video_input_start_pts,
        audio_input_start_pts_buf,
        encoder_context->video_last_dts,
        audio_last_dts_buf,
        encoder_context->video_last_pts_read,
        audio_last_pts_read_buf,
        encoder_context->video_last_pts_sent_encode,
        audio_last_pts_sent_encode_buf,
        encoder_context->video_last_pts_encoded,
        audio_last_pts_encoded_buf);

    decoder_context->stopped = 1;
    encoder_context->stopped = 1;

    if (decoder_context->cancelled) {
        elv_warn("transcoding session cancelled, handle=%d, url=%s", xctx->handle, params->url);
        return eav_cancelled;
    }

    /* If there was an error in reading frames, return that error */
    if (rc != eav_success)
        return rc;

    /* Return transcoding error code */
    return xctx->err;
}

typedef struct channel_layout_info_t {
    const char *name;
    int         nb_channels;
    uint64_t    layout;
} channel_layout_info_t;

typedef struct channel_name_t {
    const char *name;
    const char *description;
} channel_name_t;

const channel_layout_info_t channel_layout_map[] = {
    { "mono",        1,  AV_CH_LAYOUT_MONO },
    { "stereo",      2,  AV_CH_LAYOUT_STEREO },
    { "2.1",         3,  AV_CH_LAYOUT_2POINT1 },
    { "3.0",         3,  AV_CH_LAYOUT_SURROUND },
    { "3.0(back)",   3,  AV_CH_LAYOUT_2_1 },
    { "4.0",         4,  AV_CH_LAYOUT_4POINT0 },
    { "quad",        4,  AV_CH_LAYOUT_QUAD },
    { "quad(side)",  4,  AV_CH_LAYOUT_2_2 },
    { "3.1",         4,  AV_CH_LAYOUT_3POINT1 },
    { "5.0",         5,  AV_CH_LAYOUT_5POINT0_BACK },
    { "5.0(side)",   5,  AV_CH_LAYOUT_5POINT0 },
    { "4.1",         5,  AV_CH_LAYOUT_4POINT1 },
    { "5.1",         6,  AV_CH_LAYOUT_5POINT1_BACK },
    { "5.1(side)",   6,  AV_CH_LAYOUT_5POINT1 },
    { "6.0",         6,  AV_CH_LAYOUT_6POINT0 },
    { "6.0(front)",  6,  AV_CH_LAYOUT_6POINT0_FRONT },
    { "hexagonal",   6,  AV_CH_LAYOUT_HEXAGONAL },
    { "6.1",         7,  AV_CH_LAYOUT_6POINT1 },
    { "6.1(back)",   7,  AV_CH_LAYOUT_6POINT1_BACK },
    { "6.1(front)",  7,  AV_CH_LAYOUT_6POINT1_FRONT },
    { "7.0",         7,  AV_CH_LAYOUT_7POINT0 },
    { "7.0(front)",  7,  AV_CH_LAYOUT_7POINT0_FRONT },
    { "7.1",         8,  AV_CH_LAYOUT_7POINT1 },
    { "7.1(wide)",   8,  AV_CH_LAYOUT_7POINT1_WIDE_BACK },
    { "7.1(wide-side)",   8,  AV_CH_LAYOUT_7POINT1_WIDE },
    { "octagonal",   8,  AV_CH_LAYOUT_OCTAGONAL },
    { "hexadecagonal", 16, AV_CH_LAYOUT_HEXADECAGONAL },
    { "downmix",     2,  AV_CH_LAYOUT_STEREO_DOWNMIX, },
};

static const struct channel_name_t channel_names[] = {
     [0] = { "FL",        "front left"            },
     [1] = { "FR",        "front right"           },
     [2] = { "FC",        "front center"          },
     [3] = { "LFE",       "low frequency"         },
     [4] = { "BL",        "back left"             },
     [5] = { "BR",        "back right"            },
     [6] = { "FLC",       "front left-of-center"  },
     [7] = { "FRC",       "front right-of-center" },
     [8] = { "BC",        "back center"           },
     [9] = { "SL",        "side left"             },
    [10] = { "SR",        "side right"            },
    [11] = { "TC",        "top center"            },
    [12] = { "TFL",       "top front left"        },
    [13] = { "TFC",       "top front center"      },
    [14] = { "TFR",       "top front right"       },
    [15] = { "TBL",       "top back left"         },
    [16] = { "TBC",       "top back center"       },
    [17] = { "TBR",       "top back right"        },
    [29] = { "DL",        "downmix left"          },
    [30] = { "DR",        "downmix right"         },
    [31] = { "WL",        "wide left"             },
    [32] = { "WR",        "wide right"            },
    [33] = { "SDL",       "surround direct left"  },
    [34] = { "SDR",       "surround direct right" },
    [35] = { "LFE2",      "low frequency 2"       },
};

static const channel_layout_info_t*
get_channel_layout_info(
    int nb_channels,
    int channel_layout)
{
    for (int i = 0; i < sizeof(channel_layout_map)/sizeof(channel_layout_map[0]); i++) {
        if (nb_channels == channel_layout_map[i].nb_channels &&
            channel_layout_map[i].layout == channel_layout)
            return &channel_layout_map[i];
    }

    return NULL;
}

static const char*
get_channel_name(
    int channel_layout)
{
    if (channel_layout < 0 || channel_layout >= sizeof(channel_names)/sizeof(channel_names[0]))
        return "";
    return channel_names[channel_layout].name;
}

const char*
avpipe_channel_layout_name(
    int channel_layout)
{
    for (int i = 0; i < sizeof(channel_layout_map)/sizeof(channel_layout_map[0]); i++) {
        if (channel_layout_map[i].layout == channel_layout)
            return channel_layout_map[i].name;
    }

    return "";
}

const char*
avpipe_channel_name(
    int nb_channels,
    int channel_layout)
{
    const channel_layout_info_t *info = get_channel_layout_info(nb_channels, channel_layout);
    if (info != NULL) {
        return info->name;
    }

    for (int i = 0; i < 64; i++) {
        if ((channel_layout & (UINT64_C(1) << i))) {
            const char *name = get_channel_name(i);
            if (name)
                return name;
        }
    }

    return "";
}

static const char*
get_xc_type_name(
    xc_type_t xc_type)
{
    switch (xc_type) {
    case xc_video:
        return "xc_video";
    case xc_audio:
        return "xc_audio";
    case xc_all:
        return "xc_all";
    case xc_audio_join:
        return "xc_audio_join";
    case xc_audio_pan:
        return "xc_audio_pan";
    case xc_audio_merge:
        return "xc_audio_merge";
    case xc_mux:
        return "xc_mux";
    case xc_extract_images:
        return "xc_extract_images";
    case xc_extract_all_images:
        return "xc_extract_all_images";
    case xc_probe:
        return "xc_probe";
    default:
        return "none";
    }

    return "none";
}

int
avpipe_probe(
    avpipe_io_handler_t *in_handlers,
    xcparams_t *params,
    xcprobe_t **xcprobe,
    int *n_streams)
{
    ioctx_t inctx;
    coderctx_t decoder_ctx;
    stream_info_t *stream_probes, *stream_probes_ptr;
    xcprobe_t *probe;
    int rc = 0;
    char *url;

    memset(&inctx, 0, sizeof(ioctx_t));
    memset(&decoder_ctx, 0, sizeof(coderctx_t));

    if (!params) {
        elv_err("avpipe_probe parameters are not set");
        rc = eav_param;
        goto avpipe_probe_end;
    }

    url = params->url;
    // Disable sync audio to stream id when probing
    params->sync_audio_to_stream_id = -1;
    params->stream_id = -1;

    if (!in_handlers) {
        elv_err("avpipe_probe NULL handlers, url=%s", url);
        rc = eav_param;
        goto avpipe_probe_end;
    }

    inctx.params = params;
    inctx.alt_url = (char *)calloc(1, MAX_URL_SIZE);
    if (in_handlers->avpipe_opener(url, &inctx) < 0) {
        rc = eav_open_input;
        goto avpipe_probe_end;
    }

    if ((rc = prepare_decoder(
            &decoder_ctx, in_handlers, &inctx, params, params->seekable, 0)) != eav_success) {
        elv_err("avpipe_probe failed to prepare decoder, url=%s", url);
        goto avpipe_probe_end;
    }

    int nb_streams = decoder_ctx.format_context->nb_streams;
    if (nb_streams <= 0) {
        rc = eav_num_streams;
        goto avpipe_probe_end;
    }

    int nb_skipped_streams = 0;
    probe = (xcprobe_t *)calloc(1, sizeof(xcprobe_t));
    stream_probes = (stream_info_t *)calloc(1, sizeof(stream_info_t)*nb_streams);
    for (int i=0; i<nb_streams; i++) {
        AVStream *s = decoder_ctx.format_context->streams[i];
        AVCodecContext *codec_context = decoder_ctx.codec_context[i];
        const AVCodec *codec = decoder_ctx.codec[i];
        AVRational sar, dar;

        /* Subtitle/attachment/unknown streams have no codec context and are not reported. An audio or
         * video stream with no decoder (see prepare_decoder) is reported like a data stream, with no
         * codec id/name but with the container tag: clients map probe positions to stream indexes, so
         * leaving it out would shift the streams after it. */
        if (!codec_context) {
            nb_skipped_streams++;
            continue;
        }
        stream_probes_ptr = &stream_probes[i-nb_skipped_streams];
        stream_probes_ptr->stream_index = i;
        stream_probes_ptr->stream_id = s->id;
        if (codec) {
            stream_probes_ptr->codec_type = codec->type;
            stream_probes_ptr->codec_id = codec->id;
            strncpy(stream_probes_ptr->codec_name, codec->name, MAX_CODEC_NAME);
        } else {
            stream_probes_ptr->codec_type = decoder_ctx.format_context->streams[i]->codecpar->codec_type;
        }
        stream_probes_ptr->codec_name[MAX_CODEC_NAME] = '\0';
        av_fourcc_make_string(stream_probes_ptr->codec_tag_string, s->codecpar->codec_tag);

        // Estimate duration if not provided by the stream format
        if (s->duration <= 0) {
            // Check for tag 'duration' of format "HH:MM:SS.SUB"
            AVDictionaryEntry *d = NULL;
            d = av_dict_get(s->metadata, "duration", NULL, 0);
            if (d) {
                int64_t duration_ts = parse_duration(d->value, s->time_base);
                if (duration_ts > 0) {
                    s->duration = duration_ts;
                    av_dict_set(&s->metadata,"avpipe", "duration estimated from tag", 0);
                }
            }
        }

        // Start time is optional - set to 0 if not explicitly specified
        if (s->start_time == AV_NOPTS_VALUE) {
            s->start_time = 0;
        }

        stream_probes_ptr->duration_ts = s->duration;
        stream_probes_ptr->time_base = s->time_base;
        stream_probes_ptr->nb_frames = s->nb_frames;
        stream_probes_ptr->start_time = s->start_time;
        stream_probes_ptr->avg_frame_rate = s->avg_frame_rate;

        // Find sample asperct ratio and diplay aspect ratio
        sar = av_guess_sample_aspect_ratio(decoder_ctx.format_context, s, NULL);
        if (sar.num) {
            stream_probes_ptr->sample_aspect_ratio = sar;
            av_reduce(&dar.num, &dar.den,
                      codec_context->width  * sar.num,
                      codec_context->height * sar.den,
                      1024*1024);
            stream_probes_ptr->display_aspect_ratio = dar;
        } else {
            stream_probes_ptr->sample_aspect_ratio = codec_context->sample_aspect_ratio;
        }

        stream_probes_ptr->frame_rate = s->r_frame_rate;
        stream_probes_ptr->bit_rate = codec_context->bit_rate;
        stream_probes_ptr->has_b_frames = codec_context->has_b_frames;
        stream_probes_ptr->sample_rate = codec_context->sample_rate;
        stream_probes_ptr->channels = codec_context->ch_layout.nb_channels;
        /* Gate on the codec_type reported above (codec->type when a decoder exists, the demuxer's
         * codecpar->codec_type otherwise) so an audio stream without a decoder still reports the
         * channel layout the demuxer found. */
        if (stream_probes_ptr->codec_type == AVMEDIA_TYPE_AUDIO)
            stream_probes_ptr->channel_layout = codec_context->ch_layout.u.mask;
        else
            stream_probes_ptr->channel_layout = -1;
        stream_probes_ptr->width = codec_context->width;
        stream_probes_ptr->height = codec_context->height;
        stream_probes_ptr->pix_fmt = codec_context->pix_fmt;
        stream_probes_ptr->field_order = codec_context->field_order;
        stream_probes_ptr->profile = codec_context->profile;
        stream_probes_ptr->level = codec_context->level;

        /* Color metadata (video only) stored as human-readable names */
        stream_probes_ptr->color_primaries[0] = '\0';
        stream_probes_ptr->color_transfer[0]  = '\0';
        stream_probes_ptr->color_space[0]     = '\0';
        stream_probes_ptr->color_range[0]     = '\0';
        if (s->codecpar->codec_type == AVMEDIA_TYPE_VIDEO) {
            const char *cp_name = av_color_primaries_name(s->codecpar->color_primaries);
            const char *ct_name = av_color_transfer_name(s->codecpar->color_trc);
            const char *cs_name = av_color_space_name(s->codecpar->color_space);
            const char *cr_name = av_color_range_name(s->codecpar->color_range);
            if (cp_name) snprintf(stream_probes_ptr->color_primaries, sizeof(stream_probes_ptr->color_primaries), "%s", cp_name);
            if (ct_name) snprintf(stream_probes_ptr->color_transfer,  sizeof(stream_probes_ptr->color_transfer),  "%s", ct_name);
            if (cs_name) snprintf(stream_probes_ptr->color_space,     sizeof(stream_probes_ptr->color_space),     "%s", cs_name);
            if (cr_name) snprintf(stream_probes_ptr->color_range,     sizeof(stream_probes_ptr->color_range),     "%s", cr_name);
        }

        stream_probes_ptr->mastering_display[0] = '\0';
        stream_probes_ptr->max_cll[0]           = '\0';
        stream_probes_ptr->stereo3d_type[0]     = '\0';

        // Set container duration if necessary
        if (probe->container_info.duration <
            ((float)stream_probes_ptr->duration_ts)/stream_probes_ptr->time_base.den)
            probe->container_info.duration =
                ((float)stream_probes_ptr->duration_ts)/stream_probes_ptr->time_base.den;

        av_dict_copy(&stream_probes_ptr->tags, s->metadata, 0);

        for (int i = 0; i < s->codecpar->nb_coded_side_data; i++) {
            const AVPacketSideData *sd = &s->codecpar->coded_side_data[i];
            switch (sd->type) {
                case AV_PKT_DATA_DISPLAYMATRIX: {
                    stream_probes_ptr->side_data.display_matrix.rotation = av_display_rotation_get((int32_t *)sd->data);
                    double rot = stream_probes_ptr->side_data.display_matrix.rotation;
                    // Convert from CCW [-180:180] value to straight CW
                    rot = rot >= 0 ? rot : 360.0 + rot;
                    rot = rot > 0 ? 360 - rot : 0;
                    stream_probes_ptr->side_data.display_matrix.rotation_cw = rot;
                    break;
                }
                case AV_PKT_DATA_MASTERING_DISPLAY_METADATA: {
                    if (sd->size >= (int)sizeof(AVMasteringDisplayMetadata)) {
                        format_master_display(stream_probes_ptr->mastering_display,
                            sizeof(stream_probes_ptr->mastering_display),
                            (const AVMasteringDisplayMetadata *)sd->data);
                    }
                    break;
                }
                case AV_PKT_DATA_CONTENT_LIGHT_LEVEL:
                    if (sd->size >= (int)sizeof(AVContentLightMetadata)) {
                        format_max_cll(stream_probes_ptr->max_cll,
                            sizeof(stream_probes_ptr->max_cll),
                            (const AVContentLightMetadata *)sd->data);
                    }
                    break;
                case AV_PKT_DATA_STEREO3D:
                    if (sd->size >= (int)sizeof(AVStereo3D)) {
                        const char *s3d_name = av_stereo3d_type_name(
                            ((const AVStereo3D *)sd->data)->type);
                        if (s3d_name)
                            snprintf(stream_probes_ptr->stereo3d_type,
                                sizeof(stream_probes_ptr->stereo3d_type), "%s", s3d_name);
                    }
                    break;
                case AV_PKT_DATA_DOVI_CONF:
                    if (sd->size >= (int)sizeof(AVDOVIDecoderConfigurationRecord)) {
                        const AVDOVIDecoderConfigurationRecord *dovi =
                            (const AVDOVIDecoderConfigurationRecord *)sd->data;
                        stream_probes_ptr->dovi.present                        = 1;
                        stream_probes_ptr->dovi.dv_version_major               = dovi->dv_version_major;
                        stream_probes_ptr->dovi.dv_version_minor               = dovi->dv_version_minor;
                        stream_probes_ptr->dovi.dv_profile                     = dovi->dv_profile;
                        stream_probes_ptr->dovi.dv_level                       = dovi->dv_level;
                        stream_probes_ptr->dovi.rpu_present_flag               = dovi->rpu_present_flag;
                        stream_probes_ptr->dovi.el_present_flag                = dovi->el_present_flag;
                        stream_probes_ptr->dovi.bl_present_flag                = dovi->bl_present_flag;
                        stream_probes_ptr->dovi.dv_bl_signal_compatibility_id  =
                            dovi->dv_bl_signal_compatibility_id;
                    }
                    break;
                default:
                    // Not handled
                    break;
            }
        }

        /* EAC-3 / Dolby Atmos: detect JOC via the codec profile.
         *
         * The dec3 box (EC3SpecificBox) in the MP4 container carries the full
         * Atmos configuration: JOC flag, channel map, and complexity index.
         * However, FFmpeg's mov_read_dec3() only extracts channel layout from
         * the dec3 box and discards the raw bytes — they are never stored in
         * codecpar->extradata and are therefore not available after demuxing.
         *
         * JOC can be recovered because the EAC-3 decoder reads
         * eac3_extension_type_a from the audio sync-frame headers during
         * avformat_find_stream_info() and sets avctx->profile =
         * AV_PROFILE_EAC3_DDP_ATMOS, which avcodec_parameters_from_context()
         * then copies back to codecpar->profile. Channel map and complexity
         * index are only in the dec3 box and are not exposed by any FFmpeg API
         * after demuxing; use mp4e.ExtractCodecInfo() (which parses the MP4
         * box layer directly with mp4ff) when those fields are needed. */
        if (s->codecpar->codec_id == AV_CODEC_ID_EAC3)
            stream_probes_ptr->ec3_joc =
                (s->codecpar->profile == AV_PROFILE_EAC3_DDP_ATMOS) ? 1 : 0;
    }

    inctx.closed = 1;
    probe->stream_info = stream_probes;
    probe->container_info.format_name = strdup(decoder_ctx.format_context->iformat->name);
    *xcprobe = probe;
    *n_streams = nb_streams - nb_skipped_streams;

avpipe_probe_end:
    if (decoder_ctx.format_context) {
        if (decoder_ctx.format_context->flags & AVFMT_FLAG_CUSTOM_IO) {
            AVIOContext *avioctx = decoder_ctx.format_context->pb;
            if (avioctx) {
                av_freep(&avioctx->buffer);
                av_freep(&avioctx);
            }
        }
        avformat_close_input(&decoder_ctx.format_context);
    }

    for (int i=0; i<MAX_STREAMS; i++) {
        if (decoder_ctx.codec_context[i]) {
            /* Corresponds to avcodec_open2() */
            avcodec_free_context(&decoder_ctx.codec_context[i]);
        }
    }

    /* Close input handler resources */
    in_handlers->avpipe_closer(&inctx);

    free(inctx.alt_url);

    return rc;
}

int avpipe_probe_free(xcprobe_t *probe, int n_streams) {
    if (probe == NULL)
        return 0;

    for (int i=0; i<n_streams; i++) {
        av_dict_free(&probe->stream_info[i].tags);
    }
    free(probe->stream_info);

    free(probe);
    return 0;
}

/*
 * Simple parameter validation (without knowledge of source stream info)
 */
static int
check_params(
    xcparams_t *params)
{
    if (!params->format ||
        (strcmp(params->format, "dash") &&
         strcmp(params->format, "hls") &&
         strcmp(params->format, "image2") &&
         strcmp(params->format, "mp4") &&
         strcmp(params->format, "fmp4") &&
         strcmp(params->format, "segment") &&
         strcmp(params->format, "fmp4-segment"))) {
        elv_err("Output format can be only \"dash\", \"hls\", \"image2\", \"mp4\", \"fmp4\", \"segment\", or \"fmp4-segment\", url=%s", params->url);
        return eav_param;
    }

    if (!params->url) {
        elv_err("Invalid params, url is null");
        return eav_param;
    }

    if (!strcmp(params->format, "dash") || !strcmp(params->format, "hls")) {
        if (params->deinterlace != dif_none || params->video_time_base > 0) {
            elv_err("Incompatible params - deinterlacing or an explicit video timebase is not supported for %s, url=%s",
                params->format, params->url);
            return eav_param;
        }
    }

    if (params->stream_id >= 0 && (params->xc_type != xc_none || params->n_audio > 0)) {
        elv_err("Incompatible params, stream_id=%d, xc_type=%d, n_audio=%d, url=%s",
            params->stream_id, params->xc_type, params->n_audio, params->url);
        return eav_param;
    }

    // By default transcode 'everything' if streamId < 0
    if (params->xc_type == xc_none && params->stream_id < 0) {
        params->xc_type = xc_all;
    }

    if (params->start_pts < 0) {
        elv_err("Start PTS can not be negative, url=%s", params->url);
        return eav_param;
    }

    if (params->watermark_text != NULL && (strlen(params->watermark_text) > (WATERMARK_STRING_SZ-1))){
        elv_err("Watermark too large, url=%s, wm_text size=%d", params->url, (int) strlen(params->watermark_text));
        return eav_param;
    }

    /*
     * Automatically set encoder rate control parameters: Currently constrains
     * bit rate over a 1 second interval (bufsize == maxrate) to the average bit
     * rate (video_bitrate). For CRF/VBV (crf_str instead of video_bitrate),
     * the RC paramters limit bitrate spikes.
     *
     * Increasing the bufsize may improve image quality at the cost of increased
     * bitrate variation.
     *
     * References:
     *   - https://trac.ffmpeg.org/wiki/Limiting%20the%20output%20bitrate
     *   - https://trac.ffmpeg.org/wiki/Encode/H.264
     */
    if (params->video_bitrate > 0) {
        if (params->video_bitrate > params->rc_max_rate) {
            elv_log("Replacing rc_max_rate %d with video_bitrate %d, url=%s",
                params->rc_max_rate, params->video_bitrate, params->url);
            params->rc_max_rate = params->video_bitrate;
        }
        if (params->video_bitrate > params->rc_buffer_size) {
            elv_log("Replacing rc_buffer_size %d with video_bitrate %d, url=%s",
                params->rc_buffer_size, params->video_bitrate, params->url);
            params->rc_buffer_size = params->video_bitrate;
        }
    }

    /*
     * PENDING (RM), this is just a short cut to convert joining the same MONO audio index
     * into a normal audio transcoding and produce stereo (this will prevent a crash).
     */
    if (params->xc_type == xc_audio_join &&
        params->n_audio == 2 &&
        params->audio_index[0] == params->audio_index[1]) {
        params->xc_type = xc_audio;
        params->channel_layout = AV_CH_LAYOUT_STEREO;
        params->n_audio = 1;
    }

    for (int i=0; i<params->n_audio; i++) {
        for (int j=i+1; j<params->n_audio; j++) {
            if (params->audio_index[i] == params->audio_index[j])
                return eav_param;
        }
    }

    if (params->bitdepth == 0) {
        params->bitdepth = 8;
        elv_log("Set bitdepth=%d, url=%s", params->bitdepth, params->url);
    }

    if (params->preserve_dolby_vision) {
        if (params->bitdepth != 10) {
            elv_err("preserve_dolby_vision requires bitdepth=10, got bitdepth=%d, url=%s",
                params->bitdepth, params->url);
            return eav_param;
        }
        if (!params->profile || strcmp(params->profile, "main10") != 0) {
            elv_err("preserve_dolby_vision requires profile=main10, got profile=%s, url=%s",
                params->profile ? params->profile : "", params->url);
            return eav_param;
        }
        if (!params->ecodec || strcmp(params->ecodec, "libx265") != 0) {
            elv_err("preserve_dolby_vision requires encoder=libx265, got encoder=%s, url=%s",
                params->ecodec ? params->ecodec : "", params->url);
            return eav_param;
        }
    }

    if (params->xc_type & xc_audio &&
        params->sample_rate > 0 &&
        !strcmp(params->ecodec2, "aac") &&
        !is_valid_aac_sample_rate(params->sample_rate)) {
        elv_err("Invalid sample_rate for aac encoder, url=%s", params->url);
        return eav_param;
    }

    if (params->xc_type & xc_audio &&
        params->seg_duration <= 0 &&
        params->audio_seg_duration_ts <= 0 &&
        strcmp(params->format, "mp4")) {
        elv_err("Segment duration is not set for audio (invalid seg_duration and audio_seg_duration_ts), url=%s", params->url);
        return eav_param;
    }

    if (params->xc_type & xc_video &&
        !is_image_extraction(params) &&
        params->seg_duration <= 0 &&
        params->video_seg_duration_ts <= 0 &&
        strcmp(params->format, "mp4")) {
        elv_err("Segment duration is not set for video (invalid seg_duration and video_seg_duration_ts), url=%s", params->url);
        return eav_param;
    }

    if (params->stream_id >=0 &&
        params->seg_duration <= 0) {
        elv_err("Segment duration is not set for stream id=%d, url=%s", params->stream_id, params->url);
        return eav_param;
    }

    if (params->n_audio > MAX_STREAMS) {
        elv_err("Too many audio indexes, n_audio=%d, url=%s", params->n_audio, params->url);
        return eav_param;
    }

    /* Set n_audio to zero if n_audio < 0 or xc_type == xc_video */
    if (params->n_audio < 0 ||
        params->xc_type == xc_video)
        params->n_audio = 0;

    if ((params->xc_type == xc_audio_join ||
        params->xc_type == xc_audio_merge) &&
        params->n_audio < 2) {
        elv_err("Insufficient audio indexes, n_audio=%d, xc_type=%d, url=%s",
            params->n_audio, params->xc_type, params->url);
        return eav_param;
    }

    if (params->extract_images_sz > 0) {
        if (params->extract_image_interval_ts > 0) {
            elv_err("Extract images either by interval or by frame list, url=%s", params->url);
            return eav_param;
        } else if (params->extract_images_ts == NULL) {
            elv_err("Frame list not set, url=%s", params->url);
            return eav_param;
        }
    }

    /*
     * Levels are each codec's level_idc, as Probe reports them: H.264 10x the level
     * number (41), HEVC 30x (123). Callers still send H.264-style values for
     * libx265, so an invalid level is dropped there with a warning instead of
     * rejected. 30 and 60 are valid in both sets and are taken as HEVC 1.0/2.0;
     * set_h265_params drops them when the picture does not fit.
     */
    if (params->ecodec && !strcmp(params->ecodec, "libx265")) {
        if (avpipe_check_hevc_level(params->level) < 0) {
            elv_warn("Invalid level %d for libx265 - expected HEVC general_level_idc (30x the level number, "
                "e.g. 123 for 4.1); ignoring it, x265 picks the level, url=%s", params->level, params->url);
            params->level = 0;
        }
    } else if (avpipe_check_level(params->level) < 0) {
        elv_err("Invalid level %d", params->level);
        return eav_param;
    }

    /*
     * video_refs is passed through to any encoder (set_video_refs warns for ones
     * whose SPS output is unverified). Ignored in bypass mode.
     */
    if (params->video_refs < 0 || params->video_refs > MAX_VIDEO_REFS) {
        elv_err("Invalid video_refs %d - must be 0 (encoder default) or 1..%d, url=%s",
            params->video_refs, MAX_VIDEO_REFS, params->url);
        return eav_param;
    }

    if (params->copy_mpegts) {
        if (strcmp(params->format, "fmp4-segment")) {
            elv_err("Invalid copy MPEGTS - only valid for fmp4 mez segment");
            return eav_param;
        }
    }

    if (params->vertical) {
        if (params->bypass_transcoding) {
            elv_err("Incompatible params - vertical crop requires transcoding (bypass must be disabled), url=%s", params->url);
            return eav_param;
        }
        if (params->vertical != vertical_32bpf) {
            elv_err("Unsupported vertical data type=%d url=%s", params->vertical, params->url);
            return eav_param;
        }

        int has_vertical_data = params->vertical_data != NULL && params->vertical_data_len > 0;
        int has_vertical_reader = params->vertical_data_reader != NULL;
        if (has_vertical_data && has_vertical_reader) {
            elv_err("Bad vertical data - buffer and reader are mutually exclusive, url=%s", params->url);
            return eav_param;
        }
        if (!has_vertical_data && !has_vertical_reader) {
            elv_err("Bad vertical data - missing or too short url=%s", params->url);
            return eav_param;
        }
        if (has_vertical_data && (params->vertical_data_len < 4 || params->vertical_data_len % 4 > 0)) {
            elv_err("Bad vertical data - buffer is too short or not aligned to 4 bytes, url=%s", params->url);
            return eav_param;
        }
    }

    if (params->fade && *params->fade != '\0' && params->bypass_transcoding) {
        elv_err("Incompatible params - fade requires transcoding (bypass must be disabled), url=%s", params->url);
        return eav_param;
    }

    {
        int ov_rc = overlay_validate(params);
        if (ov_rc != eav_success)
            return ov_rc;
    }

    /*
     * get_filter_str() has mutually-exclusive branches: deinterlace, rotate and
     * watermark each emit their own filter chain and return early, while the
     * vertical crop and fade filters are only emitted from the final else branch.
     * Combining them would silently drop the vertical/fade filters, so reject the
     * combination here.
     */
    if (params->vertical || (params->fade && *params->fade != '\0')) {
        const char *feature = params->vertical ? "vertical crop" : "fade";
        if (params->deinterlace != dif_none) {
            elv_err("Incompatible params - %s not supported with deinterlacing, url=%s", feature, params->url);
            return eav_param;
        }
        if (params->rotate > 0) {
            elv_err("Incompatible params - %s not supported with rotate, url=%s", feature, params->url);
            return eav_param;
        }
        if ((params->watermark_text && *params->watermark_text != '\0') ||
            (params->watermark_timecode && *params->watermark_timecode != '\0') ||
            (params->watermark_overlay && params->watermark_overlay[0] != '\0')) {
            elv_err("Incompatible params - %s not supported with watermark, url=%s", feature, params->url);
            return eav_param;
        }
    }

    return eav_success;
}

void
log_params(
    xcparams_t *params)
{
    char buf[4096];
    char audio_index_str[256];
    char index_str[10];

    audio_index_str[0] = '\0';
    for (int i=0; i<params->n_audio && i<MAX_STREAMS; i++) {
        snprintf(index_str, 10, "%d", params->audio_index[i]);
        strcat(audio_index_str, index_str);
        if (i < params->n_audio-1)
            strcat(audio_index_str, ",");
    }

    /* Note, when adding new params here, become sure buf is big enough to keep params */
    snprintf(buf, sizeof(buf),
        "stream_id=%d "
        "url=%s "
        "version=%s "
        "bypass=%d "
        "skip_decoding=%d "
        "xc_type=%s "
        "format=%s "
        "seekable=%d "
        "start_time_ts=%"PRId64" "
        "start_pts=%"PRId64" "
        "duration_ts=%"PRId64" "
        "start_segment_str=%s "
        "video_bitrate=%d "
        "audio_bitrate=%d "
        "sample_rate=%d "
        "crf_str=%s "
        "preset=%s "
        "rc_max_rate=%d "
        "rc_buffer_size=%d "
        "video_seg_duration_ts=%"PRId64" "
        "audio_seg_duration_ts=%"PRId64" "
        "seg_duration=%s "
        "start_fragment_index=%d "
        "force_keyint=%d "
        "force_equal_fduration=%d "
        "ecodec=%s "
        "ecodec2=%s "
        "dcodec=%s "
        "dcodec2=%s "
        "gpu_index=%d "
        "enc_height=%d "
        "enc_width=%d "
        "crypt_iv=%s "
        "crypt_key=%s "
        "crypt_kid=%s "
        "crypt_key_url=%s "
        "crypt_scheme=%d "
        "n_audio=%d "
        "audio_index=%s "
        "channel_layout=%d (%s) "
        "sync_audio_to_stream_id=%d "
        "wm_overlay_type=%d "
        "wm_overlay_len=%d "
        "bitdepth=%d "
        "preserve_dolby_vision=%d "
        "listen=%d "
        "max_cll=\"%s\" "
        "master_display=\"%s\" "
        "video_layout=%d "
        "filter_descriptor=\"%s\" "
        "extract_image_interval_ts=%"PRId64" "
        "extract_images_sz=%d "
        "video_time_base=%d/%d "
        "video_frame_duration_ts=%d "
        "rotate=%d "
        "profile=%s "
        "level=%d "
        "video_refs=%d "
        "deinterlace=%d "
        "use_preprocessed_input=%d "
        "copy_mpegts=%d "
        "timecode=%s "
        "vertical=%d "
        "vertical_data_len=%d "
        "vertical_data_reader=%d "
        "fade=%s "
        "fade_start_frame=%d "
        "fade_end_frame=%d "
        "fade_level_1=%.3f "
        "fade_level_2=%.3f",
        params->stream_id, params->url,
        avpipe_version(),
        params->bypass_transcoding, params->skip_decoding,
        get_xc_type_name(params->xc_type),
        params->format, params->seekable, params->start_time_ts,
        params->start_pts, params->duration_ts, params->start_segment_str,
        params->video_bitrate, params->audio_bitrate, params->sample_rate,
        params->crf_str, params->preset, params->rc_max_rate, params->rc_buffer_size,
        params->video_seg_duration_ts, params->audio_seg_duration_ts, params->seg_duration,
        params->start_fragment_index, params->force_keyint, params->force_equal_fduration,
        params->ecodec, params->ecodec2, params->dcodec, params->dcodec2,
        params->gpu_index, params->enc_height, params->enc_width,
        params->crypt_iv, params->crypt_key, params->crypt_kid, params->crypt_key_url,
        params->crypt_scheme, params->n_audio, audio_index_str,
        params->channel_layout, avpipe_channel_layout_name(params->channel_layout),
        params->sync_audio_to_stream_id,
        params->watermark_overlay_type, params->watermark_overlay_len,
        params->bitdepth, params->preserve_dolby_vision, params->listen,
        params->max_cll ? params->max_cll : "",
        params->master_display ? params->master_display : "",
        params->video_layout,
        params->filter_descriptor,
        params->extract_image_interval_ts, params->extract_images_sz,
        1, params->video_time_base, params->video_frame_duration_ts, params->rotate,
        params->profile ? params->profile : "", params->level, params->video_refs,
        params->deinterlace,
        params->use_preprocessed_input, params->copy_mpegts,
        params->timecode,
        params->vertical, params->vertical_data_len, params->vertical_data_reader != NULL,
        params->fade ? params->fade : "(null)",
        params->fade_start_frame, params->fade_end_frame,
        params->fade_level_1, params->fade_level_2);
    elv_log("AVPIPE XCPARAMS %s", buf);
}

static char *
safe_strdup(
    char *s)
{
    if (s)
        return strdup(s);

    return NULL;
}

xcparams_t *
avpipe_copy_xcparams(
    xcparams_t *p)
{
    xcparams_t *p2 = (xcparams_t *) calloc(1, sizeof(xcparams_t));

    *p2 = *p;
    p2->url = safe_strdup(p->url);
    p2->crf_str = safe_strdup(p->crf_str);
    p2->crypt_iv = safe_strdup(p->crypt_iv);
    p2->crypt_key = safe_strdup(p->crypt_key);
    p2->crypt_key_url = safe_strdup(p->crypt_key_url);
    p2->crypt_kid = safe_strdup(p->crypt_kid);
    p2->dcodec = safe_strdup(p->dcodec);
    p2->dcodec2 = safe_strdup(p->dcodec2);
    p2->ecodec = safe_strdup(p->ecodec);
    p2->ecodec2 = safe_strdup(p->ecodec2);
    p2->filter_descriptor = safe_strdup(p->filter_descriptor);
    p2->format = safe_strdup(p->format);
    p2->max_cll = safe_strdup(p->max_cll);
    p2->master_display = safe_strdup(p->master_display);
    p2->preset = safe_strdup(p->preset);
    p2->start_segment_str = safe_strdup(p->start_segment_str);
    p2->watermark_text = safe_strdup(p->watermark_text);
    p2->watermark_timecode = safe_strdup(p->watermark_timecode);
    p2->timecode = safe_strdup(p->timecode);
    p2->overlay_filename = safe_strdup(p->overlay_filename);
    if (p->watermark_overlay_len > 0) {
        p2->watermark_overlay = (char *) calloc(1, p->watermark_overlay_len);
        memcpy(p2->watermark_overlay, p->watermark_overlay, p->watermark_overlay_len);
    }
    p2->watermark_shadow_color = safe_strdup(p->watermark_shadow_color);
    if (p2->extract_images_sz != 0) {
        p2->extract_images_ts = calloc(p2->extract_images_sz, sizeof(int64_t));
        int size = p2->extract_images_sz * sizeof(int64_t);
        memcpy(p2->extract_images_ts, p->extract_images_ts, size);
    }
    p2->seg_duration = safe_strdup(p->seg_duration);
    p2->fade = safe_strdup(p->fade);
    p2->vertical_data = NULL;
    p2->vertical_data_len = 0;
    if (p->vertical_data != NULL && p->vertical_data_len > 0) {
        p2->vertical_data = (uint8_t *) calloc(1, p->vertical_data_len);
        if (p2->vertical_data != NULL) {
            memcpy(p2->vertical_data, p->vertical_data, p->vertical_data_len);
            p2->vertical_data_len = p->vertical_data_len;
        } else {
            elv_err("Failed to allocate %d bytes for vertical_data copy, url=%s", p->vertical_data_len, p2->url != NULL ? p2->url : "");
        }
    }
    p2->overlay = overlay_copy(p->overlay);
    p2->event_at = p->event_at;
    p2->event_source = p->event_source;

    return p2;
}

int
avpipe_init(
    xctx_t **xctx,
    avpipe_io_handler_t *in_handlers,
    avpipe_io_handler_t *out_handlers,
    xcparams_t *p)
{
    xctx_t *p_xctx = NULL;
    xcparams_t *params = NULL;
    int rc = 0;
    ioctx_t *inctx = (ioctx_t *)calloc(1, sizeof(ioctx_t));

    if (!p) {
        elv_err("Parameters are not set");
        free(inctx);
        rc = eav_param;
        goto avpipe_init_failed;
    }

    if (!xctx) {
        elv_err("Transcoding context is NULL, url=%s", p->url);
        free(inctx);
        rc = eav_param;
        goto avpipe_init_failed;
    }

    params = avpipe_copy_xcparams(p);
    inctx->params = params;
    inctx->alt_url = (char *)calloc(1, MAX_URL_SIZE);

    p_xctx = (xctx_t *) calloc(1, sizeof(xctx_t));
    p_xctx->params = params;
    p_xctx->inctx = inctx;
    p_xctx->in_handlers = in_handlers;
    p_xctx->out_handlers = out_handlers;
    p_xctx->debug_frame_level = p->debug_frame_level;

    log_params(params);

    if ((rc = check_params(params)) != eav_success) {
        p_xctx->in_handlers = NULL;
        p_xctx->out_handlers = NULL;
        goto avpipe_init_failed;
    }

    *xctx = p_xctx;

    return eav_success;

avpipe_init_failed:
    if (xctx)
        *xctx = NULL;
    if (p_xctx)
        avpipe_fini(&p_xctx);
    return rc;
}

static void
avpipe_free_params(
    xctx_t *xctx)
{
    xcparams_t *params = xctx->params;

    if (!params)
        return;

    free(params->format);
    free(params->start_segment_str);
    free(params->crf_str);
    free(params->preset);
    free(params->seg_duration);
    free(params->ecodec);
    free(params->ecodec2);
    free(params->dcodec);
    free(params->dcodec2);
    free(params->crypt_iv);
    free(params->crypt_key);
    free(params->crypt_kid);
    free(params->crypt_key_url);
    free(params->watermark_text);
    free(params->watermark_xloc);
    free(params->watermark_yloc);
    free(params->watermark_font_color);
    free(params->overlay_filename);
    free(params->watermark_overlay);
    free(params->watermark_shadow_color);
    free(params->watermark_timecode);
    free(params->timecode);
    free(params->max_cll);
    free(params->master_display);
    free(params->filter_descriptor);
    free(params->mux_spec);
    free(params->extract_images_ts);
    free_vertical_data(params);
    free(params->fade);
    overlay_free(&params->overlay);
    free(params);
    xctx->params = NULL;
}

int
avpipe_fini(
    xctx_t **xctx)
{
    coderctx_t *decoder_context;
    int rc;
    coderctx_t *encoder_context;

    if (!xctx || !(*xctx))
        return 0;

    if ((*xctx)->inctx && (*xctx)->inctx->url)
        elv_dbg("Releasing all the resources, url=%s", (*xctx)->inctx->url);

    /*
     * Stop and join the UDP reader thread before releasing any input resources.
     * xc_table_cancel() only signals the thread (sets closed, closes the channel);
     * avpipe_fini() is the single owner of the join and runs on every teardown
     * path, cancelled or not. Without this join, the elv_channel_fini() and
     * free(inctx) below could release inctx->udp_channel / inctx while
     * udp_thread_func() is still calling elv_channel_send() on it - a
     * use-after-free that glibc reports later as "corrupted size vs. prev_size".
     *
     * The join is bounded: udp_thread_func() re-checks inctx->closed on every iteration
     * and only ever blocks in readable_timeout() (poll with a 1s timeout), a non-blocking recvfrom(),
     * or elv_channel_send() on a full channel - which elv_channel_close() wakes and turns into an immediate return.
     * Worst case is one poll interval (1s) with a no-data source; with a live source
     * it is the inter-datagram gap.
     */
    if ((*xctx)->inctx && (*xctx)->inctx->utid) {
        const char *url = (*xctx)->inctx->url ? (*xctx)->inctx->url : "";
        struct timeval tv;
        u_int64_t since = 0;

        (*xctx)->inctx->closed = 1;
        if ((*xctx)->inctx->udp_channel)
            elv_channel_close((*xctx)->inctx->udp_channel, 1);

        elv_log("Joining UDP reader thread, url=%s", url);
        elv_get_time(&tv);
        pthread_join((*xctx)->inctx->utid, NULL);
        elv_since(&tv, &since);
        if (since > 1500000)
            elv_warn("Joined UDP reader thread after %"PRIu64" ms (expected <= 1000 ms), url=%s", since/1000, url);
        else
            elv_log("Joined UDP reader thread in %"PRIu64" ms, url=%s", since/1000, url);
        (*xctx)->inctx->utid = 0;
    }

    /* Close input handler resources if it is not a muxing command */
    if (!(*xctx)->in_mux_ctx && (*xctx)->in_handlers) {
        if ((rc = (*xctx)->in_handlers->avpipe_closer((*xctx)->inctx)) < 0)
            elv_err("Encountered error closing input, url=%s, rc=%d", (*xctx)->inctx->url, rc);
    }

    decoder_context = &(*xctx)->decoder_ctx;
    encoder_context = &(*xctx)->encoder_ctx;

    /* note: the internal buffer could have changed, and be != avio_ctx_buffer */
    if (decoder_context && decoder_context->format_context) {
        if (decoder_context->format_context->flags & AVFMT_FLAG_CUSTOM_IO) {
            AVIOContext *avioctx = decoder_context->format_context->pb;
            if (avioctx) {
                av_freep(&avioctx->buffer);
                av_freep(&avioctx);
            }
        }
    }

    /* Corresponds to avformat_open_input */
    if (decoder_context && decoder_context->format_context)
        avformat_close_input(&decoder_context->format_context);

    /* Free filter graph resources */
    if (decoder_context && decoder_context->video_filter_graph)
        avfilter_graph_free(&decoder_context->video_filter_graph);
    if (decoder_context)
        overlay_free_state(decoder_context);
    if (decoder_context && decoder_context->n_audio > 0) {
        for (int i=0; i<decoder_context->n_audio; i++)
            avfilter_graph_free(&decoder_context->audio_filter_graph[i]);
    }

    if (encoder_context && encoder_context->format_context) {
        void *avpipe_opaque = encoder_context->format_context->avpipe_opaque;
        avformat_free_context(encoder_context->format_context);
        free(avpipe_opaque);
    }
    if (encoder_context) {
        for (int i=0; i<encoder_context->n_audio_output; i++) {
            void *avpipe_opaque = encoder_context->format_context2[i]->avpipe_opaque;
            avformat_free_context(encoder_context->format_context2[i]);
            free(avpipe_opaque);
        }
    }

    for (int i=0; i<MAX_STREAMS; i++) {
        if (decoder_context->codec_context[i]) {
            /* Corresponds to avcodec_open2() */
            avcodec_free_context(&decoder_context->codec_context[i]);
        }

        if (encoder_context->codec_context[i]) {
            /* Corresponds to avcodec_open2() */
            avcodec_free_context(&encoder_context->codec_context[i]);
        }
    }

    if ((*xctx)->params->copy_mpegts) {
        void *avpipe_opaque;
        cp_ctx_t *cp_ctx = &(*xctx)->cp_ctx;
        coderctx_t *mpegts_encoder_ctx = &cp_ctx->encoder_ctx;
        // format context may be NULL if the input is never opened, because the decoder never picks
        // a codec
        if (mpegts_encoder_ctx->format_context && mpegts_encoder_ctx->format_context->pb) {
            if ((rc = avio_close(mpegts_encoder_ctx->format_context->pb)) < 0) {
                elv_warn("Encountered error closing input, url=%s, rc=%d, rc_str=%s", mpegts_encoder_ctx->format_context->url, rc, av_err2str(rc));
            }
        }
        for (int i=0; i<MAX_STREAMS; i++) {
            if (mpegts_encoder_ctx->codec_context[i]) {
                /* Corresponds to avcodec_open2() */
                avcodec_free_context(&mpegts_encoder_ctx->codec_context[i]);
            }
        }
        if (mpegts_encoder_ctx->format_context) {
            // avpipe_opaque is used by elv_io_close in order to properly close the output parts
            // We hold a reference to it and free it after, as it is not freed there.
            avpipe_opaque = mpegts_encoder_ctx->format_context->avpipe_opaque;
            avformat_free_context(mpegts_encoder_ctx->format_context);
            if (avpipe_opaque)
                free(avpipe_opaque);
        }
    }

    if ((*xctx)->in_handlers && (*xctx)->inctx && (*xctx)->inctx->opaque) {
        // inctx->opaque is allocated by either in_opener or udp_in_opener
        free((*xctx)->inctx->opaque);
        (*xctx)->inctx->opaque = NULL;
    }

    // These are allocated in set_handlers, which is called before avpipe_init in xc_init
    free((*xctx)->in_handlers);
    free((*xctx)->out_handlers);

    if ((*xctx)->inctx && (*xctx)->inctx->udp_channel)
        elv_channel_fini(&((*xctx)->inctx->udp_channel));
    if ((*xctx)->inctx)
        free((*xctx)->inctx->alt_url);
    free((*xctx)->inctx);
    elv_channel_fini(&((*xctx)->vc));
    elv_channel_fini(&((*xctx)->ac));

    avpipe_free_params(*xctx);
    free(*xctx);
    *xctx = NULL;

    return 0;
}

char *
avpipe_version()
{
    static char version_str[128];

    if (version_str[0] != '\0')
        return version_str;

#ifndef VERSION
#define VERSION "0.0.0-develop"
#endif

    snprintf(version_str, sizeof(version_str), "%d.%d@%s", AVPIPE_MAJOR_VERSION, AVPIPE_MINOR_VERSION, VERSION);
    return version_str;
}

void
init_extract_images(
    xcparams_t *params,
    int size)
{
    params->extract_images_ts = calloc(size, sizeof(int64_t));
    params->extract_images_sz = size;
}

void
set_extract_images(
    xcparams_t *params,
    int index,
    int64_t value)
{
    if (index >= params->extract_images_sz) {
        elv_err("set_extract_images - index out of bounds: %d, url=%s", index, params->url);
        return;
    }
    params->extract_images_ts[index] = value;
}

int
init_vertical_data(
    xcparams_t *params,
    const uint8_t *data,
    int len)
{
    if (len <= 0 || len > MAX_VERTICAL_DATA_LEN) {
        elv_err("Invalid vertical_data length %d (max %d), url=%s", len, MAX_VERTICAL_DATA_LEN, params->url != NULL ? params->url : "");
        return eav_param;
    }
    params->vertical_data = malloc(len);
    if (!params->vertical_data) {
        elv_err("Failed to allocate %d bytes for vertical_data, url=%s", len, params->url != NULL ? params->url : "");
        return eav_mem_alloc;
    }
    memcpy(params->vertical_data, data, len);
    params->vertical_data_len = len;
    return eav_success;
}

void
free_vertical_data(
    xcparams_t *params)
{
    free(params->vertical_data);
    params->vertical_data = NULL;
    params->vertical_data_len = 0;
}
