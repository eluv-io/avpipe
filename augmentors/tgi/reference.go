package tgi

import (
	"encoding/json"
	"fmt"
	"github.com/eluv-io/avpipe/augmentors"
	"google.golang.org/protobuf/proto"
	"io"
	"strconv"
	"sync"
)

// Reference retains compressed MADS frames. Views have independent arrival
// cursors and can share a reference across xc jobs. Append is safe concurrently
// with queries; existing records remain immutable.
type Reference struct {
	mu      sync.RWMutex
	indexed bool
	program *Program
	spec    augmentors.TimeSpec
	last    uint64
	rate    augmentors.FrameRate
	records []*referenceRecord
	keys    map[string]*referenceRecord
	indices map[uint64]*referenceRecord
}

// FrameRate is the producer grid declared by every program record.
func (r *Reference) FrameRate() augmentors.FrameRate {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.rate
}
func (r *Reference) Len() int { r.mu.RLock(); defer r.mu.RUnlock(); return len(r.records) }

type referenceRecord struct {
	key     string
	index   uint64
	program *Program
	frame   *Frame
}

// ReadReference accepts one binary MADS stream, including concatenated parts.
// Once mode needs increasing frame identities; continuous mode can use opaque keys.
// NewReference creates an appendable compressed metadata reference. Call Append
// with complete PDUs from the generic MADS reader; no protocol decoding is in C.
func NewReference(indexed bool) *Reference {
	return &Reference{indexed: indexed, keys: map[string]*referenceRecord{}, indices: map[uint64]*referenceRecord{}}
}

func ReadReference(r io.Reader, indexed bool) (*Reference, error) {
	ref := NewReference(indexed)
	reader := augmentors.NewReader(r, 0)
	for {
		p, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if err = ref.Append(p); err != nil {
			return nil, err
		}
	}
	if ref.Len() == 0 {
		return nil, fmt.Errorf("MADS reference contains no frames")
	}
	return ref, nil
}

// Append validates and retains one program/frame PDU. Repeated programs from
// rotated parts are accepted. Masks are reconstructed only by exact lookup.
func (ref *Reference) Append(p augmentors.PDU) error {
	ref.mu.Lock()
	defer ref.mu.Unlock()
	switch p.Type {
	case augmentors.ProgramData:
		next := new(Program)
		if err := proto.Unmarshal(p.Payload, next); err != nil {
			return err
		}
		if err := NewWriter(io.Discard, 0).WriteProgram(0, next); err != nil {
			return err
		}
		rate := augmentors.FrameRate{Num: next.TimeRate.Num, Den: next.TimeRate.Den}
		if ref.program != nil && (ref.spec != p.TimeSpec || uint64(rate.Num)*uint64(ref.rate.Den) != uint64(ref.rate.Num)*uint64(rate.Den)) {
			return fmt.Errorf("MADS program rate or time spec changed")
		}
		if p.TimeSpec != augmentors.FrameNumber && p.TimeSpec != augmentors.FrameOffset {
			return fmt.Errorf("MADS reference requires frame_number or frame_offset")
		}
		ref.program = next
		ref.spec = p.TimeSpec
		ref.rate = rate
	case augmentors.FrameData:
		if ref.program == nil {
			return fmt.Errorf("MADS frame before program")
		}
		if p.TimeSpec != ref.spec {
			return fmt.Errorf("MADS frame time spec changed")
		}
		frame := new(Frame)
		if err := proto.Unmarshal(p.Payload, frame); err != nil {
			return err
		}
		if err := ValidateSyncDocument(frame.Document); err != nil {
			return err
		}
		index := p.Time
		if ref.spec == augmentors.FrameOffset {
			var err error
			index, err = ref.rate.Frame(p.Time)
			if err != nil {
				return err
			}
		}
		if ref.indexed && len(ref.records) > 0 && index <= ref.last {
			return fmt.Errorf("once synchronization requires increasing MADS frame indices: %d after %d", index, ref.last)
		}
		ref.last = index
		rec := &referenceRecord{key: "r" + strconv.Itoa(len(ref.records)), index: index, program: ref.program, frame: frame}
		ref.records = append(ref.records, rec)
		ref.keys[rec.key] = rec
		if ref.indexed {
			ref.indices[index] = rec
		}
	}
	return nil
}

// ValidateSyncDocument checks the producer fields needed by the TGI syncer.
func ValidateSyncDocument(document []byte) error {
	var identity struct {
		Timecode  string          `json:"timecode"`
		FrameHash json.RawMessage `json:"frameHash"`
	}
	if err := json.Unmarshal(document, &identity); err != nil {
		return fmt.Errorf("frame JSON: %w", err)
	}
	if identity.Timecode == "" || len(identity.FrameHash) == 0 || string(identity.FrameHash) == "null" {
		return fmt.Errorf("sync requires JSON timecode and frameHash")
	}
	return nil
}

type referenceSource struct {
	mu     sync.Mutex
	ref    *Reference
	next   int
	closed bool
}

func (r *Reference) Source() augmentors.ReferenceSource    { return &referenceSource{ref: r} }
func (s *referenceSource) FrameRate() augmentors.FrameRate { return s.ref.FrameRate() }
func (s *referenceSource) At(augmentors.Position) (*augmentors.Metadata, augmentors.Status, error) {
	return nil, augmentors.Absent, fmt.Errorf("reference source requires synchronization")
}
func (s *referenceSource) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}
func (s *referenceSource) Query(q augmentors.Request) (*augmentors.Metadata, augmentors.Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, augmentors.Absent, fmt.Errorf("reference source closed")
	}
	s.ref.mu.RLock()
	defer s.ref.mu.RUnlock()
	var rec *referenceRecord
	switch q.Operation {
	case augmentors.ResetDocuments:
		s.next = 0
		return nil, augmentors.Absent, nil
	case augmentors.NextDocument:
		if s.next < len(s.ref.records) {
			rec = s.ref.records[s.next]
			s.next++
		}
	case augmentors.DocumentByKey, augmentors.DocumentIdentityByKey:
		rec = s.ref.keys[q.Key]
	case augmentors.DocumentByFrame:
		rec = s.ref.indices[q.Frame]
	default:
		return nil, augmentors.Absent, fmt.Errorf("invalid metadata request")
	}
	if rec == nil {
		return nil, augmentors.Absent, nil
	}
	m := &augmentors.Metadata{Key: rec.key, Frame: rec.index, HasFrame: true, Document: rec.frame.Document}
	if q.Operation != augmentors.NextDocument && q.Operation != augmentors.DocumentIdentityByKey {
		mask, err := DecodeMask(rec.program, rec.frame)
		if err != nil {
			return nil, augmentors.Absent, err
		}
		m.Mask = mask
		m.Width = int(rec.program.ProcessingSize.Width)
		m.Height = int(rec.program.ProcessingSize.Height)
	}
	return m, augmentors.Available, nil
}
