package avpipe

/*
#cgo linux LDFLAGS: -ldl
#include "avpipe_xc.h"
#include "avpipe.h"
*/
import "C"

import (
	"fmt"
	"unsafe"

	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/bridge"
	"github.com/eluv-io/avpipe/augmentors/tgi"
	"github.com/eluv-io/avpipe/goavpipe"
)

func newAugmentation(params *goavpipe.XcParams) (*bridge.Handle, error) {
	if params.Augmentation == nil {
		if params.AugmentationSource != nil {
			return nil, fmt.Errorf("augmentation source requires configuration")
		}
		return nil, nil
	}
	syncOnly := params.Augmentation.TGI != nil && params.Augmentation.TGI.Mode == "sync"
	if (params.BypassTranscoding && !syncOnly) || params.InputCfg.CopyMode == goavpipe.CopyModeRawOnly || params.XcType != goavpipe.XcVideo && params.XcType != goavpipe.XcAll && params.XcType != 0 || params.Deinterlace != 0 || params.ForceEqualFDuration || params.VideoLayout != 0 || params.PreserveDolbyVision || params.BitDepth > 8 {
		return nil, fmt.Errorf("augmentation requires progressive SDR video transcoding without timestamp rewriting or deinterlacing")
	}
	if syncOnly && params.StartTimeTs != 0 {
		return nil, fmt.Errorf("sync ingest requires start_time_ts=0")
	}
	config := params.Augmentation
	if config.TGI != nil {
		source, ok := params.AugmentationSource.(augmentors.ReferenceSource)
		if !ok {
			return nil, fmt.Errorf("TGI synchronization requires a reference source")
		}
		var err error
		config, err = tgi.PrepareConfig(config, source.FrameRate())
		if err != nil {
			return nil, err
		}
	}
	return bridge.New(config, params.AugmentationSource)
}

func initCAugmentation(params *C.xcparams_t, h *bridge.Handle) {
	if h != nil {
		C.init_augmentation(params, C.uintptr_t(h.ID()), (*C.aug_config)(h.ConfigPointer()))
	}
}

//export AVPipeAugmentAt
func AVPipeAugmentAt(handle C.uintptr_t, pts90k C.int64_t, out *C.aug_metadata) C.int {
	return C.int(bridge.At(uintptr(handle), int64(pts90k), unsafe.Pointer(out)))
}

//export AVPipeAugmentQuery
func AVPipeAugmentQuery(handle C.uintptr_t, request *C.aug_request, out *C.aug_metadata) C.int {
	return C.int(bridge.Query(uintptr(handle), unsafe.Pointer(request), unsafe.Pointer(out)))
}
