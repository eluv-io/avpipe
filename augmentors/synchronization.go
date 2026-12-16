package augmentors

// Request addresses reference metadata independently of the video's timeline.
type Request struct {
	Operation Operation
	Key       string
	Frame     uint64
}
type Operation int

const (
	NextDocument Operation = iota + 1
	DocumentByKey
	DocumentByFrame
	DocumentIdentityByKey // JSON + frame identity, without reconstructing a mask
	ResetDocuments        // replay retained reference documents after video timeline reset
)

// ReferenceSource supplies original documents for synchronization and exact
// lookups after matching. NextDocument returns JSON only; lookups decode masks.
// Calls are serialized on the video worker; Close must also be safe on cancel.
type ReferenceSource interface {
	Source
	Query(Request) (*Metadata, Status, error)
	FrameRate() FrameRate
}

// Anchor maps PTS-derived video frame numbers to the producer's frame grid.
// Set only from an accepted matched pair, never from the SDK's diagnostic offset.
type Anchor struct {
	Video    int64
	Metadata uint64
}

func (a Anchor) Frame(video int64) (uint64, bool) {
	if video < a.Video {
		return 0, false
	}
	delta := uint64(video) - uint64(a.Video)
	if delta > ^uint64(0)-a.Metadata {
		return 0, false
	}
	return a.Metadata + delta, true
}

// TGIConfig is the TGI-specific JSON supplied by CLI or Content Fabric. Local
// paths are resolved by the application. Fabric can supply its own Source and
// decoded creative pixels instead of using local files.
type TGIConfig struct {
	Mode       string            `json:"mode,omitempty"` // sync_render (default), sync, render
	TimelineID string            `json:"timeline_id,omitempty"`
	SyncInput  string            `json:"sync_input,omitempty"`
	SyncOutput string            `json:"sync_output,omitempty"`
	SyncInfo   *SyncInfo         `json:"sync_info,omitempty"`
	Part       *PartTiming       `json:"part,omitempty"`
	Metadata   string            `json:"metadata,omitempty"`
	Library    string            `json:"library"`
	SyncMode   string            `json:"sync_mode"`
	CUDADevice *int              `json:"cuda_device,omitempty"`
	Creatives  map[string]string `json:"creatives"`
}
