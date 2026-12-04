package stamp

import (
	"fmt"
	"sync"

	"github.com/eluv-io/avpipe/goavpipe"
)

// Stamper binds a key stream to a layout: it takes the stream's records in order and appends an OverlayEvent to
// a Log whenever what the bindings show of the keys has changed. An event is the complete state of the bound
// slots at the record's pts, in the stream's timescale and on its timeline; a record that changes only keys no
// slot is bound to makes no event. The first record always makes one, so the log says what the overlay shows
// from the stream's start, and so does every full record: a reader that starts at it makes one there, and with
// an event of their own at the same pts both show a running clock from the same reading.
//
// The same records give the same events wherever they are bound: on the recorder as a feed makes them (ANC), or
// later from a stored stream. The stamper does not seal the log; its caller knows how far the records are final.
// Safe for concurrent use.
type Stamper struct {
	log       *Log
	timescale int64
	bindings  *Bindings

	mu     sync.Mutex
	keys   Keys
	seq    int64
	last   *goavpipe.OverlayEvent // the last event appended
	events int
}

// NewStamper makes a stamper that appends KindOverlay events to log, for records with pts in timescale (0 = the
// overlay's default), shown as bindings say. The kind is registered with the log at once.
func NewStamper(log *Log, timescale int64, bindings *Bindings) *Stamper {
	if timescale <= 0 {
		timescale = goavpipe.OverlayDefaultTimescale
	}
	log.kindMake(goavpipe.KindOverlay)
	return &Stamper{log: log, timescale: timescale, bindings: bindings, keys: Keys{}}
}

// Apply takes the stream's next record and reports whether it made an event. Records come in Pts order: one
// with a Pts below the last event's is an error and changes nothing.
func (s *Stamper) Apply(rec KeyRecord) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.apply(rec)
}

// Full makes the full record of the keys as applied so far at pts (Keys.FullRecord), applies it, and returns
// it for the caller to store in the stream at this place. It is how a stream is cut where a reader may start,
// such as the start of a part: the record changes nothing that is shown, and the event it makes is the one a
// reader starting there makes. A pts below the last event's is an error and changes nothing. A log that is
// sealed is cut before the seal passes pts.
func (s *Stamper) Full(pts int64) (KeyRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.keys.FullRecord(pts, s.timescale)
	if _, err := s.apply(rec); err != nil {
		return KeyRecord{}, err
	}
	return rec, nil
}

// apply is Apply. Caller holds mu.
func (s *Stamper) apply(rec KeyRecord) (bool, error) {
	if s.last != nil && rec.Pts < s.last.Pts {
		return false, fmt.Errorf("stamp: key record at pts %d after an event at %d", rec.Pts, s.last.Pts)
	}
	// What the keys showed is compared at the record's pts, where a running clock has moved on by itself
	var before map[string]goavpipe.SlotValue
	if s.last != nil {
		before = s.bindings.Slots(s.keys, rec.Pts, s.timescale)
	}
	rec.ApplyTo(s.keys)
	slots := s.bindings.Slots(s.keys, rec.Pts, s.timescale)
	if s.last != nil && !rec.Full && sameSlots(before, slots) {
		return false, nil
	}
	ev := goavpipe.OverlayEvent{
		TimedEvent: goavpipe.TimedEvent{Seq: s.seq + 1, Pts: rec.Pts, Kind: goavpipe.KindOverlay},
		Slots:      slots,
	}
	if err := s.log.Append(ev); err != nil {
		return false, err
	}
	s.seq++
	s.events++
	s.last = &ev
	return true, nil
}

// SetSeq makes the next event's Seq n+1, for a log that already holds events of this kind up to Seq n.
func (s *Stamper) SetSeq(n int64) {
	s.mu.Lock()
	s.seq = n
	s.mu.Unlock()
}

// Keys returns a copy of the keys as the records applied so far leave them.
func (s *Stamper) Keys() Keys {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys.copy()
}

// Last returns the last event appended, or nil.
func (s *Stamper) Last() *goavpipe.OverlayEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		return nil
	}
	ev := *s.last
	return &ev
}

// Events is the number of events appended.
func (s *Stamper) Events() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.events
}

// sameSlots compares two slot maps by value.
func sameSlots(a, b map[string]goavpipe.SlotValue) bool {
	if len(a) != len(b) {
		return false
	}
	for name, va := range a {
		if vb, ok := b[name]; !ok || !sameValue(va, vb) {
			return false
		}
	}
	return true
}

func sameValue(a, b goavpipe.SlotValue) bool {
	switch {
	case a.Hide != b.Hide:
		return false
	case (a.Text == nil) != (b.Text == nil), a.Text != nil && *a.Text != *b.Text:
		return false
	case (a.Image == nil) != (b.Image == nil), a.Image != nil && *a.Image != *b.Image:
		return false
	case (a.Clock == nil) != (b.Clock == nil), a.Clock != nil && *a.Clock != *b.Clock:
		return false
	}
	return true
}
