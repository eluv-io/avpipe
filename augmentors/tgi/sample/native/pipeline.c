//go:build cgo && (linux || darwin)

#include "pipeline.h"
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <stdarg.h>
#include <libavformat/avformat.h>
#include <libavcodec/avcodec.h>
#include <libavfilter/avfilter.h>
#include <libavfilter/buffersrc.h>
#include <libavfilter/buffersink.h>
#include <libavutil/opt.h>
#include <libavutil/avstring.h>
#include <libavutil/time.h>

struct replay_pipeline {
    uintptr_t handle;
    char error[1024];
    tgi_session *session;
    aug_config augmentation_config;
    aug_creative creatives[32];
    AVFormatContext *input, *output;
    AVCodecContext *decoder, *encoder;
    AVFilterGraph *graph;
    AVFilterContext *source, *sink;
    AVStream *stream;
    AVPacket *packet, *encoded;
    AVFrame *frame, *filtered;
    AVRational fps, time_base;
    int video_index, finished;
    int64_t first_packet_ts, first_frame_pts, last_dts, packets, duration90k;
    replay_stats stats;
};

static int fail(replay_pipeline *p, const char *format, ...) {
    va_list args; va_start(args, format);
    vsnprintf(p->error, sizeof(p->error), format, args); va_end(args);
    return -1;
}
static int avfail(replay_pipeline *p, const char *operation, int code) {
    char error[AV_ERROR_MAX_STRING_SIZE]; av_strerror(code,error,sizeof(error));
    return fail(p,"%s: %s",operation,error);
}
static int interrupted(void *opaque) {return GoReplayCancelled(((replay_pipeline *)opaque)->handle);}
static int sample_query(uintptr_t handle, const aug_request *request, aug_metadata *out) {
    if (GoReplayCancelled(handle)) return AUG_CANCELLED;
    if (request->operation==AUG_OBSERVE_FRAME || request->operation==AUG_PUBLISH_SYNC) return AUG_ABSENT;
    if (request->operation==AUG_RESET_DOCUMENTS) return GoReplayResetDocuments(handle);
    if (request->operation==AUG_NEXT_DOCUMENT) {
        replay_document doc={0};int rc=GoReplayNextDocument(handle,&doc);
        if (rc<=0) return rc;
        memset(out,0,sizeof(*out));out->json=doc.json;out->json_len=doc.json_len;
        snprintf(out->key,sizeof(out->key),"%s",doc.key);
        return AUG_READY;
    }
    replay_result result={0};result.frame_number=request->video_frame;
    result.sync_status=request->fixed?TGI_FIXED_OFFSET:SFA_OFFSET_UNCHANGED;
    if (request->key) snprintf(result.key,sizeof(result.key),"%s",request->key);
    return GoReplayMetadata(handle,&result,out);
}
static int load_session(replay_pipeline *p, replay_config *c) {
    for (int i=0;i<c->n_creatives;i++) {
        sfa_creative *v=&c->creatives[i];
        p->creatives[i]=(aug_creative){.name=(char *)v->name,.bgra=(uint8_t *)v->bgra,.width=v->width,.height=v->height};
    }
    p->augmentation_config=(aug_config){.kind="tgi",.library=(char *)c->library,.fps_num=p->fps.num,.fps_den=p->fps.den,.cuda_device=c->cuda_device,.n_creatives=c->n_creatives,.creatives=p->creatives,.sync_mode=c->sync_once?2:1};
    p->session=tgi_session_create(&p->augmentation_config,sample_query,p->handle,p->error,sizeof(p->error));
    return p->session?0:-1;
}
static int open_output(replay_pipeline *p, replay_config *c) {
    int rc;
    p->graph=avfilter_graph_alloc();
    if (!p->graph) return fail(p,"allocate filter graph");
    char args[512];
    snprintf(args,sizeof(args),"video_size=%dx%d:pix_fmt=%d:time_base=%d/%d:pixel_aspect=1/1:frame_rate=%d/%d:colorspace=bt709:range=tv",
        p->decoder->width,p->decoder->height,AV_PIX_FMT_YUV420P,p->time_base.num,p->time_base.den,p->fps.num,p->fps.den);
    rc=avfilter_graph_create_filter(&p->source,avfilter_get_by_name("buffer"),"input",args,NULL,p->graph);
    if (rc<0) return avfail(p,"create video filter source",rc);
    rc=avfilter_graph_create_filter(&p->sink,avfilter_get_by_name("buffersink"),"output",NULL,NULL,p->graph);
    if (rc<0) return avfail(p,"create video filter sink",rc);
    AVFilterInOut *inputs=avfilter_inout_alloc(), *outputs=avfilter_inout_alloc();
    if (!inputs || !outputs) {avfilter_inout_free(&inputs);avfilter_inout_free(&outputs);return fail(p,"allocate filter endpoints");}
    inputs->name=av_strdup("out");inputs->filter_ctx=p->sink;inputs->pad_idx=0;
    outputs->name=av_strdup("in");outputs->filter_ctx=p->source;outputs->pad_idx=0;
    char *filters=av_asprintf("%s,format=pix_fmts=yuv420p",c->filter);
    if (!filters) {avfilter_inout_free(&inputs);avfilter_inout_free(&outputs);return fail(p,"allocate filters");}
    rc=avfilter_graph_parse_ptr(p->graph,filters,&inputs,&outputs,NULL);
    av_free(filters);avfilter_inout_free(&inputs);avfilter_inout_free(&outputs);
    if (rc<0) return avfail(p,"parse video filters",rc);
    if ((rc=avfilter_graph_config(p->graph,NULL))<0) return avfail(p,"configure video filters",rc);
    if ((rc=avformat_alloc_output_context2(&p->output,NULL,"mp4",c->output))<0) return avfail(p,"create MP4 output",rc);
    const AVCodec *codec=avcodec_find_encoder_by_name("libx264");
    if (!codec) return fail(p,"libx264 encoder is unavailable");
    p->encoder=avcodec_alloc_context3(codec);
    if (!p->encoder) return fail(p,"allocate encoder");
    p->encoder->width=av_buffersink_get_w(p->sink);p->encoder->height=av_buffersink_get_h(p->sink);
    p->encoder->pix_fmt=AV_PIX_FMT_YUV420P;p->encoder->time_base=p->time_base;p->encoder->framerate=p->fps;
    p->encoder->gop_size=(int)av_rescale_q(2,(AVRational){1,1},av_inv_q(p->fps));
    p->encoder->max_b_frames=0;
    p->encoder->color_range=AVCOL_RANGE_MPEG;p->encoder->colorspace=AVCOL_SPC_BT709;
    p->encoder->color_primaries=AVCOL_PRI_BT709;p->encoder->color_trc=AVCOL_TRC_BT709;
    if (p->output->oformat->flags&AVFMT_GLOBALHEADER) p->encoder->flags|=AV_CODEC_FLAG_GLOBAL_HEADER;
    if ((rc=av_opt_set(p->encoder->priv_data,"preset",c->preset,0))<0) return avfail(p,"set encoder preset",rc);
    if ((rc=av_opt_set(p->encoder->priv_data,"crf",c->crf,0))<0) return avfail(p,"set encoder CRF",rc);
    if ((rc=av_opt_set(p->encoder->priv_data,"tune","zerolatency",0))<0) return avfail(p,"set encoder tune",rc);
    if ((rc=avcodec_open2(p->encoder,codec,NULL))<0) return avfail(p,"open encoder",rc);
    p->stream=avformat_new_stream(p->output,NULL);
    if (!p->stream) return fail(p,"allocate output stream");
    p->stream->time_base=p->encoder->time_base;p->stream->avg_frame_rate=p->fps;
    if ((rc=avcodec_parameters_from_context(p->stream->codecpar,p->encoder))<0) return avfail(p,"copy encoder parameters",rc);
    if ((rc=avio_open(&p->output->pb,c->output,AVIO_FLAG_WRITE))<0) return avfail(p,"open output",rc);
    AVDictionary *mux_options=NULL;
    av_dict_set(&mux_options,"movflags","empty_moov+default_base_moof+frag_keyframe",0);
    av_dict_set(&mux_options,"frag_duration","2000000",0);
    rc=avformat_write_header(p->output,&mux_options);
    av_dict_free(&mux_options);
    if (rc<0) return avfail(p,"write fragmented MP4 header",rc);
    avio_flush(p->output->pb);
    if (p->output->pb->error<0) return avfail(p,"flush output header",p->output->pb->error);
    return 0;
}
int replay_open(replay_pipeline **out, replay_config *c, uintptr_t handle) {
    replay_pipeline *p=calloc(1,sizeof(*p));*out=p;
    if (!p) return -1;
    p->handle=handle;p->duration90k=c->duration90k;
    p->first_packet_ts=p->first_frame_pts=AV_NOPTS_VALUE;p->last_dts=-1;
    p->input=avformat_alloc_context();
    if (!p->input) return fail(p,"allocate input");
    p->input->interrupt_callback=(AVIOInterruptCB){interrupted,p};
    int rc=avformat_open_input(&p->input,c->input,NULL,NULL);
    if (rc<0) return avfail(p,"open source",rc);
    if ((rc=avformat_find_stream_info(p->input,NULL))<0) return avfail(p,"probe source",rc);
    rc=av_find_best_stream(p->input,AVMEDIA_TYPE_VIDEO,-1,-1,NULL,0);
    if (rc<0) return avfail(p,"find video stream",rc);
    p->video_index=rc;
    AVStream *stream=p->input->streams[p->video_index];p->time_base=stream->time_base;
    p->fps=av_guess_frame_rate(p->input,stream,NULL);
    if (p->fps.num<=0 || p->fps.den<=0) return fail(p,"source frame rate is unknown");
    const AVCodec *codec=avcodec_find_decoder(stream->codecpar->codec_id);
    if (!codec) return fail(p,"source decoder is unavailable");
    p->decoder=avcodec_alloc_context3(codec);
    if (!p->decoder) return fail(p,"allocate decoder");
    if ((rc=avcodec_parameters_to_context(p->decoder,stream->codecpar))<0) return avfail(p,"copy decoder parameters",rc);
    p->decoder->pkt_timebase=p->time_base;
    if ((rc=avcodec_open2(p->decoder,codec,NULL))<0) return avfail(p,"open decoder",rc);
    if (p->decoder->width<=0 || p->decoder->height<=0 || (p->decoder->width&1) || (p->decoder->height&1)) return fail(p,"source must have positive even dimensions");
    p->packet=av_packet_alloc();p->encoded=av_packet_alloc();p->frame=av_frame_alloc();p->filtered=av_frame_alloc();
    if (!p->packet || !p->encoded || !p->frame || !p->filtered) return fail(p,"allocate video buffers");
    if (load_session(p,c)<0 || open_output(p,c)<0) return -1;
    return 0;
}
void replay_info_get(replay_pipeline *p, replay_info *out) {
    *out=(replay_info){p->decoder->width,p->decoder->height,p->fps.num,p->fps.den,tgi_session_build(p->session)};
}
int replay_next(replay_pipeline *p, int64_t *relative_dts90k) {
    int rc;
    while ((rc=av_read_frame(p->input,p->packet))>=0) {
        if (p->packet->stream_index!=p->video_index) {av_packet_unref(p->packet);continue;}
        int64_t ts=p->packet->dts;
        if (ts==AV_NOPTS_VALUE) ts=p->packet->pts;
        int64_t nominal=av_rescale_q(p->packets,av_inv_q(p->fps),p->time_base);
        if (p->first_packet_ts==AV_NOPTS_VALUE && ts!=AV_NOPTS_VALUE) p->first_packet_ts=ts-nominal;
        int64_t relative=ts==AV_NOPTS_VALUE ? nominal : ts-p->first_packet_ts;
        *relative_dts90k=av_rescale_q(relative,p->time_base,(AVRational){1,90000});
        if (*relative_dts90k<p->last_dts) return fail(p,"source DTS moved backward; discontinuity handling is outside this sample");
        p->last_dts=*relative_dts90k;p->packets++;
        return 1;
    }
    if (rc==AVERROR_EOF) return 0;
    return avfail(p,"read source packet",rc);
}
static int encode_packets(replay_pipeline *p) {
    int rc;
    while ((rc=avcodec_receive_packet(p->encoder,p->encoded))>=0) {
        av_packet_rescale_ts(p->encoded,p->encoder->time_base,p->stream->time_base);
        p->encoded->stream_index=p->stream->index;
        rc=av_interleaved_write_frame(p->output,p->encoded);av_packet_unref(p->encoded);
        if (rc<0) return avfail(p,"write encoded packet",rc);
        // Publish completed fragments immediately, rather than retaining them in AVIO.
        avio_flush(p->output->pb);
        if (p->output->pb->error<0) return avfail(p,"flush output fragment",p->output->pb->error);
    }
    return rc==AVERROR(EAGAIN)||rc==AVERROR_EOF ? 0 : avfail(p,"receive encoded packet",rc);
}
static int filter_frames(replay_pipeline *p) {
    int rc;
    while ((rc=av_buffersink_get_frame(p->sink,p->filtered))>=0) {
        p->filtered->pict_type=AV_PICTURE_TYPE_NONE;
        p->filtered->flags&=~AV_FRAME_FLAG_KEY;
        p->filtered->pts=av_rescale_q(p->filtered->pts,av_buffersink_get_time_base(p->sink),p->encoder->time_base);
        rc=avcodec_send_frame(p->encoder,p->filtered);av_frame_unref(p->filtered);
        if (rc<0) return avfail(p,"send encoder frame",rc);
        if (encode_packets(p)<0) return -1;
    }
    return rc==AVERROR(EAGAIN)||rc==AVERROR_EOF ? 0 : avfail(p,"receive filtered frame",rc);
}
static int process_frame(replay_pipeline *p, AVFrame *f) {
    if (GoReplayCancelled(p->handle)) return fail(p,"cancelled");
    int64_t pts=f->best_effort_timestamp;
    if (pts==AV_NOPTS_VALUE) pts=f->pts;
    if (pts==AV_NOPTS_VALUE) pts=av_rescale_q(p->stats.frames,av_inv_q(p->fps),p->time_base);
    if (p->first_frame_pts==AV_NOPTS_VALUE) p->first_frame_pts=pts;
    int64_t local90k=av_rescale_q(pts-p->first_frame_pts,p->time_base,(AVRational){1,90000});
    if (p->duration90k>0 && local90k>=p->duration90k) return 0;
    if (f->format!=AV_PIX_FMT_YUV420P || (f->flags&AV_FRAME_FLAG_INTERLACED) ||
        f->color_range==AVCOL_RANGE_JPEG || (f->colorspace!=AVCOL_SPC_UNSPECIFIED && f->colorspace!=AVCOL_SPC_BT709) ||
        (f->color_trc!=AVCOL_TRC_UNSPECIFIED && f->color_trc!=AVCOL_TRC_BT709) ||
        (f->color_primaries!=AVCOL_PRI_UNSPECIFIED && f->color_primaries!=AVCOL_PRI_BT709))
        return fail(p,"sample requires progressive limited-range 8-bit I420 BT.709 SDR video");
    if (f->width!=p->decoder->width || f->height!=p->decoder->height) return fail(p,"video dimensions changed");
    replay_result result={0};
    int64_t pts90k=av_rescale_q(pts,p->time_base,(AVRational){1,90000});
    int64_t frame_number=av_rescale_q(pts,p->time_base,av_inv_q(p->fps));
    if (tgi_session_process(p->session,f,pts90k,frame_number,NULL,&result)<0)
        return fail(p,"%s",tgi_session_error(p->session));
    tgi_session_get_stats(p->session,&p->stats);
    if (GoReplayTrace(p->handle,&result)<0) return fail(p,"trace callback failed");
    f->colorspace=AVCOL_SPC_BT709;f->color_range=AVCOL_RANGE_MPEG;
    f->color_primaries=AVCOL_PRI_BT709;f->color_trc=AVCOL_TRC_BT709;
    f->pts=pts-p->first_frame_pts;
    int rc=av_buffersrc_add_frame_flags(p->source,f,AV_BUFFERSRC_FLAG_KEEP_REF);
    if (rc<0) return avfail(p,"send filter frame",rc);
    return filter_frames(p);
}
static int decoded_frames(replay_pipeline *p) {
    int rc;
    while ((rc=avcodec_receive_frame(p->decoder,p->frame))>=0) {
        int failed=process_frame(p,p->frame);av_frame_unref(p->frame);
        if (failed<0) return -1;
    }
    return rc==AVERROR(EAGAIN)||rc==AVERROR_EOF ? 0 : avfail(p,"receive decoder frame",rc);
}
int replay_process(replay_pipeline *p) {
    int rc=avcodec_send_packet(p->decoder,p->packet);av_packet_unref(p->packet);
    if (rc<0) return avfail(p,"send decoder packet",rc);
    return decoded_frames(p);
}
int replay_finish(replay_pipeline *p) {
    if (p->finished) return 0;
    int rc=avcodec_send_packet(p->decoder,NULL);
    if (rc<0 && rc!=AVERROR_EOF) return avfail(p,"flush decoder",rc);
    if (decoded_frames(p)<0) return -1;
    if ((rc=av_buffersrc_add_frame_flags(p->source,NULL,0))<0 && rc!=AVERROR_EOF) return avfail(p,"flush filters",rc);
    if (filter_frames(p)<0) return -1;
    rc=avcodec_send_frame(p->encoder,NULL);
    if (rc<0 && rc!=AVERROR_EOF) return avfail(p,"flush encoder",rc);
    if (encode_packets(p)<0) return -1;
    if ((rc=av_write_trailer(p->output))<0) return avfail(p,"write trailer",rc);
    avio_flush(p->output->pb);
    if (p->output->pb->error<0) return avfail(p,"flush output",p->output->pb->error);
    p->finished=1;return 0;
}
void replay_stats_get(replay_pipeline *p, replay_stats *out) {
    tgi_session_get_stats(p->session,out);
}

const char *replay_error(replay_pipeline *p) {return p ? p->error : "allocate native pipeline";}
void replay_close(replay_pipeline *p) {
    if (!p) return;
    tgi_session_destroy(p->session);
    av_frame_free(&p->frame);av_frame_free(&p->filtered);
    av_packet_free(&p->packet);av_packet_free(&p->encoded);
    avfilter_graph_free(&p->graph);
    avcodec_free_context(&p->decoder);avcodec_free_context(&p->encoder);
    avformat_close_input(&p->input);
    if (p->output) {if (p->output->pb) avio_closep(&p->output->pb);avformat_free_context(p->output);}
    free(p);
}
