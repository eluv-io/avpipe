package augmentors

import (
	"fmt"
	"math/big"
	"strings"
)

// Position is recording-relative presentation time in 90 kHz ticks. Zero is the
// recording's first frame, not the first frame decoded by a particular ABR job.
type Position struct{ PTS90k int64 }

type Metadata struct {
	Key           string
	Frame         uint64
	HasFrame      bool
	Document      []byte
	Mask          []byte
	Width, Height int
}

type Status int

const (
	Absent Status = iota
	Available
	NotYet
)

// Source.At is an exact-frame, nonblocking lookup. Each job owns its source view.
// Close must be idempotent, concurrency-safe, and unblock background producers.
type Source interface {
	At(Position) (*Metadata, Status, error)
	Close() error
}

type Creative struct {
	Name          string `json:"name"`
	Width, Height int
	BGRA          []byte `json:"-"`
}

type Config struct {
	// In sync-only jobs, OnSync runs on the video worker with a detached snapshot. It may publish
	// recording metadata; it must not query the same source recursively.
	OnSync        func(SyncInfo) error `json:"-"`
	Kind          string               `json:"type"`
	TGI           *TGIConfig           `json:"tgi,omitempty"`
	Library       string               `json:"-"`
	Rate          FrameRate            `json:"-"`
	CUDADevice    int                  `json:"-"`
	Creatives     []Creative           `json:"-"`
	WaitMS        int                  `json:"-"`
	FailOnMissing bool                 `json:"-"`
}

func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("augmentation configuration is required")
	}
	if c.Kind != "tgi" {
		return fmt.Errorf("unsupported augmentor %q", c.Kind)
	}
	if c.TGI != nil && c.TGI.Mode != "render" && c.TGI.SyncMode != "continuous" && c.TGI.SyncMode != "once" {
		return fmt.Errorf("tgi.sync_mode must be continuous or once")
	}
	if c.Library == "" || strings.ContainsRune(c.Library, 0) {
		return fmt.Errorf("augmentor library is required")
	}
	// Sync-only ingest may start before the MADS program arrives. avpipe probes
	// the video rate in that case and checks the metadata rate when available.
	if err := c.Rate.Validate(); err != nil && !(c.TGI != nil && c.TGI.Mode == "sync" && c.Rate.Num == 0 && c.Rate.Den == 0) {
		return err
	}
	if c.Rate.Num > 1<<31-1 || c.Rate.Den > 1<<31-1 {
		return fmt.Errorf("augmentation rate exceeds FFmpeg rational range")
	}
	if c.WaitMS < 0 || c.WaitMS > 60000 {
		return fmt.Errorf("augmentation wait must be 0..60000 ms")
	}
	if (len(c.Creatives) == 0 && (c.TGI == nil || c.TGI.Mode != "sync")) || len(c.Creatives) > 32 {
		return fmt.Errorf("augmentation requires 1..32 creatives")
	}
	for _, creative := range c.Creatives {
		if creative.Name == "" || strings.ContainsRune(creative.Name, 0) || creative.Width <= 0 || creative.Height <= 0 || creative.Width > 16384 || creative.Height > 16384 || int64(creative.Width)*int64(creative.Height)*4 != int64(len(creative.BGRA)) {
			return fmt.Errorf("invalid creative %q", creative.Name)
		}
	}
	return nil
}

// Timeline maps recording time to the producer's frame grid. The two anchors
// are unwrapped input-stream PTS values in 90 kHz ticks, for recording frame zero
// and metadata frame zero respectively. They are never inferred from decode order.
type Timeline struct {
	RecordingInputPTS90k int64
	MetadataInputPTS90k  int64
	Rate                 FrameRate
}

func (t Timeline) Frame(p Position) (uint64, bool, error) {
	if err := t.Rate.Validate(); err != nil {
		return 0, false, err
	}
	n := new(big.Int).SetInt64(p.PTS90k)
	n.Add(n, new(big.Int).SetInt64(t.RecordingInputPTS90k))
	n.Sub(n, new(big.Int).SetInt64(t.MetadataInputPTS90k))
	if n.Sign() < 0 {
		return 0, false, nil
	}
	n.Mul(n, new(big.Int).SetUint64(uint64(t.Rate.Num)))
	d := new(big.Int).SetUint64(uint64(t.Rate.Den) * 90000)
	n.Add(n, new(big.Int).Quo(new(big.Int).Set(d), big.NewInt(2)))
	n.Quo(n, d)
	if !n.IsUint64() {
		return 0, false, fmt.Errorf("augmentation frame index overflow")
	}
	return n.Uint64(), true, nil
}
