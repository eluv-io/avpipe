package stamp

import (
	"fmt"
	"sync"

	"github.com/eluv-io/avpipe/goavpipe"
)

// ANC turns the ST 2038 packets a transcode reports through AV_IN_STAT_DATA_ANC into overlay events in a Log. It
// is an ANCKeys and a Stamper in one: the feed's key records are bound to the layout as they are made. Every
// change of what the bindings show of the keys becomes an OverlayEvent snapshot at the pts of the frame that
// completed the change, in the overlay's timescale; a key no slot is bound to makes no event. After each packet
// the log is sealed at that frame, so a job asking for a later frame waits until its ancillary data has been
// seen. Feed is called from one goroutine, the stat's; the other methods may be called from any.
//
// With a key writer set, the records are stored as well. A Stamper given the stored stream and the same bindings
// makes the same events.
type ANC struct {
	log      *Log
	bindings *Bindings
	keys     *ANCKeys
	stamper  *Stamper

	mu     sync.Mutex
	writer KeyWriter
	failed int // records that could not be stored or stamped
	Stats  ANCStats
}

// NewANC makes a stamper writing KindOverlay events of timescale into log: what feed decodes, as bindings show it.
func NewANC(log *Log, timescale int64, feed Feed, bindings *Bindings) *ANC {
	a := &ANC{log: log, bindings: bindings, stamper: NewStamper(log, timescale, bindings)}
	a.keys = NewANCKeys(timescale, feed, a.record)
	return a
}

// kindMake registers a kind so Kinds() lists it before the first event.
func (l *Log) kindMake(kind string) {
	l.mu.Lock()
	l.kind(kind)
	l.mu.Unlock()
}

// SetKeyWriter stores every key record made from here on in w, before it is stamped. A record that cannot be
// written is counted in Stats.Errors and still stamped. Set it before the first packet, so that the stream starts
// with its full record; nil stops storing. The caller ends w.
func (a *ANC) SetKeyWriter(w KeyWriter) {
	a.mu.Lock()
	a.writer = w
	a.mu.Unlock()
}

// KeyHeader is the header of the key stream the records make. See ANCKeys.Header.
func (a *ANC) KeyHeader(videoStartPts int64) KeyHeader { return a.keys.Header(videoStartPts) }

// record takes a key record from the feed. Caller holds mu.
func (a *ANC) record(rec KeyRecord) {
	if a.writer != nil {
		if err := a.writer.Write(rec); err != nil {
			a.failed++
		}
	}
	if _, err := a.stamper.Apply(rec); err != nil {
		a.failed++
	}
}

// Full cuts the key stream at pts: the full record of the keys as recorded so far (Keys.FullRecord) is stored
// with the key writer and stamped like any record, and returned. A reader of the stored stream may start at it.
// pts is in the stamper's timescale, at or after the last record's and before the next packet's: call it before
// feeding the packet that passes pts, and before sealing the log past it. A pts below the last event's is an
// error and changes nothing; a record that cannot be written is counted in Stats.Errors and still stamped.
func (a *ANC) Full(pts int64) (KeyRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if last := a.stamper.Last(); last != nil && pts < last.Pts {
		return KeyRecord{}, fmt.Errorf("stamp: full record at pts %d after an event at %d", pts, last.Pts)
	}
	rec := a.stamper.Keys().FullRecord(pts, a.stamper.timescale)
	a.record(rec)
	a.Stats.Events = a.stamper.Events()
	return rec, nil
}

// Feed takes one ancillary packet. Parse errors are counted, not returned: the feed goes on with the next packet.
func (a *ANC) Feed(p *goavpipe.AncPacket) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.keys.ToleranceMs = a.bindings.ToleranceMs
	pts, ok := a.keys.Feed(p)
	a.Stats = a.keys.Stats
	a.Stats.Events = a.stamper.Events()
	a.Stats.Errors += a.failed
	if ok {
		a.log.Seal(goavpipe.KindOverlay, pts)
	}
}

// SetSeq makes the next event's Seq n+1, for a log that already holds events of this kind up to Seq n.
func (a *ANC) SetSeq(n int64) { a.stamper.SetSeq(n) }

// Keys returns a copy of the keys as last published.
func (a *ANC) Keys() Keys { return a.keys.Keys() }

// Last returns the last event appended, or nil.
func (a *ANC) Last() *goavpipe.OverlayEvent { return a.stamper.Last() }
