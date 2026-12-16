#ifndef TGI_REPLAY_PIPELINE_H
#define TGI_REPLAY_PIPELINE_H
#include <stdint.h>
#include "sdk/smartfeed_augmentor.h"
#include "sdk/smartfeed_syncer.h"

typedef struct replay_pipeline replay_pipeline;
typedef struct {
    const char *input, *output, *library, *filter, *preset, *crf;
    int cuda_device, n_creatives;
    sfa_creative *creatives;
    int64_t duration90k;
} replay_config;
typedef struct {
    int width, height, fps_num, fps_den;
    const char *build;
} replay_info;
typedef struct {
    char *key;
    char *json;
    int json_len;
} replay_document;
typedef struct {
    int64_t pts90k, frame_number, offset_pictures;
    int sync_status, augment_status, metadata_found;
    int64_t sync_us, augment_us;
    uint64_t placements_drawn;
    char key[SFA_DOCUMENT_KEY_MAX+1];
} replay_result;
typedef struct {
    uint64_t frames, unsynced, missing, augmented, unmodified, offsets;
    sfa_syncer_stats sync;
    sfa_stats render;
} replay_stats;

int replay_open(replay_pipeline **out, replay_config *config, uintptr_t handle);
void replay_info_get(replay_pipeline *, replay_info *);
/* Read one video packet without decoding it. 1=packet, 0=EOF, -1=error. */
int replay_next(replay_pipeline *, int64_t *relative_dts90k);
int replay_process(replay_pipeline *);
int replay_finish(replay_pipeline *);
void replay_stats_get(replay_pipeline *, replay_stats *);
const char *replay_error(replay_pipeline *);
void replay_close(replay_pipeline *);

/* Metadata and trace callbacks run on the caller's video worker. */
extern int GoReplayCancelled(uintptr_t);
extern int GoReplayNextDocument(uintptr_t, replay_document *);
extern int GoReplayMetadata(uintptr_t, char *, sfa_frame_metadata *);
extern int GoReplayTrace(uintptr_t, replay_result *);
#endif
