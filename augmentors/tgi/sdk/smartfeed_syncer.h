#ifndef SMARTFEED_SYNCER_H
#define SMARTFEED_SYNCER_H

/*
 * SmartFeed Syncer - which SmartFeed metadata document belongs to each of the host's frames.
 *
 * The metadata documents and the host's frames are labelled on different timelines, and the two
 * need not agree: pairing a document with the frame of the same timecode can put an advert on the
 * wrong picture. The syncer is given each frame and the documents the host receives, and names the
 * document that belongs to each frame. Call it on every frame, ahead of the augmentor
 * (smartfeed_augmentor.h), which ships in the same library. It needs no GPU.
 *
 * Typical use:
 *
 *     sfa_syncer* syncer;
 *     if (sfa_syncer_init(&params, &syncer) != SFA_OK) { ... }
 *
 *     for each frame:
 *         sfa_sync_result sync;
 *         switch (sfa_syncer_push_frame(syncer, &frame, frame_number,
 *                                       newest_doc, newest_len, newest_key, &sync))
 *         {
 *         case SFA_NEW_OFFSET:       log it, then as below
 *         case SFA_OFFSET_UNCHANGED: if sync.document_key is not empty, augment with the document
 *                                    stored under that key;                   break;
 *         case SFA_NO_OFFSET:        not synced yet: pass the frame through;  break;
 *         default:                   log sfa_syncer_last_error(syncer);
 *         }
 *
 *     sfa_syncer_destroy(syncer);
 */

#include "smartfeed_common.h"

#ifdef __cplusplus
extern "C" {
#endif

typedef struct sfa_syncer sfa_syncer;

/**
 * The longest key a document may be given, in bytes, not counting the terminating null. The key is
 * the host's own name for the document - see sfa_syncer_push_document.
 */
#define SFA_DOCUMENT_KEY_MAX 63

/** Each frame is one picture. */
#define SFA_PROGRESSIVE 0

/** Each frame holds two fields, top field first. */
#define SFA_INTERLACED_TOP_FIRST 1

typedef struct
{
    /**
     * The rate of the frames as the host hands them over: 29.97 for 1080i, 59.94 for 720p or
     * 1080p at 59.94, and so on. Must be a broadcast rate.
     */
    double fps;

    /** SFA_PROGRESSIVE or SFA_INTERLACED_TOP_FIRST. */
    int32_t scan;

    /** Optional tuning, as supplied by SmartFeed support. NULL otherwise. */
    const char* tuning_json;

    sfa_log_fn log_cb;
    void* log_user;
} sfa_syncer_params;

/**
 * Which document belongs to the frame just pushed.
 *
 * Only an offset the syncer is confident of is reported. The first one takes several seconds of
 * frames and documents to arrive, deliberately: a wrong offset puts adverts on the wrong pictures,
 * a late one only delays them.
 */
typedef struct
{
    /**
     * The key the host gave the document that belongs to this frame, exactly as it was given,
     * null-terminated. For an interlaced frame, the document of its top field.
     *
     * Empty when there is no offset, and also when there is one but the document for this frame
     * never reached the syncer, or reached it with no key: the host has no document to pair this
     * frame with, and passes it through.
     *
     * Pair by this. It already accounts for the offset and for midnight, so the host does no
     * timecode arithmetic of its own.
     */
    char document_key[SFA_DOCUMENT_KEY_MAX + 1];

    /**
     * The same answer as a number, for logging: the document's position in its day minus this
     * frame's number, in pictures at the documents' rate (an interlaced frame number counts two
     * pictures). Meaningful only when frame_number is the host's timecode converted to frames, when
     * it is the offset between the two timecodes. Positive when the documents are labelled ahead
     * of the frames.
     */
    int64_t offset_pictures;
    double offset_ms;
} sfa_sync_result;

/** What a syncer has seen. Counts are cumulative since sfa_syncer_init. */
typedef struct
{
    /** Calls to sfa_syncer_push_frame. */
    uint64_t frames_seen;

    /** Frames pushed before any usable document had arrived. They cannot be synced. */
    uint64_t frames_before_first_document;

    /**
     * Frames whose frame_number did not follow on from the previous frame's: a wrap, a restart, a
     * repeat or a large jump. Harmless now and then; a count that grows with every frame means
     * frame_number is not being computed as sfa_syncer_push_frame describes.
     */
    uint64_t frames_out_of_sequence;

    /** Documents accepted, and documents that could not be used. */
    uint64_t documents_used;
    uint64_t documents_unusable;

    /** Offsets reported as SFA_NEW_OFFSET. */
    uint64_t offsets_reported;

    /** Time spent inside sfa_syncer_push_frame, in microseconds. */
    uint64_t push_time_us_total;
    uint64_t push_time_us_max;
} sfa_syncer_stats;

/**
 * Creates a syncer. It starts one background thread of its own, which sfa_syncer_destroy joins.
 * On failure *out is NULL.
 */
SFA_API sfa_status sfa_syncer_init(const sfa_syncer_params* params, sfa_syncer** out);

/**
 * Hands the syncer one frame, and optionally one metadata document, and says which document
 * belongs to the frame.
 *
 * `frame_number` is the host's number for this frame, in FRAMES at params.fps: it grows by one
 * from one frame to the next. Its origin does not matter. Any of these will do:
 *
 *   - the frame's presentation timestamp converted to frames. For an MPEG-TS PTS (90 kHz):
 *         frame_number = llround(pts * params.fps / 90000.0)
 *     NOT the raw PTS, which steps by 3003 a frame at 29.97 and by 1501 or 1502 at 59.94. Use the
 *     PTS of the decoded frame, in display order, not of the packet in decode order.
 *   - the frame's timecode converted to frames.
 *   - a counter of frames since start-up.
 *
 * Frames the host drops may leave gaps. A number that wraps, restarts or jumps - a PTS wrap, a
 * timecode back at zero after midnight, a stream restart - needs nothing from the host. Always pass
 * the frame's own number, never one adjusted by an answer from here.
 *
 * Pair by out->document_key, which is right whatever the numbering.
 *
 * `document` and `document_key` are optional: any per-frame SmartFeed document the host has
 * received - normally the newest - and the key it is stored under, exactly as for
 * sfa_syncer_push_document. It need not be the document for this frame. Either may be NULL.
 *
 * Returns SFA_NEW_OFFSET, SFA_OFFSET_UNCHANGED or SFA_NO_OFFSET, with `out` (which may be NULL)
 * filled for the first two. Takes well under a millisecond.
 *
 * The frame and the document need only be valid for the duration of the call. A syncer must not be
 * used concurrently from more than one thread; separate syncers are independent.
 */
SFA_API sfa_status sfa_syncer_push_frame(sfa_syncer* syncer, const sfa_image* frame, int64_t frame_number,
                                         const char* document, int32_t document_len, const char* document_key,
                                         sfa_sync_result* out);

/**
 * Hands the syncer a document with no frame, for documents that arrive with no frame to go with
 * them. SFA_OK, or an error.
 *
 * `document` is one per-picture SmartFeed document as received, UTF-8, need not be null-terminated.
 * It must carry its "timecode" and "frameHash" as the producer wrote them.
 *
 * `document_key` is the host's own name for the document - whatever it stores documents by: the
 * timecode, an index, a file name - null-terminated, at most SFA_DOCUMENT_KEY_MAX bytes. It is never
 * interpreted; it is only handed back, in sfa_sync_result.document_key, for the frame the document
 * belongs to. NULL for a document the host will never pair with a frame. Keys are kept for the last
 * half hour of documents.
 */
SFA_API sfa_status sfa_syncer_push_document(sfa_syncer* syncer, const char* document, int32_t document_len,
                                            const char* document_key);

/** Fills `out` with what this syncer has seen. */
SFA_API sfa_status sfa_syncer_get_stats(sfa_syncer* syncer, sfa_syncer_stats* out);

/** Destroys a syncer and joins its thread. Passing NULL is permitted. */
SFA_API void sfa_syncer_destroy(sfa_syncer* syncer);

/**
 * A description of the most recent failure on this syncer, or an empty string. Never NULL. The
 * pointer remains valid until the next call on the same syncer.
 */
SFA_API const char* sfa_syncer_last_error(sfa_syncer* syncer);

#ifdef __cplusplus
}
#endif

#endif
