/* Test renderer only: validates metadata and changes a small luma patch.
 * This does not simulate TGI geometry, occlusion, or CUDA behavior. */
#include "smartfeed_augmentor.h"
#include <stdlib.h>
#include <string.h>
#include <pthread.h>

struct sfa_node { sfa_stats stats; pthread_t owner; };
uint32_t sfa_abi_version(void) { return SFA_ABI_VERSION; }
const char *sfa_build_info(void) { return "TEST renderer (no CUDA)"; }
sfa_status sfa_init(const sfa_init_params *p, sfa_node **out)
{
    (void)p;
    *out = calloc(1, sizeof(sfa_node));
    if (*out) (*out)->owner = pthread_self();
    return *out ? SFA_OK : SFA_INTERNAL;
}
sfa_status sfa_augment(sfa_node *node, sfa_image *frame, const sfa_frame_metadata *metadata)
{
    if (!pthread_equal(node->owner, pthread_self())) return SFA_INTERNAL;
    node->stats.frames_seen++;
    if (!metadata->json || metadata->json_len == 0)
        return SFA_INVALID;
    if (!metadata->mask)
        return SFA_UNMODIFIED;
    if (metadata->mask_width != 2 || metadata->mask_height != 2 || metadata->mask_stride != 2)
        return SFA_INVALID;
    for (int y = 0; y < 8 && y < frame->height; ++y)
        memset(frame->plane[0] + y * frame->stride[0], metadata->mask[0], 8);
    node->stats.frames_augmented++;
    return SFA_OK;
}
sfa_status sfa_get_stats(sfa_node *node, sfa_stats *stats) { *stats = node->stats; return SFA_OK; }
const char *sfa_last_error(sfa_node *node) { (void)node; return "test renderer error"; }
void sfa_destroy(sfa_node *node) {
    if (node && !pthread_equal(node->owner, pthread_self())) abort();
    free(node);
}
