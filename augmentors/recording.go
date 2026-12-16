package augmentors

import (
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"sync"

	"github.com/Eyevinn/mp4ff/mp4"
)

// RescalePTS rounds a signed timestamp without floating point or overflow.
func RescalePTS(pts, num, den int64) (int64, error) {
	if num <= 0 || den <= 0 {
		return 0, fmt.Errorf("invalid timestamp timebase")
	}
	n := big.NewInt(pts)
	negative := n.Sign() < 0
	n.Abs(n)
	n.Mul(n, big.NewInt(num))
	n.Add(n, big.NewInt(den/2))
	n.Quo(n, big.NewInt(den))
	if negative {
		n.Neg(n)
	}
	if !n.IsInt64() {
		return 0, fmt.Errorf("timestamp overflow")
	}
	return n.Int64(), nil
}

// FirstFMP4PTS reads actual presentation timestamps in a self-contained video
// part, including composition offsets. This avoids assuming every part starts 0.
func FirstFMP4PTS(r io.ReadSeeker) (int64, error) {
	file, err := mp4.DecodeFile(r, mp4.WithDecodeMode(mp4.DecModeLazyMdat))
	if err != nil {
		return 0, err
	}
	if file.Moov == nil || file.Moov.Mvex == nil {
		return 0, fmt.Errorf("part must be self-contained fragmented MP4")
	}
	for _, track := range file.Moov.Traks {
		if track.Mdia.Hdlr.HandlerType != "vide" {
			continue
		}
		trex, ok := file.Moov.Mvex.GetTrex(track.Tkhd.TrackID)
		if !ok {
			return 0, fmt.Errorf("video trex missing")
		}
		var first int64
		found := false
		for _, segment := range file.Segments {
			for _, fragment := range segment.Fragments {
				for _, traf := range fragment.Moof.Trafs {
					if traf.Tfhd.TrackID != track.Tkhd.TrackID {
						continue
					}
					if traf.Tfdt == nil {
						return 0, fmt.Errorf("video fragment has no decode-time anchor")
					}
					decode := new(big.Int).SetUint64(traf.Tfdt.BaseMediaDecodeTime())
					for _, trun := range traf.Truns {
						trun.AddSampleDefaultValues(traf.Tfhd, trex)
						for _, sample := range trun.Samples {
							pts := new(big.Int).Add(decode, big.NewInt(int64(sample.CompositionTimeOffset)))
							if !pts.IsInt64() {
								return 0, fmt.Errorf("part PTS overflow")
							}
							if !found || pts.Int64() < first {
								first = pts.Int64()
								found = true
							}
							decode.Add(decode, new(big.Int).SetUint64(uint64(sample.Dur)))
						}
					}
				}
			}
		}
		if !found {
			return 0, fmt.Errorf("no video samples in part")
		}
		return RescalePTS(first, 90000, int64(track.Mdia.Mdhd.Timescale))
	}
	return 0, fmt.Errorf("part has no video track")
}

// SyncRecorder is the file-backed adapter used by elvxc. The xc API itself only
// reports OnSync snapshots; Fabric can publish those in its edge write token.
type SyncRecorder struct {
	mu          sync.Mutex
	path        string
	info        SyncInfo
	firstOutput *int64
	parts       []recordedPart
}
type recordedPart struct {
	name          string
	output, local int64
}

func NewSyncRecorder(path string) *SyncRecorder { return &SyncRecorder{path: path} }
func (r *SyncRecorder) OnSync(info SyncInfo) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if info.Epoch != 0 {
		return fmt.Errorf("source timeline reset: start a new ingest job and timeline_id")
	}
	r.info = info.Clone()
	return r.save()
}
func (r *SyncRecorder) OutputPTS(pts int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.firstOutput == nil || pts < *r.firstOutput {
		p := pts
		r.firstOutput = &p
	}
}
func (r *SyncRecorder) Part(name string, outputPTS90k, localPTS90k int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.parts = append(r.parts, recordedPart{name, outputPTS90k, localPTS90k})
	return r.save()
}
func (r *SyncRecorder) save() error {
	if r.info.Version == 0 {
		return nil
	}
	snapshot := r.info.Clone()
	if snapshot.FirstSourcePTS90k != nil && r.firstOutput != nil {
		for _, p := range r.parts {
			n := big.NewInt(p.output)
			n.Sub(n, big.NewInt(*r.firstOutput))
			n.Add(n, big.NewInt(*snapshot.FirstSourcePTS90k))
			if !n.IsInt64() {
				return fmt.Errorf("part source PTS overflow")
			}
			snapshot.Parts = append(snapshot.Parts, PartTiming{Name: p.name, SourcePTS90k: n.Int64(), LocalPTS90k: p.local, Epoch: snapshot.Epoch})
		}
	}
	return WriteSyncInfo(r.path, snapshot)
}

// WriteSyncInfo atomically replaces a snapshot, leaving the previous mapping
// readable if encoding or writing the new snapshot fails.
func WriteSyncInfo(path string, info SyncInfo) error {
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.CreateTemp(filepath.Dir(path), ".sync-*.json")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(temp, path)
}
