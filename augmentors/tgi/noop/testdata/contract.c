#include "smartfeed_augmentor.h"
#include "sdk/smartfeed_syncer.h"
#include <assert.h>
#include <math.h>
#include <stdint.h>
#include <string.h>

int main(void)
{
    assert(sfa_abi_version() == SFA_ABI_VERSION);
    assert(strstr(sfa_build_info(), "NO-OP"));
    sfa_init_params params = {0};
    params.fps = 50;
    sfa_node *a = NULL, *b = NULL, *invalid = (sfa_node *)(uintptr_t)1;
    assert(sfa_init(NULL, &invalid) == SFA_INVALID && invalid == NULL);
    assert(sfa_init(&params, NULL) == SFA_INVALID);
    params.fps = NAN;
    assert(sfa_init(&params, &invalid) == SFA_INVALID && invalid == NULL);
    params.fps = INFINITY;
    assert(sfa_init(&params, &invalid) == SFA_INVALID && invalid == NULL);
    params.fps = 0;
    assert(sfa_init(&params, &invalid) == SFA_INVALID && invalid == NULL);
    params.fps = 50;
    assert(sfa_init(&params, &a) == SFA_OK);
    assert(sfa_init(&params, &b) == SFA_OK);

    /* Unequal strides and nonuniform bytes detect chroma and padding writes. */
    uint8_t y[44], u[14], v[18], before_y[44], before_u[14], before_v[18];
    for (unsigned i = 0; i < sizeof(y); ++i) y[i] = (uint8_t)(3 + i * 13);
    for (unsigned i = 0; i < sizeof(u); ++i) u[i] = (uint8_t)(5 + i * 17);
    for (unsigned i = 0; i < sizeof(v); ++i) v[i] = (uint8_t)(7 + i * 19);
    memcpy(before_y, y, sizeof(y)); memcpy(before_u, u, sizeof(u)); memcpy(before_v, v, sizeof(v));
    sfa_image frame = {.plane={y,u,v}, .stride={11,7,9}, .width=8, .height=4};
    const char json[2] = {'{','}'}; /* Deliberately not null-terminated. */
    const uint8_t mask[6] = {255,80,0,0,255,0};
    sfa_frame_metadata metadata = {.json=json, .json_len=2, .mask=mask, .mask_width=2, .mask_height=2, .mask_stride=3};
    assert(sfa_augment(a, &frame, &metadata) == SFA_UNMODIFIED);
    metadata.mask = NULL;
    assert(sfa_augment(a, &frame, &metadata) == SFA_UNMODIFIED);
    assert(sfa_augment(a, NULL, &metadata) == SFA_INVALID);
    assert(*sfa_last_error(a));
    frame.stride[0] = 0;
    assert(sfa_augment(a, &frame, &metadata) == SFA_INVALID);
    frame.stride[0] = 11;
    assert(sfa_augment(a, &frame, NULL) == SFA_INVALID);
    assert(sfa_augment(NULL, &frame, &metadata) == SFA_INVALID);
    assert(!memcmp(before_y, y, sizeof(y)) && !memcmp(before_u, u, sizeof(u)) && !memcmp(before_v, v, sizeof(v)));
    assert(!memcmp(json, "{}", 2));
    assert(mask[0] == 255 && mask[1] == 80);

    sfa_stats stats;
    assert(sfa_get_stats(a, &stats) == SFA_OK);
    assert(stats.frames_seen == 5 && stats.frames_unmodified == 2 && stats.frames_failed == 3 && stats.frames_augmented == 0);
    assert(sfa_get_stats(b, &stats) == SFA_OK && stats.frames_seen == 0);
    assert(sfa_get_stats(a, NULL) == SFA_INVALID);
    assert(sfa_last_error(NULL));
    sfa_destroy(a); sfa_destroy(b); sfa_destroy(NULL);
    sfa_syncer *syncer=NULL;
    sfa_syncer_params sync_params={.fps=50,.scan=SFA_PROGRESSIVE};
    assert(sfa_syncer_init(&sync_params,&syncer)==SFA_OK);
    assert(sfa_syncer_push_document(syncer,json,2,"r0")==SFA_OK);
    sfa_sync_result match={0};
    assert(sfa_syncer_push_frame(syncer,&frame,100,NULL,0,NULL,&match)==SFA_NO_OFFSET);
    assert(match.document_key[0]==0);
    sfa_syncer_stats sync_stats;
    assert(sfa_syncer_get_stats(syncer,&sync_stats)==SFA_OK);
    assert(sync_stats.frames_seen==1 && sync_stats.documents_used==1 && sync_stats.offsets_reported==0);
    assert(!memcmp(before_y,y,sizeof(y)) && !memcmp(before_u,u,sizeof(u)) && !memcmp(before_v,v,sizeof(v)));
    sfa_syncer_destroy(syncer);sfa_syncer_destroy(NULL);
    return 0;
}
