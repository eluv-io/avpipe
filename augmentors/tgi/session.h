#ifndef AVPIPE_TGI_SESSION_H
#define AVPIPE_TGI_SESSION_H
#include "../augmentor.h"
#include "sdk/smartfeed_augmentor.h"
#include "sdk/smartfeed_syncer.h"
#define TGI_FIXED_OFFSET 9

typedef struct tgi_session tgi_session;
typedef struct {
    int64_t pts90k, frame_number, offset_pictures;
    int sync_status, augment_status, metadata_found;
    int64_t sync_us, augment_us;
    uint64_t placements_drawn;
    char key[SFA_DOCUMENT_KEY_MAX+1];
} tgi_result;
typedef struct {
    uint64_t frames, unsynced, missing, augmented, unmodified, offsets;
    sfa_syncer_stats sync;
    sfa_stats render;
} tgi_session_stats;
struct AVFrame;
tgi_session *tgi_session_create(const aug_config *, aug_query_f, uintptr_t, char *, size_t);
int tgi_session_process(tgi_session *, struct AVFrame *, int64_t pts90k, int64_t frame_number, volatile int *cancelled, tgi_result *);
void tgi_session_get_stats(tgi_session *, tgi_session_stats *);
const char *tgi_session_error(tgi_session *);
const char *tgi_session_build(tgi_session *);
void tgi_session_destroy(tgi_session *);
#endif
