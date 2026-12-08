//go:build ignore

#include "augmentor.h"
#include "tgi/renderer.h"
#include <libavutil/frame.h>
#include <libavutil/pixfmt.h>
#include <libavutil/time.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

struct aug_stage {
    aug_renderer renderer;
    const aug_config *config;
    aug_at_f at;
    uintptr_t handle;
    char error[512];
};

aug_stage *aug_create(const aug_config *config, aug_at_f at, uintptr_t handle, char *error, size_t capacity)
{
    if (!config || !at || !config->kind || strcmp(config->kind,"tgi") || !config->library ||
        !config->fps_num || !config->fps_den || !config->creatives || config->n_creatives<1 || config->n_creatives>32 || config->wait_ms<0 || config->wait_ms>60000) {
        snprintf(error,capacity,"invalid augmentation configuration");return NULL;
    }
    aug_stage *s=calloc(1,sizeof(*s));
    if (!s) { snprintf(error,capacity,"allocate augmentation stage");return NULL; }
    s->config=config;s->at=at;s->handle=handle;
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
    (*s)->renderer.destroy((*s)->renderer.instance);free(*s);*s=NULL;
}
