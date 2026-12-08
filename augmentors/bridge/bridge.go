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
}

func New(config *augmentors.Config, source augmentors.Source) (*Handle, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if source == nil {
		return nil, fmt.Errorf("augmentation metadata source is required")
	}
	h := &Handle{source: source, config: (*C.aug_config)(C.calloc(1, C.sizeof_aug_config))}
	if h.config == nil {
		return nil, fmt.Errorf("allocate augmentation configuration")
	}
	c := h.config
	c.kind = C.CString(config.Kind)
	c.library = C.CString(config.Library)
	c.fps_num = C.uint32_t(config.Rate.Num)
	c.fps_den = C.uint32_t(config.Rate.Den)
	c.cuda_device = C.int(config.CUDADevice)
	c.wait_ms = C.int(config.WaitMS)
	if config.FailOnMissing {
		c.fail_on_missing = 1
	}
	c.n_creatives = C.int(len(config.Creatives))
	c.creatives = (*C.aug_creative)(C.calloc(C.size_t(len(config.Creatives)), C.sizeof_aug_creative))
	if c.creatives == nil {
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
	*out = C.aug_metadata{json: (*C.char)(h.json), json_len: C.int32_t(len(m.Document))}
	if m.Mask != nil {
		out.mask = (*C.uint8_t)(h.mask)
		out.width = C.int32_t(m.Width)
		out.height = C.int32_t(m.Height)
	}
	return int(C.AUG_READY)
}
