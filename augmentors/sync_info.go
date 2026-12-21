package augmentors

import (
	"fmt"
	"math/big"
	"time"
)

// SyncInfo is portable recording metadata. Source PTS is always unwrapped 90k
// presentation time, independent of output timestamps and segment numbering.
type SyncInfo struct {
	Version           int       `json:"version"`
	TimelineID        string    `json:"timeline_id"`
	Rate              FrameRate `json:"rate"`
	Epoch             uint64    `json:"epoch"`
	FirstSourcePTS90k *int64    `json:"first_source_pts90k,omitempty"`
	// LastUpdated records an SDK pairing consistent with the current mapping.
	// LastChanged advances only when the PTS-to-frame relationship changes.
	LastUpdated time.Time     `json:"last_updated,omitzero"`
	LastChanged time.Time     `json:"last_changed,omitzero"`
	Mappings    []SyncMapping `json:"mappings"`
	Parts       []PartTiming  `json:"parts,omitempty"`
}
type SyncMapping struct {
	Version             uint64 `json:"version"`
	Epoch               uint64 `json:"epoch"`
	EffectiveFromPTS90k int64  `json:"effective_from_pts90k"`
	VideoPTS90k         int64  `json:"video_pts90k"`
	MetadataFrame       uint64 `json:"metadata_frame"`
}

// PartTiming identifies the same first presentation frame in the stored part
// and the ingest source. LocalPTS90k need not be zero. Name is CLI convenience;
// Fabric can store this next to its part hash and pass it explicitly.
type PartTiming struct {
	Name         string `json:"name,omitempty"`
	SourcePTS90k int64  `json:"source_pts90k"`
	LocalPTS90k  int64  `json:"local_pts90k"`
	Epoch        uint64 `json:"epoch"`
}

func (s SyncInfo) Clone() SyncInfo {
	s.Mappings = append([]SyncMapping(nil), s.Mappings...)
	s.Parts = append([]PartTiming(nil), s.Parts...)
	if s.FirstSourcePTS90k != nil {
		p := *s.FirstSourcePTS90k
		s.FirstSourcePTS90k = &p
	}
	return s
}
func (s SyncInfo) Validate() error {
	if s.Version != 1 || s.TimelineID == "" {
		return fmt.Errorf("sync info requires version 1 and timeline_id")
	}
	if err := s.Rate.Validate(); err != nil {
		return err
	}
	if len(s.Mappings) == 0 {
		return fmt.Errorf("sync info has no accepted mapping")
	}
	for i, m := range s.Mappings {
		if m.Version == 0 {
			return fmt.Errorf("sync mapping requires a version")
		}
		if i > 0 {
			prev := s.Mappings[i-1]
			if m.Version <= prev.Version || m.Epoch < prev.Epoch || (m.Epoch == prev.Epoch && m.EffectiveFromPTS90k < prev.EffectiveFromPTS90k) {
				return fmt.Errorf("sync mappings must be ordered by epoch, effective PTS, and version")
			}
		}
	}
	return nil
}

// Frame selects the mapping valid for this part's epoch and presentation time.
// Integer rational arithmetic rounds signed frame differences symmetrically and
// supports explicit validity intervals without unsigned underflow.
func (s SyncInfo) Frame(part PartTiming, localPTS90k int64) (uint64, bool, error) {
	if err := s.Rate.Validate(); err != nil {
		return 0, false, err
	}
	source := new(big.Int).SetInt64(localPTS90k)
	source.Sub(source, big.NewInt(part.LocalPTS90k))
	source.Add(source, big.NewInt(part.SourcePTS90k))
	if !source.IsInt64() {
		return 0, false, fmt.Errorf("source PTS overflow")
	}
	var selected *SyncMapping
	for i := range s.Mappings {
		m := &s.Mappings[i]
		if m.Epoch == part.Epoch && m.EffectiveFromPTS90k <= source.Int64() {
			selected = m
		}
	}
	if selected == nil {
		return 0, false, nil
	}
	return selected.frame(source.Int64(), s.Rate)
}

func (m SyncMapping) frame(pts int64, rate FrameRate) (uint64, bool, error) {
	n := new(big.Int).Sub(big.NewInt(pts), big.NewInt(m.VideoPTS90k))
	negative := n.Sign() < 0
	n.Abs(n)
	n.Mul(n, new(big.Int).SetUint64(uint64(rate.Num)))
	divisor := new(big.Int).SetUint64(uint64(rate.Den) * 90000)
	if divisor.Sign() == 0 {
		return 0, false, fmt.Errorf("invalid synchronization rate")
	}
	n.Add(n, new(big.Int).Rsh(new(big.Int).Set(divisor), 1))
	n.Quo(n, divisor)
	if negative {
		n.Neg(n)
	}
	n.Add(n, new(big.Int).SetUint64(m.MetadataFrame))
	if n.Sign() < 0 {
		return 0, false, nil
	}
	if !n.IsUint64() {
		return 0, false, fmt.Errorf("metadata index overflow")
	}
	return n.Uint64(), true, nil
}

// ObservePair accepts a new SDK offset or confirms a held offset. A held
// offset alone (without a paired document) must never refresh the timestamps.
func (s *SyncInfo) ObservePair(pts int64, frame uint64, newOffset bool, now time.Time) (bool, error) {
	predicted, valid, err := s.Frame(PartTiming{Epoch: s.Epoch}, pts)
	if err != nil {
		return false, err
	}
	if !valid || predicted != frame {
		if !newOffset {
			return false, nil
		}
		s.Mappings = append(s.Mappings, SyncMapping{
			Version: uint64(len(s.Mappings) + 1), Epoch: s.Epoch, EffectiveFromPTS90k: pts,
			VideoPTS90k: pts, MetadataFrame: frame,
		})
		s.LastChanged = now.UTC()
	}
	s.LastUpdated = now.UTC()
	return true, nil
}

// FrameRange is a half-open interval of producer frame indices.
type FrameRange struct{ First, End uint64 }

// FrameRanges splits a video part at mapping changes, excluding any prefix
// before the first match. A correction may jump in either direction, so the
// ranges need not be contiguous or sorted by metadata frame.
func (s SyncInfo) FrameRanges(part PartTiming, duration90k int64) ([]FrameRange, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	end := part.SourcePTS90k + duration90k
	if duration90k <= 0 || end <= part.SourcePTS90k {
		return nil, fmt.Errorf("invalid part duration or PTS overflow")
	}
	var ranges []FrameRange
	for i, m := range s.Mappings {
		if m.Epoch != part.Epoch || m.EffectiveFromPTS90k >= end {
			continue
		}
		start, stop := max(part.SourcePTS90k, m.EffectiveFromPTS90k), end
		if i+1 < len(s.Mappings) && s.Mappings[i+1].Epoch == part.Epoch {
			stop = min(stop, s.Mappings[i+1].EffectiveFromPTS90k)
		}
		if stop <= start {
			continue
		}
		// Evaluate both endpoints using this mapping, including the exclusive
		// end where a later mapping may already be in effect.
		first, _, err := m.frame(start, s.Rate)
		if err != nil {
			return nil, err
		}
		limit, ok, err := m.frame(stop, s.Rate)
		if err != nil {
			return nil, err
		}
		if ok && limit > first {
			ranges = append(ranges, FrameRange{first, limit})
		}
	}
	return ranges, nil
}
