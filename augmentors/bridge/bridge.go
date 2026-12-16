// Package bridge owns the Go/C lifetime of one augmentation source. Only the
// exported callback thunk and job wiring need to live in the avpipe root package.
package bridge

/*
#include "../augmentor.h"
#include <stdlib.h>
#include <string.h>
*/
import "C"

import (
	"fmt"
	"runtime/cgo"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/eluv-io/avpipe/augmentors"
)

type Handle struct {
	source                 augmentors.Source
	config                 *C.aug_config
	handle                 cgo.Handle
	json, mask             unsafe.Pointer
	jsonCap, maskCap       int
	cancelled              atomic.Bool
	closeOnce, releaseOnce sync.Once
	errMu                  sync.Mutex
	err                    error
	anchor                 augmentors.Anchor
	onSync                 func(augmentors.SyncInfo) error
	syncState              augmentors.SyncInfo
	syncInput              *augmentors.SyncInfo
	partTiming             augmentors.PartTiming
	observed               bool
}

func New(config *augmentors.Config, source augmentors.Source) (*Handle, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if config.TGI != nil {
		if _, ok := source.(augmentors.ReferenceSource); !ok {
			return nil, fmt.Errorf("TGI synchronization requires a reference source")
		}
	}
	if source == nil {
		return nil, fmt.Errorf("augmentation metadata source is required")
	}
	h := &Handle{source: source, onSync: config.OnSync, config: (*C.aug_config)(C.calloc(1, C.sizeof_aug_config))}
	if h.config == nil {
		return nil, fmt.Errorf("allocate augmentation configuration")
	}
	c := h.config
	c.kind = C.CString(config.Kind)
	c.library = C.CString(config.Library)
	c.fps_num = C.uint32_t(config.Rate.Num)
	c.fps_den = C.uint32_t(config.Rate.Den)
	if config.TGI != nil {
		h.syncState = augmentors.SyncInfo{Version: 1, TimelineID: config.TGI.TimelineID, Rate: config.Rate}
		if config.TGI.Mode == "sync" {
			c.mode = 1
		}
		if config.TGI.Mode == "render" {
			c.mode = 2
			snapshot := config.TGI.SyncInfo.Clone()
			h.syncInput = &snapshot
			h.partTiming = *config.TGI.Part
		}
		c.sync_mode = 1
		if config.TGI.SyncMode == "once" {
			c.sync_mode = 2
		}
	}
	c.cuda_device = C.int(config.CUDADevice)
	c.wait_ms = C.int(config.WaitMS)
	if config.FailOnMissing {
		c.fail_on_missing = 1
	}
	c.n_creatives = C.int(len(config.Creatives))
	if len(config.Creatives) > 0 {
		c.creatives = (*C.aug_creative)(C.calloc(C.size_t(len(config.Creatives)), C.sizeof_aug_creative))
	}
	if c.creatives == nil && len(config.Creatives) > 0 {
		C.free(unsafe.Pointer(c.kind))
		C.free(unsafe.Pointer(c.library))
		C.free(unsafe.Pointer(c))
		return nil, fmt.Errorf("allocate creatives")
	}
	for i, creative := range config.Creatives {
		v := &unsafe.Slice(c.creatives, len(config.Creatives))[i]
		v.name = C.CString(creative.Name)
		v.width = C.int(creative.Width)
		v.height = C.int(creative.Height)
		v.bgra = (*C.uint8_t)(C.CBytes(creative.BGRA))
	}
	h.handle = cgo.NewHandle(h)
	return h, nil
}

func (h *Handle) ID() uintptr                   { return uintptr(h.handle) }
func (h *Handle) ConfigPointer() unsafe.Pointer { return unsafe.Pointer(h.config) }
func (h *Handle) Error() error                  { h.errMu.Lock(); defer h.errMu.Unlock(); return h.err }
func (h *Handle) fail(err error) int {
	h.errMu.Lock()
	h.err = err
	h.errMu.Unlock()
	return int(C.AUG_ERROR)
}
func (h *Handle) close() {
	h.closeOnce.Do(func() {
		if err := h.source.Close(); err != nil {
			h.fail(err)
		}
	})
}
func (h *Handle) Cancel() { h.cancelled.Store(true); h.close() }
func (h *Handle) Release() {
	if h == nil {
		return
	}
	h.releaseOnce.Do(func() {
		h.close()
		h.handle.Delete()
		C.free(h.json)
		C.free(h.mask)
		c := h.config
		for _, v := range unsafe.Slice(c.creatives, int(c.n_creatives)) {
			C.free(unsafe.Pointer(v.name))
			C.free(unsafe.Pointer(v.bgra))
		}
		C.free(unsafe.Pointer(c.creatives))
		C.free(unsafe.Pointer(c.kind))
		C.free(unsafe.Pointer(c.library))
		C.free(unsafe.Pointer(c))
	})
}

func copyBuffer(pointer *unsafe.Pointer, capacity *int, data []byte) error {
	if len(data) > *capacity {
		p := C.realloc(*pointer, C.size_t(len(data)))
		if p == nil {
			return fmt.Errorf("allocate metadata buffer")
		}
		*pointer, *capacity = p, len(data)
	}
	if len(data) > 0 {
		C.memcpy(*pointer, unsafe.Pointer(&data[0]), C.size_t(len(data)))
	}
	return nil
}

// At is called serially from the video's C worker, including decoder drain.
// Buffers are C-owned and remain valid until the next call or job release.
func At(handle uintptr, pts90k int64, output unsafe.Pointer) (rc int) {
	var h *Handle
	defer func() {
		if v := recover(); v != nil {
			rc = int(C.AUG_ERROR)
			if h != nil {
				h.fail(fmt.Errorf("augmentation callback: %v", v))
			}
		}
	}()
	h = cgo.Handle(handle).Value().(*Handle)
	if h.cancelled.Load() {
		return int(C.AUG_CANCELLED)
	}
	m, status, err := h.source.At(augmentors.Position{PTS90k: pts90k})
	if h.cancelled.Load() {
		return int(C.AUG_CANCELLED)
	}
	if err != nil {
		return h.fail(err)
	}
	switch status {
	case augmentors.Absent:
		return int(C.AUG_ABSENT)
	case augmentors.NotYet:
		return int(C.AUG_NOT_YET)
	case augmentors.Available:
	default:
		return h.fail(fmt.Errorf("unknown augmentation source status %d", status))
	}
	return h.copyMetadata(m, output)
}

func (h *Handle) copyMetadata(m *augmentors.Metadata, output unsafe.Pointer) int {
	if m == nil || len(m.Document) == 0 || len(m.Document) > int(augmentors.DefaultMaxPayload) {
		return h.fail(fmt.Errorf("invalid augmentation document"))
	}
	if m.Mask != nil && (m.Width <= 0 || m.Height <= 0 || m.Width > (64<<20)/m.Height || len(m.Mask) != m.Width*m.Height) {
		return h.fail(fmt.Errorf("invalid augmentation mask"))
	}
	if err := copyBuffer(&h.json, &h.jsonCap, m.Document); err != nil {
		return h.fail(err)
	}
	if err := copyBuffer(&h.mask, &h.maskCap, m.Mask); err != nil {
		return h.fail(err)
	}
	out := (*C.aug_metadata)(output)
	*out = C.aug_metadata{frame_index: C.uint64_t(m.Frame), json: (*C.char)(h.json), json_len: C.int32_t(len(m.Document))}
	if len(m.Key) > 63 {
		return h.fail(fmt.Errorf("metadata key exceeds 63 bytes"))
	}
	copy(unsafe.Slice((*byte)(unsafe.Pointer(&out.key[0])), len(out.key)), m.Key)
	if m.HasFrame {
		out.has_frame = 1
	}
	if m.Mask != nil {
		out.mask = (*C.uint8_t)(h.mask)
		out.width = C.int32_t(m.Width)
		out.height = C.int32_t(m.Height)
	}
	return int(C.AUG_READY)

}

// Query is the synchronization callback. The source owns compressed records;
// this bridge reconstructs only the selected mask and owns C-facing buffers.
func Query(handle uintptr, request, output unsafe.Pointer) (rc int) {
	var h *Handle
	defer func() {
		if v := recover(); v != nil {
			rc = int(C.AUG_ERROR)
			if h != nil {
				h.fail(fmt.Errorf("augmentation query: %v", v))
			}
		}
	}()
	h = cgo.Handle(handle).Value().(*Handle)
	if h.cancelled.Load() {
		return int(C.AUG_CANCELLED)
	}
	source, ok := h.source.(augmentors.ReferenceSource)
	if !ok {
		return h.fail(fmt.Errorf("source does not support reference queries"))
	}
	q := (*C.aug_request)(request)
	if q.operation == C.AUG_OBSERVE_FRAME {
		h.syncState.Rate = augmentors.FrameRate{Num: uint32(h.config.fps_num), Den: uint32(h.config.fps_den)}
		if !h.observed {
			p := int64(q.source_pts90k)
			h.syncState.FirstSourcePTS90k = &p
			h.observed = true
			if h.onSync != nil {
				if err := h.onSync(h.syncState.Clone()); err != nil {
					return h.fail(err)
				}
			}
		}
		return int(C.AUG_ABSENT)
	}
	if q.operation == C.AUG_PUBLISH_SYNC {
		effective := int64(q.source_pts90k)
		h.syncState.Mappings = append(h.syncState.Mappings, augmentors.SyncMapping{Version: uint64(len(h.syncState.Mappings) + 1), Epoch: h.syncState.Epoch, EffectiveFromPTS90k: effective, VideoPTS90k: int64(q.source_pts90k), MetadataFrame: uint64(q.metadata_frame)})
		if h.onSync != nil {
			if err := h.onSync(h.syncState.Clone()); err != nil {
				return h.fail(err)
			}
		}
		return int(C.AUG_ABSENT)
	}
	query := augmentors.Request{Operation: augmentors.NextDocument}
	if q.operation == C.AUG_SELECT_METADATA {
		query.Operation = augmentors.DocumentByKey
		if h.config.mode == 1 {
			query.Operation = augmentors.DocumentIdentityByKey
		}
		query.Key = C.GoString(q.key)
		if h.config.mode == 2 {
			index, valid, err := h.syncInput.Frame(h.partTiming, int64(q.source_pts90k))
			if err != nil {
				return h.fail(err)
			}
			if !valid {
				return int(C.AUG_ABSENT)
			}
			query.Operation = augmentors.DocumentByFrame
			query.Frame = index
		} else if q.fixed != 0 {
			index, ok := h.anchor.Frame(int64(q.video_frame))
			if !ok {
				return int(C.AUG_ABSENT)
			}
			query.Operation = augmentors.DocumentByFrame
			query.Frame = index
		}
	} else if q.operation == C.AUG_RESET_DOCUMENTS {
		query.Operation = augmentors.ResetDocuments
		h.syncState.Epoch++
		if h.onSync != nil {
			if err := h.onSync(h.syncState.Clone()); err != nil {
				return h.fail(err)
			}
		}
	} else if q.operation != C.AUG_NEXT_DOCUMENT {
		return h.fail(fmt.Errorf("unknown reference operation"))
	}
	rate := source.FrameRate()
	if h.config.mode == 1 && rate.Num != 0 && uint64(rate.Num)*uint64(h.config.fps_den) != uint64(h.config.fps_num)*uint64(rate.Den) {
		return h.fail(fmt.Errorf("MADS frame rate differs from ingest video"))
	}
	m, status, err := source.Query(query)
	if h.cancelled.Load() {
		return int(C.AUG_CANCELLED)
	}
	if err != nil {
		return h.fail(err)
	}
	if q.operation == C.AUG_RESET_DOCUMENTS {
		return int(C.AUG_ABSENT)
	}
	if status == augmentors.Absent {
		return int(C.AUG_ABSENT)
	}
	if status == augmentors.NotYet {
		return int(C.AUG_NOT_YET)
	}
	if status != augmentors.Available {
		return h.fail(fmt.Errorf("invalid reference status"))
	}
	if q.operation == C.AUG_SELECT_METADATA && h.config.mode == 1 && (m == nil || !m.HasFrame) {
		return h.fail(fmt.Errorf("sync publication requires metadata frame identity"))
	}
	if q.operation == C.AUG_SELECT_METADATA && q.fixed == 0 && h.config.sync_mode == 2 && h.config.mode != 2 {
		if m == nil || !m.HasFrame {
			return h.fail(fmt.Errorf("once synchronization requires metadata frame identity"))
		}
		h.anchor = augmentors.Anchor{Video: int64(q.video_frame), Metadata: m.Frame}
	}
	return h.copyMetadata(m, output)
}
