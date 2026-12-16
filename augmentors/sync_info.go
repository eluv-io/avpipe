package augmentors

import (
	"fmt"
	"math/big"
)

// SyncInfo is portable recording metadata. Source PTS is always unwrapped 90k
// presentation time, independent of output timestamps and segment numbering.
type SyncInfo struct {
	Version           int           `json:"version"`
	TimelineID        string        `json:"timeline_id"`
	Rate              FrameRate     `json:"rate"`
	Epoch             uint64        `json:"epoch"`
	FirstSourcePTS90k *int64        `json:"first_source_pts90k,omitempty"`
	Mappings          []SyncMapping `json:"mappings"`
	Parts             []PartTiming  `json:"parts,omitempty"`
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
	n := new(big.Int).Sub(source, big.NewInt(selected.VideoPTS90k))
	negative := n.Sign() < 0
	n.Abs(n)
	n.Mul(n, new(big.Int).SetUint64(uint64(s.Rate.Num)))
	divisor := new(big.Int).SetUint64(uint64(s.Rate.Den) * 90000)
	if divisor.Sign() == 0 {
		return 0, false, fmt.Errorf("invalid synchronization rate")
	}
	n.Add(n, new(big.Int).Rsh(new(big.Int).Set(divisor), 1))
	n.Quo(n, divisor)
	if negative {
		n.Neg(n)
	}
	n.Add(n, new(big.Int).SetUint64(selected.MetadataFrame))
	if n.Sign() < 0 {
		return 0, false, nil
	}
	if !n.IsUint64() {
		return 0, false, fmt.Errorf("metadata index overflow")
	}
	return n.Uint64(), true, nil
}
