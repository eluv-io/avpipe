//go:build ignore

#include "augmentor.h"
#include "elv_log.h"
#include "tgi/renderer.h"
#include "tgi/session.h"
#include <libavutil/mathematics.h>
#include <libavutil/frame.h>
#include <libavutil/pixfmt.h>
#include <libavutil/time.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

struct aug_stage {
    aug_renderer renderer;
    tgi_session *session;
    const aug_config *config;
    aug_at_f at;
    aug_query_f query;
    int observed;
    uint64_t missing_run;
    uintptr_t handle;
    char error[512];
};

aug_stage *aug_create(const aug_config *config, aug_at_f at, aug_query_f query, uintptr_t handle, char *error, size_t capacity)
{
    if (!config || !at || !config->kind || strcmp(config->kind,"tgi") || !config->library ||
        !config->fps_num || !config->fps_den || (config->mode!=1 && (!config->creatives || config->n_creatives<1)) || config->n_creatives>32 || config->wait_ms<0 || config->wait_ms>60000) {
        snprintf(error,capacity,"invalid augmentation configuration");return NULL;
    }
    aug_stage *s=calloc(1,sizeof(*s));
    if (!s) { snprintf(error,capacity,"allocate augmentation stage");return NULL; }
    s->config=config;s->at=at;s->query=query;s->handle=handle;
    if (config->sync_mode) {
        s->session=tgi_session_create(config,query,handle,error,capacity);
        if (!s->session) {free(s);return NULL;}
        s->renderer.pixel_format=AV_PIX_FMT_YUV420P;
        s->renderer.require_bt709=s->renderer.require_progressive=1;
        return s;
    }
    if (tgi_renderer_create(config,&s->renderer,error,capacity)<0) { free(s);return NULL; }
    return s;
}

int aug_process(aug_stage *s, AVFrame *frame, int64_t pts90k, volatile int *cancelled)
{
    if (!s) return 0;
    /* The first ABR implementation accepts normalized progressive SDR parts. */
    if (frame->format!=s->renderer.pixel_format ||
        (s->renderer.require_progressive && (frame->flags&AV_FRAME_FLAG_INTERLACED)) ||
        (s->renderer.require_bt709 && ((frame->colorspace!=AVCOL_SPC_UNSPECIFIED && frame->colorspace!=AVCOL_SPC_BT709) ||
        (frame->color_primaries!=AVCOL_PRI_UNSPECIFIED && frame->color_primaries!=AVCOL_PRI_BT709) ||
        (frame->color_trc!=AVCOL_TRC_UNSPECIFIED && frame->color_trc!=AVCOL_TRC_BT709) ||
        frame->color_range==AVCOL_RANGE_JPEG))) {
        snprintf(s->error,sizeof(s->error),"augmentation requires progressive limited-range BT.709 I420 SDR input");return AUG_ERROR;
    }
    if (s->session) {
        if (!s->observed && s->config->mode==1) {
            aug_request request={.operation=AUG_OBSERVE_FRAME,.source_pts90k=pts90k};aug_metadata unused={0};
            int rc=s->query(s->handle,&request,&unused);if (rc<0) return rc;s->observed=1;
        }
        tgi_result result={0};
        int64_t frame_number=av_rescale_q(pts90k,(AVRational){1,90000},(AVRational){s->config->fps_den,s->config->fps_num});
        int rc=tgi_session_process(s->session,frame,pts90k,frame_number,cancelled,&result);
        if (rc<0) snprintf(s->error,sizeof(s->error),"%s",tgi_session_error(s->session));
        if (rc==0 && s->config->mode==2) {
            if (!result.metadata_found) {
                if (!s->missing_run++) elv_warn("TGI metadata unavailable at part pts90k=%lld",(long long)pts90k);
            } else if (s->missing_run) {
                elv_log("TGI metadata resumed at part pts90k=%lld missing=%llu",(long long)pts90k,(unsigned long long)s->missing_run);
                s->missing_run=0;
            }
        }
        return rc;
    }
    int64_t deadline=av_gettime_relative()+(int64_t)(s->config->wait_ms?s->config->wait_ms:1000)*1000;
    aug_metadata metadata={0};
    for (;;) {
        if (*cancelled) return AUG_CANCELLED;
        memset(&metadata,0,sizeof(metadata));
        int rc=s->at(s->handle,pts90k,&metadata);
        if (rc==AUG_READY) break;
        if (rc==AUG_CANCELLED) return AUG_CANCELLED;
        if (rc==AUG_ABSENT && !s->config->fail_on_missing) return 0;
        if (rc!=AUG_NOT_YET) { snprintf(s->error,sizeof(s->error),"metadata source failed or frame metadata is absent at pts90k=%lld",(long long)pts90k);return AUG_ERROR; }
        if (av_gettime_relative()>=deadline) { snprintf(s->error,sizeof(s->error),"metadata wait timed out at pts90k=%lld",(long long)pts90k);return AUG_ERROR; }
        av_usleep(10000);
    }
    if (!metadata.json || metadata.json_len<=0 || (metadata.mask && (metadata.width<=0 || metadata.height<=0))) {
        snprintf(s->error,sizeof(s->error),"invalid augmentation metadata");return AUG_ERROR;
    }
    if (av_frame_make_writable(frame)<0) { snprintf(s->error,sizeof(s->error),"make augmentation frame writable");return AUG_ERROR; }
    if (s->renderer.process(s->renderer.instance,frame->data,frame->linesize,frame->width,frame->height,&metadata)<0) {
        snprintf(s->error,sizeof(s->error),"renderer failed: %s",s->renderer.error(s->renderer.instance));return AUG_ERROR;
    }
    return 0;
}

const char *aug_error(const aug_stage *s) { return s?s->error:"no augmentation stage"; }
void aug_destroy(aug_stage **s) {
    if (!s || !*s) return;
    if ((*s)->session) {
        tgi_session_stats stats={0};tgi_session_get_stats((*s)->session,&stats);
        elv_log("TGI summary frames=%llu augmented=%llu unmodified=%llu unsynced=%llu missing_metadata=%llu offsets=%llu\n",(unsigned long long)stats.frames,(unsigned long long)stats.augmented,(unsigned long long)stats.unmodified,(unsigned long long)stats.unsynced,(unsigned long long)stats.missing,(unsigned long long)stats.offsets);
        tgi_session_destroy((*s)->session);
    } else (*s)->renderer.destroy((*s)->renderer.instance);
    free(*s);*s=NULL;
}
