//go:build cgo && (linux || darwin)

package native

/*
#cgo pkg-config: libavformat libavcodec libavutil libavfilter
#cgo linux LDFLAGS: -ldl
#include "pipeline.h"
#include <stdlib.h>
#include <string.h>
*/
import "C"

import (
	"context"
	"fmt"
	_ "github.com/eluv-io/avpipe/augmentors/tgi"
	"math"
	"runtime/cgo"
	"strings"
	"unsafe"
)

type bridge struct {
	ctx                      context.Context
	callbacks                Callbacks
	err                      error
	json, mask, key          unsafe.Pointer
	jsonCap, maskCap, keyCap int
}

func (b *bridge) copy(dst *unsafe.Pointer, cap *int, data []byte) error {
	if len(data) > *cap {
		memory := C.realloc(*dst, C.size_t(len(data)))
		if memory == nil {
			return fmt.Errorf("allocate metadata buffer")
		}
		*dst, *cap = memory, len(data)
	}
	if len(data) > 0 {
		C.memcpy(*dst, unsafe.Pointer(&data[0]), C.size_t(len(data)))
	}
	return nil
}
func (b *bridge) copyJSON(data []byte) error {
	if len(data) == 0 || len(data) > math.MaxInt32 {
		return fmt.Errorf("invalid JSON document length")
	}
	return b.copy(&b.json, &b.jsonCap, data)
}
func (b *bridge) recover(result *C.int) {
	if v := recover(); v != nil {
		b.err = fmt.Errorf("metadata callback panic: %v", v)
		*result = -1
	}
}

//export GoReplayCancelled
func GoReplayCancelled(handle C.uintptr_t) C.int {
	b := cgo.Handle(handle).Value().(*bridge)
	if b.ctx.Err() != nil {
		return 1
	}
	return 0
}

//export GoReplayNextDocument
func GoReplayNextDocument(handle C.uintptr_t, out *C.replay_document) (result C.int) {
	b := cgo.Handle(handle).Value().(*bridge)
	defer b.recover(&result)
	doc, ok, err := b.callbacks.NextDocument()
	if err != nil {
		b.err = err
		return -1
	}
	if !ok {
		return 0
	}
	if len(doc.Key) == 0 || len(doc.Key) > 63 || strings.ContainsRune(doc.Key, 0) {
		b.err = fmt.Errorf("invalid sync document key")
		return -1
	}
	if err = b.copyJSON(doc.JSON); err == nil {
		err = b.copy(&b.key, &b.keyCap, append([]byte(doc.Key), 0))
	}
	if err != nil {
		b.err = err
		return -1
	}
	*out = C.replay_document{key: (*C.char)(b.key), json: (*C.char)(b.json), json_len: C.int(len(doc.JSON))}
	return 1
}

//export GoReplayResetDocuments
func GoReplayResetDocuments(handle C.uintptr_t) (result C.int) {
	b := cgo.Handle(handle).Value().(*bridge)
	defer b.recover(&result)
	if err := b.callbacks.ResetDocuments(); err != nil {
		b.err = err
		return -1
	}
	return 0
}

//export GoReplayMetadata
func GoReplayMetadata(handle C.uintptr_t, r *C.replay_result, out *C.aug_metadata) (result C.int) {
	b := cgo.Handle(handle).Value().(*bridge)
	defer b.recover(&result)
	m, ok, err := b.callbacks.Metadata(C.GoString(&r.key[0]), int64(r.frame_number), r.sync_status == C.int(FixedOffset))
	if err != nil {
		b.err = err
		return -1
	}
	if !ok {
		return 0
	}
	if len(m.Key) > int(C.SFA_DOCUMENT_KEY_MAX) {
		b.err = fmt.Errorf("metadata key too long")
		return -1
	}
	keyBytes := unsafe.Slice((*byte)(unsafe.Pointer(&r.key[0])), len(r.key))
	clear(keyBytes)
	copy(keyBytes, m.Key)
	if err = b.copyJSON(m.JSON); err == nil {
		err = b.copy(&b.mask, &b.maskCap, m.Mask)
	}
	if err != nil {
		b.err = err
		return -1
	}
	*out = C.aug_metadata{frame_index: C.uint64_t(m.FrameIndex), json: (*C.char)(b.json), json_len: C.int32_t(len(m.JSON))}
	copy(unsafe.Slice((*byte)(unsafe.Pointer(&out.key[0])), len(out.key)), m.Key)
	if m.HasFrame {
		out.has_frame = 1
	}
	if len(m.Mask) > 0 {
		if m.Width <= 0 || m.Height <= 0 || m.Width > 16384 || m.Height > 16384 || int64(m.Width)*int64(m.Height) != int64(len(m.Mask)) {
			b.err = fmt.Errorf("invalid reconstructed mask")
			return -1
		}
		out.mask = (*C.uint8_t)(b.mask)
		out.width = C.int32_t(m.Width)
		out.height = C.int32_t(m.Height)
	}
	return 1
}

//export GoReplayTrace
func GoReplayTrace(handle C.uintptr_t, r *C.replay_result) (result C.int) {
	b := cgo.Handle(handle).Value().(*bridge)
	defer b.recover(&result)
	err := b.callbacks.Trace(Result{PTS90k: int64(r.pts90k), FrameNumber: int64(r.frame_number), OffsetPictures: int64(r.offset_pictures),
		SyncStatus: int(r.sync_status), AugmentStatus: int(r.augment_status), MetadataFound: r.metadata_found != 0,
		SyncUS: int64(r.sync_us), AugmentUS: int64(r.augment_us), PlacementsDrawn: uint64(r.placements_drawn), Key: C.GoString(&r.key[0])})
	if err != nil {
		b.err = err
		return -1
	}
	return 0
}

type Pipeline struct {
	ptr         *C.replay_pipeline
	bridge      *bridge
	handle      cgo.Handle
	allocations []unsafe.Pointer
	closed      bool
}

func Open(ctx context.Context, config Config, callbacks Callbacks) (*Pipeline, Info, error) {
	b := &bridge{ctx: ctx, callbacks: callbacks}
	p := &Pipeline{bridge: b, handle: cgo.NewHandle(b)}
	str := func(s string) *C.char {
		m := C.CString(s)
		p.allocations = append(p.allocations, unsafe.Pointer(m))
		return m
	}
	if len(config.Creatives) == 0 || len(config.Creatives) > 32 {
		p.Close()
		return nil, Info{}, fmt.Errorf("requires 1..32 creatives")
	}
	memory := C.calloc(C.size_t(len(config.Creatives)), C.size_t(C.sizeof_sfa_creative))
	if memory == nil {
		p.Close()
		return nil, Info{}, fmt.Errorf("allocate creatives")
	}
	p.allocations = append(p.allocations, memory)
	images := unsafe.Slice((*C.sfa_creative)(memory), len(config.Creatives))
	for i, c := range config.Creatives {
		if c.Width <= 0 || c.Height <= 0 || c.Width > 16384 || c.Height > 16384 || int64(c.Width)*int64(c.Height)*4 != int64(len(c.BGRA)) {
			p.Close()
			return nil, Info{}, fmt.Errorf("invalid creative %q", c.Name)
		}
		pixels := C.CBytes(c.BGRA)
		if pixels == nil {
			p.Close()
			return nil, Info{}, fmt.Errorf("allocate creative pixels")
		}
		p.allocations = append(p.allocations, pixels)
		images[i] = C.sfa_creative{name: str(c.Name), bgra: (*C.uint8_t)(pixels), width: C.int32_t(c.Width), height: C.int32_t(c.Height), stride: C.int32_t(c.Width * 4)}
	}
	options := C.replay_config{input: str(config.Input), output: str(config.Output), library: str(config.Library), filter: str(config.Filter), preset: str(config.Preset), crf: str(config.CRF), cuda_device: C.int(config.CUDADevice), n_creatives: C.int(len(images)), creatives: (*C.sfa_creative)(memory), duration90k: C.int64_t(config.Duration90k)}
	if config.SyncOnce {
		options.sync_once = 1
	}
	if C.replay_open(&p.ptr, &options, C.uintptr_t(p.handle)) != 0 {
		err := p.failure()
		p.Close()
		return nil, Info{}, err
	}
	var info C.replay_info
	C.replay_info_get(p.ptr, &info)
	return p, Info{Width: int(info.width), Height: int(info.height), FPSNum: int(info.fps_num), FPSDen: int(info.fps_den), Build: C.GoString(info.build)}, nil
}
func (p *Pipeline) failure() error {
	if err := p.bridge.ctx.Err(); err != nil {
		return err
	}
	if p.bridge.err != nil {
		return p.bridge.err
	}
	return fmt.Errorf("%s", C.GoString(C.replay_error(p.ptr)))
}
func (p *Pipeline) Next() (int64, bool, error) {
	var stamp C.int64_t
	rc := C.replay_next(p.ptr, &stamp)
	if rc < 0 {
		return 0, false, p.failure()
	}
	return int64(stamp), rc > 0, nil
}
func (p *Pipeline) Process() error {
	if C.replay_process(p.ptr) != 0 {
		return p.failure()
	}
	return nil
}
func (p *Pipeline) Finish() error {
	if C.replay_finish(p.ptr) != 0 {
		return p.failure()
	}
	return nil
}
func (p *Pipeline) Stats() Stats {
	var s C.replay_stats
	C.replay_stats_get(p.ptr, &s)
	return Stats{Frames: uint64(s.frames), Unsynced: uint64(s.unsynced), Missing: uint64(s.missing), Augmented: uint64(s.augmented), Unmodified: uint64(s.unmodified), Offsets: uint64(s.offsets),
		DocumentsUsed: uint64(s.sync.documents_used), DocumentsUnusable: uint64(s.sync.documents_unusable), FramesOutOfSequence: uint64(s.sync.frames_out_of_sequence), FramesBeforeDocument: uint64(s.sync.frames_before_first_document),
		SkippedNoCreative: uint64(s.render.skipped_no_creative), SkippedNoMask: uint64(s.render.skipped_no_mask), NotLive: uint64(s.render.not_live)}
}
func (p *Pipeline) Close() {
	if p.closed {
		return
	}
	p.closed = true
	C.replay_close(p.ptr)
	p.ptr = nil
	p.handle.Delete()
	C.free(p.bridge.json)
	C.free(p.bridge.mask)
	C.free(p.bridge.key)
	for _, a := range p.allocations {
		C.free(a)
	}
}
