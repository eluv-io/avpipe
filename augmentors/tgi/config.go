package tgi

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"github.com/eluv-io/avpipe/augmentors"
	"sort"
)

// PrepareConfig resolves runtime settings for a JSON-configured TGI job. An
// application can supply decoded Creatives directly (e.g. Fabric's asset cache).
func PrepareConfig(input *augmentors.Config, rate augmentors.FrameRate) (*augmentors.Config, error) {
	c := *input
	if c.Kind != "tgi" || c.TGI == nil {
		return nil, fmt.Errorf("requires type tgi and a tgi object")
	}
	t := *c.TGI
	c.TGI = &t
	if t.Mode == "" {
		t.Mode = "sync_render"
	}
	if t.Mode != "sync_render" && t.Mode != "sync" && t.Mode != "render" {
		return nil, fmt.Errorf("tgi.mode must be sync_render, sync, or render")
	}
	if t.Mode == "sync" {
		c.Creatives = nil
	}
	if t.Mode == "sync" && t.TimelineID == "" {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return nil, err
		}
		t.TimelineID = hex.EncodeToString(id[:])
	}
	if t.Mode == "render" {
		if t.SyncInfo == nil || t.Part == nil {
			return nil, fmt.Errorf("render mode requires sync_info and part timing")
		}
		if err := t.SyncInfo.Validate(); err != nil {
			return nil, err
		}
		if uint64(t.SyncInfo.Rate.Num)*uint64(rate.Den) != uint64(rate.Num)*uint64(t.SyncInfo.Rate.Den) {
			return nil, fmt.Errorf("sync and MADS frame rates differ")
		}
		if t.TimelineID != "" && t.TimelineID != t.SyncInfo.TimelineID {
			return nil, fmt.Errorf("sync timeline_id mismatch")
		}
	}
	if t.SyncMode == "" {
		t.SyncMode = "continuous"
	}
	if t.Library == "" {
		return nil, fmt.Errorf("tgi.library is required")
	}
	c.Library = t.Library
	c.Rate = rate
	c.CUDADevice = -1
	if t.CUDADevice != nil {
		c.CUDADevice = *t.CUDADevice
	}
	if len(c.Creatives) == 0 && t.Mode != "sync" {
		names := make([]string, 0, len(t.Creatives))
		for name := range t.Creatives {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			creative, err := LoadCreative(name, t.Creatives[name])
			if err != nil {
				return nil, fmt.Errorf("creative %s: %w", name, err)
			}
			c.Creatives = append(c.Creatives, creative)
		}
	}
	return &c, c.Validate()
}
