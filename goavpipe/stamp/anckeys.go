package stamp

import (
	"fmt"
	"sort"
	"sync"

	"github.com/eluv-io/avpipe/broadcastproto/anc"
	"github.com/eluv-io/avpipe/goavpipe"
)

// ANCKeys turns the ST 2038 packets a transcode reports through AV_IN_STAT_DATA_ANC, or a scan of a file gives
// (avpipe.ScanANC), into the records of a key stream. Each packet's ancillary data is parsed and handed to the
// feed, which publishes what it decodes as keys. Every change of the keys becomes a KeyRecord at the pts of the
// frame that completed it, in the stream's timescale and on the source's timeline, handed to the function the
// ANCKeys was made with.
//
// The first record is full. A later one holds the keys that changed since the record before it:
//
//   - A key whose value is as it was is left out, and a record that would change nothing is not made.
//   - A timer is in a record with its state at the record's pts. A running timer that is within ToleranceMs of
//     what the last record of it predicts for that pts is left out: a clock is recorded when it starts, stops or
//     drifts, not with every sample of it.
//
// Full cuts the stream with a full record anywhere a reader may start.
//
// Feed is called from one goroutine, the stat's; the other methods may be called from any.
type ANCKeys struct {
	// ToleranceMs is how far a running timer's sample may be from what its last record predicts without making
	// a new record. 0 = 50. Set it before the first packet.
	ToleranceMs int64

	timescale int64
	feed      Feed
	out       func(rec KeyRecord)

	mu      sync.Mutex
	keys    Keys  // as the feed last published them
	stored  Keys  // as the feed's records made so far leave them; a cut's full record changes nothing in them
	started bool  // a record has been made
	lastPts int64 // its pts, the last one's
	Stats   ANCStats
}

// ANCStats counts what went through.
type ANCStats struct {
	Packets  int // ancillary PES packets fed
	Dropped  int // packets the stat path dropped before delivery (AncPacket.Dropped)
	Messages int // messages the feed decoded
	BadCRC   int // of them, damaged ones, which are left out
	Records  int // key records made
	Events   int // overlay events appended; an ANCKeys leaves it 0
	Errors   int // packets whose ancillary data or feed did not parse, and records that could not be stored or stamped
}

// NewANCKeys makes the key stream of what feed decodes, with pts in timescale (0 = the overlay's default). out
// is called with each record, in pts order, on the goroutine that calls Feed or Full and before that call
// returns.
func NewANCKeys(timescale int64, feed Feed, out func(rec KeyRecord)) *ANCKeys {
	if timescale <= 0 {
		timescale = goavpipe.OverlayDefaultTimescale
	}
	return &ANCKeys{timescale: timescale, feed: feed, out: out, keys: Keys{}, stored: Keys{}}
}

// Header is the header of the stream the records make: the timescale, the feed's keys with their kinds, and
// videoStartPts, the pts of the media's first video frame on the source's timeline, in the stream's timescale.
func (a *ANCKeys) Header(videoStartPts int64) KeyHeader {
	h := KeyHeader{Timescale: a.timescale, VideoStartPts: videoStartPts, Kinds: map[string]KeyKind{}}
	for name, kind := range a.feed.KeyKinds() {
		h.Kinds[name] = kind
	}
	return h
}

// ts converts a pts in the packet's time base to the stream's timescale, rounded down as the compositor rounds
// the frame pts, so a message completed on a frame applies on that frame.
func (a *ANCKeys) ts(p *goavpipe.AncPacket, pts int64) int64 {
	num, den := int64(p.TimeBaseNum), int64(p.TimeBaseDen)
	if num <= 0 || den <= 0 {
		num, den = 1, 90000
	}
	return pts * num * a.timescale / den
}

// Feed takes one ancillary packet and returns its pts in the stream's timescale: every record of the stream up
// to it has been made. ok is false for a packet without a pts, which is counted and left out. Parse errors are
// counted, not returned: the feed goes on with the next packet.
func (a *ANCKeys) Feed(p *goavpipe.AncPacket) (pts int64, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Stats.Packets++
	a.Stats.Dropped += p.Dropped
	if p.Pts < 0 {
		return 0, false // no pts, no frame to attach anything to
	}
	pkts, err := anc.ParsePES(p.Payload)
	if err != nil {
		a.Stats.Errors++
	}
	messages, damaged, err := a.feed.Decode(pkts, p.Pts, &FeedContext{
		Keys:      a.keys,
		Timescale: a.timescale,
		Pts:       func(srcPts int64) int64 { return a.ts(p, srcPts) },
		Emit:      a.emit,
	})
	a.Stats.Messages += messages
	a.Stats.BadCRC += damaged
	if err != nil {
		a.Stats.Errors++
	}
	return a.ts(p, p.Pts), true
}

// emit makes the record of what changed in the keys up to pts, if anything did. Caller holds mu.
func (a *ANCKeys) emit(pts int64) {
	rec := KeyRecord{Pts: pts, Full: !a.started, Set: Keys{}}
	for name, v := range a.keys {
		was, had := a.stored[name]
		if t, ok := v.(Timer); ok {
			// A timer is recorded as of the record's pts, whenever the feed sampled it
			now := t.At(pts, a.timescale)
			if st, ok := was.(Timer); ok && a.predicted(st, now) {
				continue
			}
			v = now
		} else if had && was == v {
			continue
		}
		rec.Set[name] = v
		a.stored[name] = v
	}
	for name := range a.stored {
		if _, ok := a.keys[name]; !ok {
			rec.Unset = append(rec.Unset, name)
			delete(a.stored, name)
		}
	}
	if rec.Empty() {
		return
	}
	sort.Strings(rec.Unset)
	// A feed that emits out of order does not take the stream's last pts back with it
	if !a.started || pts > a.lastPts {
		a.lastPts = pts
	}
	a.started = true
	a.Stats.Records++
	if a.out != nil {
		a.out(rec)
	}
}

// Full cuts the stream at pts: it makes the full record of the keys as recorded so far (Keys.FullRecord),
// hands it to out like any record, counts it in Stats.Records, and returns it. A reader of the stream may start
// at it. pts is in the stream's timescale, at or after the last record's and before the next packet's: call it
// before feeding the packet that passes pts. A pts below the last record's is an error, and no record is made.
// Before the first packet the record holds no key, and the feed's first record is then not full.
//
// A running clock is carried to pts in whole milliseconds (Timer.At), from the last record the feed's samples
// made of it and not from an earlier cut: read through the full record it is at most a millisecond off the
// clock carried from that record, however many cuts came before. The feed's later samples are still compared
// with that record, so what a reader shows is within a millisecond of what ToleranceMs is checked against.
func (a *ANCKeys) Full(pts int64) (KeyRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.started && pts < a.lastPts {
		return KeyRecord{}, fmt.Errorf("stamp: full record at pts %d after a record at %d", pts, a.lastPts)
	}
	// stored is left as it is: the next cut carries a timer from its record again, not from this one
	rec := a.stored.FullRecord(pts, a.timescale)
	a.started, a.lastPts = true, pts
	a.Stats.Records++
	if a.out != nil {
		a.out(rec)
	}
	return rec, nil
}

// predicted reports whether the timer as recorded already says what now does: the same state once carried to
// now's pts, or both running the same way and within the tolerance.
func (a *ANCKeys) predicted(recorded, now Timer) bool {
	tolerance := a.ToleranceMs
	if tolerance == 0 {
		tolerance = 50
	}
	p := recorded.At(now.Pts, a.timescale).ClockState
	return p == now.ClockState ||
		p.Running && now.Running && p.Up == now.Up && abs64(p.Ms-now.Ms) <= tolerance
}

// Keys returns a copy of the keys as the feed last published them.
func (a *ANCKeys) Keys() Keys {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.keys.copy()
}

// carryClock is c advanced by elapsed ms when running; a countdown stops at 0.
func carryClock(c goavpipe.ClockState, elapsedMs int64) goavpipe.ClockState {
	if !c.Running {
		return c
	}
	if c.Up {
		c.Ms += elapsedMs
	} else if c.Ms -= elapsedMs; c.Ms < 0 {
		c.Ms = 0
	}
	return c
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}
