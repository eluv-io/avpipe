package stamp

import (
	"github.com/eluv-io/avpipe/broadcastproto/anc"
	"github.com/eluv-io/avpipe/goavpipe"
)

// Keys is a stream's overlay state: the values a feed has published, by key. A value is a string, an int, a bool
// or a Timer. An absent key is unset: the feed has not sent it, or sent it empty.
type Keys map[string]any

// Timer is a clock key: the clock's state as of Pts, in the stamper's timescale. A snapshot made later carries a
// running timer forward from Pts.
type Timer struct {
	goavpipe.ClockState
	Pts int64
}

// At returns the timer as of pts: a running clock is carried forward from the timer's own Pts by the time between
// the two, in whole milliseconds rounded down, and a countdown stops at 0; a stopped clock keeps its reading. The
// result's Pts is pts. timescale is the unit of both pts (0 = the overlay's default). A clock is never carried
// backwards: a pts before the timer's own gives the timer's reading at pts.
func (t Timer) At(pts, timescale int64) Timer {
	if timescale <= 0 {
		timescale = goavpipe.OverlayDefaultTimescale
	}
	var ms int64
	if d := pts - t.Pts; d > 0 {
		// whole seconds and the rest apart: d*1000 overflows on a long span in a fine timescale
		ms = d/timescale*1000 + d%timescale*1000/timescale
	}
	return Timer{ClockState: carryClock(t.ClockState, ms), Pts: pts}
}

// setTimer publishes a clock. An unchanged state keeps its Pts: a running clock is carried from the sample that
// first showed it, not from a repeat of that sample.
func (k Keys) setTimer(name string, c goavpipe.ClockState, pts int64) {
	if cur, ok := k[name].(Timer); ok && cur.ClockState == c {
		return
	}
	k[name] = Timer{ClockState: c, Pts: pts}
}

// copy returns a copy of the keys. The values are not shared: each is a plain value.
func (k Keys) copy() Keys {
	out := make(Keys, len(k))
	for name, v := range k {
		out[name] = v
	}
	return out
}

// KeyKind is the type of a key's value.
type KeyKind int

const (
	KeyString KeyKind = iota + 1
	KeyNumber
	KeyBool
	KeyTimer
)

// KeySet is the keys a layout's bindings are checked against: those a feed can publish, or those a stored key
// stream holds (KeyHeader).
type KeySet interface {
	// KeyKinds lists every key with its kind. Bindings are checked against it, so a binding that names a key
	// the set does not have is refused when the bindings are made. The map is not modified.
	KeyKinds() map[string]KeyKind
	// DefaultBindings gives the binding of a slot that has none, by slot name. It covers what a slot of that name
	// has always shown and what no single key holds, such as a score made of two numbers. May be nil.
	DefaultBindings() map[string]goavpipe.OverlayBinding
}

// Feed decodes one in-band data format into keys. ANCKeys hands it the ancillary packets of every PES and makes
// a key record of what changed whenever the feed says so. A feed is used by one ANCKeys, or one ANC.
type Feed interface {
	KeySet
	// Decode takes the ancillary packets of the PES at srcPts, in the source's time base. For every change it
	// sets or deletes keys in c.Keys and calls c.Emit with the pts the change is at. It returns the number of
	// messages it decoded, how many of them were damaged, and an error when the packets did not parse; decoding
	// goes on with the next PES either way. Called from one goroutine.
	Decode(pkts []anc.Packet, srcPts int64, c *FeedContext) (messages, damaged int, err error)
}

// FeedContext is what ANCKeys hands a Feed for one PES.
type FeedContext struct {
	Keys      Keys
	Timescale int64                    // of the pts given to Emit and kept in a Timer
	Pts       func(srcPts int64) int64 // a pts of the source in Timescale
	Emit      func(pts int64)          // record what changed in the keys, as of pts
}
