// Package native owns the FFmpeg and SmartFeed C pipeline. All operations on a
// Pipeline must run on one locked OS thread, including Open and Close.
package native

import "github.com/eluv-io/avpipe/augmentors"

type Config struct {
	Input, Output, Library, Filter, Preset, CRF string
	CUDADevice                                  int
	SyncOnce                                    bool
	Duration90k                                 int64
	Creatives                                   []augmentors.Creative
}
type Info struct {
	Width, Height, FPSNum, FPSDen int
	Build                         string
}
type Document struct {
	Key  string
	JSON []byte
}
type Metadata struct {
	FrameIndex    uint64
	HasFrame      bool
	Key           string
	JSON, Mask    []byte
	Width, Height int
}
type Result struct {
	PTS90k, FrameNumber, OffsetPictures int64
	SyncStatus, AugmentStatus           int
	MetadataFound                       bool
	SyncUS, AugmentUS                   int64
	PlacementsDrawn                     uint64
	Key                                 string
}
type Stats struct {
	Frames, Unsynced, Missing, Augmented, Unmodified, Offsets                   uint64
	DocumentsUsed, DocumentsUnusable, FramesOutOfSequence, FramesBeforeDocument uint64
	SkippedNoCreative, SkippedNoMask, NotLive                                   uint64
}
type Callbacks interface {
	ResetDocuments() error
	NextDocument() (Document, bool, error)
	Metadata(key string, videoFrame int64, fixed bool) (Metadata, bool, error)
	Trace(Result) error
}

const (
	OK              = 0
	Unmodified      = 1
	NoOffset        = 6
	OffsetUnchanged = 7
	NewOffset       = 8
	FixedOffset     = 9 // Host lookup using a previously acquired anchor; no SDK match.
)

func StatusName(status int) string {
	switch status {
	case -1:
		return ""
	case OK:
		return "OK"
	case Unmodified:
		return "UNMODIFIED"
	case 2:
		return "REFUSED"
	case 3:
		return "INVALID"
	case 4:
		return "INTERNAL"
	case 5:
		return "FRAME_DAMAGED"
	case NoOffset:
		return "NO_OFFSET"
	case OffsetUnchanged:
		return "OFFSET_UNCHANGED"
	case FixedOffset:
		return "FIXED_OFFSET"
	case NewOffset:
		return "NEW_OFFSET"
	default:
		return "UNKNOWN"
	}
}
