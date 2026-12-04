package stamp

import (
	"fmt"
	"io"

	"github.com/eluv-io/avpipe/goavpipe"
)

// KeyHeader describes a key stream: timed key/value records, as a feed or a producer made them, with nothing in
// them about a layout. A Stamper binds such a stream to a layout's slots.
type KeyHeader struct {
	// Timescale is the unit of every pts in the stream, in ticks per second. Required.
	Timescale int64
	// VideoStartPts is the pts, on the stream's own timeline and in Timescale, of the first video frame of the
	// media the stream belongs to: a reader subtracts it to place a record on the media's timeline. 0 when the
	// two timelines are the same.
	VideoStartPts int64
	// Kinds lists every key a record of the stream may set or unset, with its kind. A record that names another
	// key, or sets a value that does not fit the key's kind, is refused by a writer and by a reader.
	Kinds map[string]KeyKind
}

// KeyKinds is the header's Kinds. With DefaultBindings it makes a header a KeySet, so that NewBindings checks a
// layout against the stored stream it is to be drawn from.
func (h KeyHeader) KeyKinds() map[string]KeyKind { return h.Kinds }

// DefaultBindings is nil: a stored stream says nothing about slots. A slot without a binding of its own then
// shows the key of its name. See WithDefaults.
func (h KeyHeader) DefaultBindings() map[string]goavpipe.OverlayBinding { return nil }

// WithDefaults is the header's keys with defaults as the bindings of slots that have none, by slot name: those
// of the feed the stream was recorded from (Feed.DefaultBindings, VenueMapping.Bindings).
func (h KeyHeader) WithDefaults(defaults map[string]goavpipe.OverlayBinding) KeySet {
	return keySet{kinds: h.Kinds, defaults: defaults}
}

type keySet struct {
	kinds    map[string]KeyKind
	defaults map[string]goavpipe.OverlayBinding
}

func (k keySet) KeyKinds() map[string]KeyKind                        { return k.kinds }
func (k keySet) DefaultBindings() map[string]goavpipe.OverlayBinding { return k.defaults }

// KeyRecord is one change of a key stream: the keys set and the keys unset at Pts. A stream's records are in Pts
// order, and each is final: nothing later in the stream changes what applies before its Pts.
type KeyRecord struct {
	// Pts is when the change applies, in the stream's timescale, on the stream's timeline.
	Pts int64
	// Full marks a record whose Set holds every key that has a value at Pts. Every key not in Set is unset, so
	// the state at Pts needs no earlier record. A stream starts with a full record; a stream cut into parts has
	// one at the start of each part.
	Full bool
	// Set holds the keys given a value: a string, an int, a bool, or a Timer. A Timer is the clock's state at
	// the record's Pts; its own Pts is ignored by a writer and set to the record's by a reader.
	Set Keys
	// Unset lists the keys that lose their value. A key is never in both Set and Unset.
	Unset []string
}

// Empty reports whether the record changes nothing: it is not full and sets and unsets no key.
func (r KeyRecord) Empty() bool {
	return !r.Full && len(r.Set) == 0 && len(r.Unset) == 0
}

// ApplyTo changes k as the record says. A full record first removes every key of k. A Timer is stored with the
// record's Pts, so that a running clock is carried from there.
func (r KeyRecord) ApplyTo(k Keys) {
	if r.Full {
		for name := range k {
			delete(k, name)
		}
	}
	for name, v := range r.Set {
		if t, ok := v.(Timer); ok {
			t.Pts = r.Pts
			v = t
		}
		k[name] = v
	}
	for _, name := range r.Unset {
		delete(k, name)
	}
}

// FullRecord returns the keys as one full record at pts: every key that has a value, a timer as of pts
// (Timer.At), in timescale (0 = the overlay's default). The keys are those of a stream as applied up to pts
// (KeyRecord.ApplyTo, KeysAt, Stamper.Keys), and pts is at or after the stream's last record.
//
// It is the record a stream is cut with: a reader that starts at it has the keys a reader of the stream from
// its start has there, so what comes before it is not needed. A timer is carried in whole milliseconds, so a
// clock read through the full record can be up to a millisecond off the one carried from its earlier record.
// To keep it at that, the keys a stream is cut from hold a timer as of its own record, not as of an earlier
// full record: the rounding of one cut then is not in the next (Stamper.Full and ANCKeys.Full do so). A
// stream's readers agree with each other when all of them apply the full record, which is why it is written
// into the stream and not made by each reader for itself.
func (k Keys) FullRecord(pts, timescale int64) KeyRecord {
	if timescale <= 0 {
		timescale = goavpipe.OverlayDefaultTimescale
	}
	rec := KeyRecord{Pts: pts, Full: true, Set: make(Keys, len(k))}
	for name, v := range k {
		if t, ok := v.(Timer); ok {
			v = t.At(pts, timescale)
		}
		rec.Set[name] = v
	}
	return rec
}

// KeyWriter stores a key stream. The header is given when the writer is made.
type KeyWriter interface {
	// Write adds a record. Records are written in Pts order; a record with a Pts below the previous one's, or
	// one that does not fit the header's kinds, is an error and is not written.
	Write(rec KeyRecord) error
	// End says that the stream is final up to pts: no record with a Pts at or below it will follow. A stream
	// that is complete is ended once, after its last record; nothing is written after that.
	End(pts int64) error
}

// KeyReader reads a key stream from its start.
type KeyReader interface {
	// Header returns the stream's header.
	Header() KeyHeader
	// Next returns the next record, in Pts order, and io.EOF after the last one.
	Next() (KeyRecord, error)
}

// KeysAt returns the keys as they are at pts: every record of r with a Pts at or below pts, applied in order.
// It reads r up to the first record past pts, so r is of no further use.
func KeysAt(r KeyReader, pts int64) (Keys, error) {
	k := Keys{}
	for {
		rec, err := r.Next()
		if err == io.EOF || err == nil && rec.Pts > pts {
			return k, nil
		}
		if err != nil {
			return nil, err
		}
		rec.ApplyTo(k)
	}
}

// String is the kind's name in a stored key stream: string, number, bool or timer.
func (k KeyKind) String() string {
	switch k {
	case KeyString:
		return "string"
	case KeyNumber:
		return "number"
	case KeyBool:
		return "bool"
	case KeyTimer:
		return "timer"
	}
	return fmt.Sprintf("kind(%d)", int(k))
}

// ParseKeyKind is the kind a name stands for, as String gives it.
func ParseKeyKind(name string) (KeyKind, error) {
	for _, k := range []KeyKind{KeyString, KeyNumber, KeyBool, KeyTimer} {
		if k.String() == name {
			return k, nil
		}
	}
	return 0, fmt.Errorf("stamp: unknown key kind %q", name)
}

// checkKeyValue reports whether v is a value of the kind.
func checkKeyValue(kind KeyKind, v any) bool {
	switch v.(type) {
	case string:
		return kind == KeyString
	case int, int64:
		return kind == KeyNumber
	case bool:
		return kind == KeyBool
	case Timer:
		return kind == KeyTimer
	}
	return false
}
