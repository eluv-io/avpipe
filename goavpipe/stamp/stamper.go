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

	mu sync.Mutex
	// keys is what a reader of the stream has: a timer as of the last record of it, a cut (Full) included.
	// base is the same but for the cuts: a timer as of its last record that was applied, so that each cut
	// carries a running clock from there and the rounding of one cut is not in the next.
	keys    Keys
	base    Keys
	applied bool  // a record has been applied
	lastPts int64 // its pts, the last one's
	seq     int64
	last    *goavpipe.OverlayEvent // the last event appended
	events  int
}

// NewStamper makes a stamper that appends KindOverlay events to log, for records with pts in timescale (0 = the
// overlay's default), shown as bindings say. The kind is registered with the log at once.
func NewStamper(log *Log, timescale int64, bindings *Bindings) *Stamper {
	if timescale <= 0 {
		timescale = goavpipe.OverlayDefaultTimescale
	}
	log.kindMake(goavpipe.KindOverlay)
	return &Stamper{log: log, timescale: timescale, bindings: bindings, keys: Keys{}, base: Keys{}}
}

// Apply takes the stream's next record and reports whether it made an event. Records come in Pts order: one
// with a Pts below that of the last record applied, whether or not that one made an event, is an error. So is
// an event the log refuses. An error changes nothing: the record is not applied.
func (s *Stamper) Apply(rec KeyRecord) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.apply(rec, false)
}

// Full makes the full record of the keys as applied so far at pts (Keys.FullRecord), applies it, and returns
// it for the caller to store in the stream at this place. It is how a stream is cut where a reader may start,
// such as the start of a part: the record changes nothing that is shown, and the event it makes is the one a
// reader starting there makes. pts is at or after the last record applied: a pts below it is an error and
// changes nothing, as in Apply. A log that is sealed is cut before the seal reaches pts.
//
// A running clock is carried to pts in whole milliseconds (Timer.At), from the last record of it that was
// applied and not from an earlier cut. Read through the full record it is so at most a millisecond off the
// clock carried from its own record, however many cuts came before.
func (s *Stamper) Full(pts int64) (KeyRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.base.FullRecord(pts, s.timescale)
	if _, err := s.apply(rec, true); err != nil {
		return KeyRecord{}, err
	}
	return rec, nil
}

// apply is Apply; cut says the record is the stamper's own full record. Caller holds mu.
func (s *Stamper) apply(rec KeyRecord, cut bool) (bool, error) {
	if s.applied && rec.Pts < s.lastPts {
		return false, fmt.Errorf("stamp: key record at pts %d after one at %d", rec.Pts, s.lastPts)
	}
	// The record is applied to copies, which become the keys once the log has taken the event
	keys, base := s.keys.copy(), s.base
	rec.ApplyTo(keys)
	if !cut {
		base = s.base.copy()
		rec.ApplyTo(base)
	}
	slots := s.bindings.Slots(keys, rec.Pts, s.timescale)
	// What the keys showed is compared at the record's pts, where a running clock has moved on by itself
	made := s.last == nil || rec.Full || !sameSlots(s.bindings.Slots(s.keys, rec.Pts, s.timescale), slots)
	if made {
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
	}
	s.keys, s.base, s.applied, s.lastPts = keys, base, true, rec.Pts
	return made, nil
}

// SetSeq makes the next event's Seq n+1, for a log that already holds events of this kind up to Seq n.
func (s *Stamper) SetSeq(n int64) {
	s.mu.Lock()
	s.seq = n
	s.mu.Unlock()
}

// Keys returns a copy of the keys as the records applied so far leave them, a cut's full record included.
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
