#ifndef SMARTFEED_COMMON_H
#define SMARTFEED_COMMON_H

/*
 * What the two halves of libsfa_node.so share: the frame description, the status codes, the
 * log callback and the library's version. Included by smartfeed_augmentor.h (sfa_node, which
 * draws the adverts) and smartfeed_syncer.h (sfa_syncer, which says which metadata document
 * belongs to which frame). A host includes whichever of those it uses; this one comes with them.
 */

#include <stdint.h>

#if defined(_WIN32)
#  if defined(SFA_BUILDING)
#    define SFA_API __declspec(dllexport)
#  else
#    define SFA_API __declspec(dllimport)
#  endif
#else
#  define SFA_API __attribute__((visibility("default")))
#endif

#ifdef __cplusplus
extern "C" {
#endif

typedef enum
{
    /** Success. For sfa_augment: the frame was augmented in place. */
    SFA_OK = 0,

    /** sfa_augment: nothing was drawn. The frame is byte for byte as it was passed in. */
    SFA_UNMODIFIED = 1,

    /** Configuration or stream properties that will not be accepted. */
    SFA_REFUSED = 2,

    /** Invalid argument: a null pointer, a non-positive stride, or a size mismatch. */
    SFA_INVALID = 3,

    /** Internal failure. The frame was not written and remains usable. */
    SFA_INTERNAL = 4,

    /**
     * sfa_augment: the renderer failed part way through writing the frame, so it may hold some
     * augmented planes and some original ones. Discard it: it is neither the source frame nor a
     * correctly augmented one.
     */
    SFA_FRAME_DAMAGED = 5,

    /**
     * sfa_syncer: no offset yet. Not an error: the first offset takes several seconds of frames
     * and documents to arrive.
     */
    SFA_NO_OFFSET = 6,

    /** sfa_syncer: an offset is held and has not changed since it was last returned. */
    SFA_OFFSET_UNCHANGED = 7,

    /** sfa_syncer: a new offset, or the first. Once per change; the calls after it say UNCHANGED. */
    SFA_NEW_OFFSET = 8
} sfa_status;

/**
 * The version of these headers, for checking against the library that is linked. See
 * sfa_abi_version(). It changes whenever a struct or a status in any of the three does.
 */
#define SFA_ABI_VERSION 2

/** Levels passed to a log callback. */
#define SFA_LOG_DEBUG 0
#define SFA_LOG_INFO 1
#define SFA_LOG_WARN 2
#define SFA_LOG_ERROR 3

/**
 * Where the library's logs go. Called on the thread that logged. NULL produces no logs.
 *
 * Give every object the same callback. If they differ, some messages go to the callback of the
 * first object created in the process.
 */
typedef void (*sfa_log_fn)(int level, const char* message, void* user);

/**
 * A video frame in planar I420 (YUV 4:2:0), in host memory. Augmented in place by sfa_augment;
 * read, never written, by sfa_syncer_push_frame.
 *
 * plane[0] is Y at full resolution; plane[1] and plane[2] are U and V at half resolution in
 * each dimension. stride[i] is the byte offset between consecutive rows of plane[i] and may
 * exceed the plane width.
 */
typedef struct
{
    uint8_t* plane[3];
    int32_t stride[3];
    int32_t width;
    int32_t height;
} sfa_image;

/**
 * The version of the library this build is compiled against, at runtime.
 *
 * Compare it with SFA_ABI_VERSION, which comes from this header, before creating anything and
 * treat a difference as fatal.
 */
SFA_API uint32_t sfa_abi_version(void);

/**
 * What this build is, in words, for a log line or a bug report.
 * Never NULL, owned by the library, and valid for the life of the process. It answers "which
 * build is this" and is not a compatibility check - use sfa_abi_version() for that.
 */
SFA_API const char* sfa_build_info(void);

#ifdef __cplusplus
}
#endif

#endif
