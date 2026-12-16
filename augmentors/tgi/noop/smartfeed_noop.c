//go:build ignore

/* CPU-only implementation of the SmartFeed ABI for integration testing.
 * This library never renders and never writes to frame or metadata buffers. */
#include "../smartfeed_augmentor.h"
#include <inttypes.h>
#include <limits.h>
#include <math.h>
#include <stdio.h>
#include <stdlib.h>

#define NOOP_STRINGIFY_(value) #value
#define NOOP_STRINGIFY(value) NOOP_STRINGIFY_(value)

struct sfa_node {
    sfa_stats stats;
    void (*log_cb)(int, const char *, void *);
    void *log_user;
    char error[160];
};

static sfa_status noop_invalid(sfa_node *node, const char *message)
{
    if (node) snprintf(node->error, sizeof(node->error), "%s", message);
    return SFA_INVALID;
}

uint32_t sfa_abi_version(void) { return SFA_ABI_VERSION; }

const char *sfa_build_info(void)
{
    return "SmartFeed API NO-OP (CPU only, no CUDA, no rendering), ABI " NOOP_STRINGIFY(SFA_ABI_VERSION);
}

sfa_status sfa_init(const sfa_init_params *params, sfa_node **out)
{
    if (!out) return SFA_INVALID;
    *out = NULL;
    if (!params || !isfinite(params->fps) || params->fps <= 0 || params->n_creatives < 0 ||
        (params->n_creatives && !params->creatives)) return SFA_INVALID;
    for (int i = 0; i < params->n_creatives; ++i) {
        const sfa_creative *c = &params->creatives[i];
        if (!c->name || !*c->name || !c->bgra || c->width <= 0 || c->height <= 0 ||
            c->width > INT32_MAX / 4 || c->stride < c->width * 4) return SFA_INVALID;
    }
    sfa_node *node = calloc(1, sizeof(*node));
    if (!node) return SFA_INTERNAL;
    node->log_cb = params->log_cb;
    node->log_user = params->log_user;
    /* No pointers to caller-owned creatives or configuration are retained. */
    *out = node;
    if (node->log_cb) node->log_cb(SFA_LOG_INFO, sfa_build_info(), node->log_user);
    return SFA_OK;
}

sfa_status sfa_augment(sfa_node *node, sfa_image *frame, const sfa_frame_metadata *metadata)
{
    if (!node) return SFA_INVALID;
    node->stats.frames_seen++;
    if (!frame || !metadata || frame->width <= 0 || frame->height <= 0 ||
        frame->width % 2 || frame->height % 2 || !frame->plane[0] || !frame->plane[1] || !frame->plane[2] ||
        frame->stride[0] < frame->width || frame->stride[1] < frame->width / 2 || frame->stride[2] < frame->width / 2 ||
        !metadata->json || metadata->json_len <= 0 ||
        (metadata->mask && (metadata->mask_width <= 0 || metadata->mask_height <= 0 || metadata->mask_stride < metadata->mask_width))) {
        node->stats.frames_failed++;
        return noop_invalid(node, "NO-OP: invalid I420 frame or metadata arguments");
    }
    node->stats.frames_unmodified++;
    node->error[0] = '\0';
    return SFA_UNMODIFIED;
}

sfa_status sfa_get_stats(sfa_node *node, sfa_stats *out)
{
    if (!node || !out) return noop_invalid(node, "NO-OP: stats output is required");
    *out = node->stats;
    node->error[0] = '\0';
    return SFA_OK;
}

const char *sfa_last_error(sfa_node *node)
{
    return node ? node->error : "NO-OP: node is NULL";
}

void sfa_destroy(sfa_node *node)
{
    if (!node) return;
    if (node->log_cb) {
        char message[240];
        snprintf(message, sizeof(message), "NO-OP summary: seen=%"PRIu64" unmodified=%"PRIu64" failed=%"PRIu64" augmented=0",
                 node->stats.frames_seen, node->stats.frames_unmodified, node->stats.frames_failed);
        node->log_cb(SFA_LOG_INFO, message, node->log_user);
    }
    free(node);
}

/* CPU no-op synchronization deliberately never claims a fingerprint match. */
#include "../sdk/smartfeed_syncer.h"
#include <string.h>
struct sfa_syncer {sfa_syncer_stats stats;int64_t last;};
sfa_status sfa_syncer_init(const sfa_syncer_params *params,sfa_syncer **out)
{
    if (!out) return SFA_INVALID;
    *out=NULL;
    if (!params || !isfinite(params->fps) || params->fps<=0 || params->scan!=SFA_PROGRESSIVE) return SFA_INVALID;
    *out=calloc(1,sizeof(**out));return *out?SFA_OK:SFA_INTERNAL;
}
sfa_status sfa_syncer_push_document(sfa_syncer *s,const char *json,int32_t len,const char *key)
{
    if (!s || !json || len<=0 || (key && strlen(key)>SFA_DOCUMENT_KEY_MAX)) return SFA_INVALID;
    s->stats.documents_used++;return SFA_OK;
}
sfa_status sfa_syncer_push_frame(sfa_syncer *s,const sfa_image *frame,int64_t number,const char *json,int32_t len,const char *key,sfa_sync_result *out)
{
    if (!s || !frame || frame->width<=0 || frame->height<=0 || !frame->plane[0] || !frame->plane[1] || !frame->plane[2] || frame->stride[0]<frame->width || frame->stride[1]<(frame->width+1)/2 || frame->stride[2]<(frame->width+1)/2) return SFA_INVALID;
    if (json && sfa_syncer_push_document(s,json,len,key)!=SFA_OK) return SFA_INVALID;
    if (s->stats.frames_seen && number!=s->last+1) s->stats.frames_out_of_sequence++;
    s->last=number;s->stats.frames_seen++;
    if (!s->stats.documents_used) s->stats.frames_before_first_document++;
    if (out) memset(out,0,sizeof(*out));
    return SFA_NO_OFFSET;
}
sfa_status sfa_syncer_get_stats(sfa_syncer *s,sfa_syncer_stats *out)
{
    if (!s || !out) return SFA_INVALID;
    *out=s->stats;return SFA_OK;
}
const char *sfa_syncer_last_error(sfa_syncer *s) {(void)s;return "NO-OP syncer: no fingerprint matching";}
void sfa_syncer_destroy(sfa_syncer *s) {free(s);}
