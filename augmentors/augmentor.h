#ifndef AVPIPE_AUGMENTOR_H
#define AVPIPE_AUGMENTOR_H
#include <stdint.h>
#include <stddef.h>

typedef struct {
    char *name;
    uint8_t *bgra;
    int width, height;
} aug_creative;

/* Config is borrowed from the Go handle and outlives every C job using it. */
typedef struct aug_config {
    char *kind, *library;
    uint32_t fps_num, fps_den;
    int cuda_device, wait_ms, fail_on_missing, n_creatives;
    aug_creative *creatives;
} aug_config;

typedef struct aug_metadata {
    const char *json;
    int32_t json_len;
    const uint8_t *mask;
    int32_t width, height;
} aug_metadata;

enum { AUG_ERROR=-1, AUG_CANCELLED=-2, AUG_ABSENT=0, AUG_READY=1, AUG_NOT_YET=2 };
typedef int (*aug_at_f)(uintptr_t handle, int64_t recording_pts90k, aug_metadata *out);

/* Renderer modules expose the same operations to the generic stage. */
typedef struct {
    void *instance;
    int pixel_format, require_bt709, require_progressive;
    int (*process)(void *, uint8_t *planes[3], const int strides[3], int width, int height, const aug_metadata *);
    const char *(*error)(void *);
    void (*destroy)(void *);
} aug_renderer;

typedef struct aug_stage aug_stage;
struct AVFrame;
aug_stage *aug_create(const aug_config *, aug_at_f, uintptr_t, char *error, size_t capacity);
int aug_process(aug_stage *, struct AVFrame *, int64_t pts90k, volatile int *cancelled);
const char *aug_error(const aug_stage *);
void aug_destroy(aug_stage **);
#endif
