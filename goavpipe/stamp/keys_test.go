package stamp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/eluv-io/avpipe/broadcastproto/anc"
	"github.com/eluv-io/avpipe/goavpipe"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func keyTestHeader() KeyHeader {
	return KeyHeader{Timescale: 90000, VideoStartPts: 900000, Kinds: map[string]KeyKind{
		"home": KeyString, "score_home": KeyNumber, "horn": KeyBool, "clock": KeyTimer}}
}

func readKeyRecords(t *testing.T, r KeyReader) []KeyRecord {
	t.Helper()
	var recs []KeyRecord
	for {
		rec, err := r.Next()
		if err == io.EOF {
			return recs
		}
		require.NoError(t, err)
		recs = append(recs, rec)
	}
}

func TestKeyLines(t *testing.T) {
	held := goavpipe.ClockState{Ms: 720000}
	running := goavpipe.ClockState{Ms: 720000, Running: true}
	recs := []KeyRecord{
		{Pts: 900000, Full: true, Set: Keys{"home": "HOME", "score_home": 0, "clock": Timer{ClockState: held, Pts: 900000}}},
		{Pts: 1083600, Set: Keys{"clock": Timer{ClockState: running, Pts: 1083600}, "horn": true}},
		{Pts: 2700000, Set: Keys{"score_home": 2}, Unset: []string{"home", "horn"}},
	}
	buf := &bytes.Buffer{}
	w, err := NewKeyLineWriter(buf, keyTestHeader())
	require.NoError(t, err)
	for _, rec := range recs {
		require.NoError(t, w.Write(rec))
	}
	require.NoError(t, w.End(97200000))

	// The text is the format other tools read
	assert.Equal(t, strings.Join([]string{
		`{"keys_format":1,"timescale":90000,"video_start_pts":900000,"kinds":{"clock":"timer","home":"string","horn":"bool","score_home":"number"}}`,
		`{"pts":900000,"full":true,"keys":{"clock":{"ms":720000,"running":false},"home":"HOME","score_home":0}}`,
		`{"pts":1083600,"keys":{"clock":{"ms":720000,"running":true},"horn":true}}`,
		`{"pts":2700000,"keys":{"home":null,"horn":null,"score_home":2}}`,
		`{"end":97200000}`, ""}, "\n"), buf.String())

	text := buf.String()
	r, err := NewKeyLineReader(strings.NewReader(text))
	require.NoError(t, err)
	assert.Equal(t, keyTestHeader(), r.Header())
	_, ok := r.End()
	assert.False(t, ok, "the end is known once the stream has been read")
	assert.Equal(t, recs, readKeyRecords(t, r))
	end, ok := r.End()
	assert.True(t, ok)
	assert.Equal(t, int64(97200000), end)

	// A stream that is still being written has no end line, and blank lines do not count
	open := strings.Replace(strings.TrimSuffix(text, "{\"end\":97200000}\n"), "\n", "\n\n", 1)
	r, err = NewKeyLineReader(strings.NewReader(open))
	require.NoError(t, err)
	assert.Equal(t, recs, readKeyRecords(t, r))
	_, ok = r.End()
	assert.False(t, ok)

	// The state at a pts: every record up to it, a timer carried from its record
	at := func(pts int64) Keys {
		r, err := NewKeyLineReader(strings.NewReader(text))
		require.NoError(t, err)
		k, err := KeysAt(r, pts)
		require.NoError(t, err)
		return k
	}
	assert.Empty(t, at(899999))
	assert.Equal(t, Keys{"home": "HOME", "score_home": 0, "clock": Timer{ClockState: held, Pts: 900000}}, at(900000))
	assert.Equal(t, Keys{"score_home": 2, "clock": Timer{ClockState: running, Pts: 1083600}}, at(5000000))
}

func TestKeyLinesRefused(t *testing.T) {
	_, err := NewKeyLineWriter(io.Discard, KeyHeader{})
	assert.ErrorContains(t, err, "timescale")

	for _, tc := range []struct {
		name string
		recs []KeyRecord
		want string
	}{
		{"a key the header does not have", []KeyRecord{{Set: Keys{"away": "AWAY"}}}, `"away" is not in the stream's header`},
		{"an unset key the header does not have", []KeyRecord{{Unset: []string{"away"}}}, `"away" is not in the stream's header`},
		{"a value of another kind", []KeyRecord{{Set: Keys{"score_home": "2"}}}, `"score_home": string is not a number`},
		{"a clock state that is not a timer", []KeyRecord{{Set: Keys{"clock": goavpipe.ClockState{}}}}, "is not a timer"},
		{"set and unset", []KeyRecord{{Set: Keys{"home": "A"}, Unset: []string{"home"}}}, "set and unset"},
		{"pts going back", []KeyRecord{{Pts: 10, Full: true}, {Pts: 9, Full: true}}, "pts 9 after one at 10"},
	} {
		t.Run("write "+tc.name, func(t *testing.T) {
			buf := &bytes.Buffer{}
			w, err := NewKeyLineWriter(buf, keyTestHeader())
			require.NoError(t, err)
			for _, rec := range tc.recs {
				err = w.Write(rec)
			}
			assert.ErrorContains(t, err, tc.want)
			assert.Equal(t, len(tc.recs), strings.Count(buf.String(), "\n"), "the refused record is not written")
		})
	}
	w, err := NewKeyLineWriter(io.Discard, keyTestHeader())
	require.NoError(t, err)
	require.NoError(t, w.Write(KeyRecord{Pts: 10, Full: true}))
	assert.ErrorContains(t, w.End(9), "before its last record")
	require.NoError(t, w.End(10))
	assert.ErrorContains(t, w.Write(KeyRecord{Pts: 11}), "after the stream's end")
	assert.ErrorContains(t, w.End(12), "ended twice")

	header := `{"keys_format":1,"timescale":90000,"kinds":{"home":"string","score_home":"number","clock":"timer"}}` + "\n"
	for _, tc := range []struct {
		name, text, want string
	}{
		{"nothing", "", "without a header"},
		{"another format", `{"keys_format":2,"timescale":90000}`, "keys_format 2"},
		{"no timescale", `{"keys_format":1}`, "without a timescale"},
		{"an unknown kind", `{"keys_format":1,"timescale":1000,"kinds":{"a":"float"}}`, `unknown key kind "float"`},
	} {
		t.Run("read header "+tc.name, func(t *testing.T) {
			_, err := NewKeyLineReader(strings.NewReader(tc.text))
			assert.ErrorContains(t, err, tc.want)
		})
	}
	for _, tc := range []struct {
		name, line, want string
	}{
		{"not JSON", `{"pts":`, "line 3"},
		{"no pts", `{"keys":{"home":"A"}}`, "line 3: a record without pts"},
		{"a key the header does not have", `{"pts":20,"keys":{"away":"A"}}`, `key "away" is not in the header`},
		{"a value of another kind", `{"pts":20,"keys":{"home":3}}`, `key "home": not a string: 3`},
		{"a number with a fraction", `{"pts":20,"keys":{"score_home":1.5}}`, "not a number"},
		{"a timer with a field it does not have", `{"pts":20,"keys":{"clock":{"ms":1,"pts":4}}}`, "not a timer"},
		{"pts going back", `{"pts":9,"keys":{}}`, "pts 9 after 10"},
	} {
		t.Run("read "+tc.name, func(t *testing.T) {
			r, err := NewKeyLineReader(strings.NewReader(header + `{"pts":10,"full":true,"keys":{}}` + "\n" + tc.line + "\n"))
			require.NoError(t, err)
			_, err = r.Next()
			require.NoError(t, err)
			_, err = r.Next()
			assert.ErrorContains(t, err, tc.want)
			_, again := r.Next()
			assert.Equal(t, err, again, "a stream that failed stays failed")
		})
	}
}

// venueGame feeds a short game to f: teams, a period, both clocks, scores, the game clock running for five
// seconds with a score change in between, and its stop.
func venueGame(f *feeder) {
	seq := 100
	next := func(id string, fields ...string) []byte { seq++; return venueMessage(seq, id, fields...) }
	f.frame(ancFrame())
	f.frame(ancFrame(next("17", "Home", "Visitor", "HOM", "VIS")...))
	f.frame(ancFrame(next("4", "3", "1", "1st")...))
	f.frame(ancFrame(next("30", "12:00", "", "", "0", "0", "1")...))
	f.frame(ancFrame(next("31", "24", "0", "0", "0")...))
	f.frame(ancFrame(next("1", "2", "0")...))
	f.frame(ancFrame(next("30", "12:00", "", "", "0", "0", "0")...))
	for i := 1; i <= 5; i++ {
		for k := 0; k < 59; k++ {
			f.frame(ancFrame())
		}
		f.frame(ancFrame(next("30", fmt.Sprintf("11:%02d", 60-i), "", "", "0", "0", "0")...))
		if i == 3 {
			f.frame(ancFrame(next("1", "4", "0")...))
		}
	}
	f.frame(ancFrame(next("30", "11:55", "", "", "0", "0", "1")...))
	f.frame(ancFrame(next("1", "4", "3")...))
}

// A key stream stored while the recorder stamps gives the same events when it is bound later, and another
// layout's events when it is bound to another layout.
func TestStoredKeysStamp(t *testing.T) {
	buf := &bytes.Buffer{}
	liveLog := NewLog()
	live, _ := venueStamper(t, liveLog, nil, nil)
	w, err := NewKeyLineWriter(buf, live.KeyHeader(1800000000*1000/90000))
	require.NoError(t, err)
	live.SetKeyWriter(w)
	f := &feeder{a: live, pts: 1800000000}
	venueGame(f)
	require.NoError(t, w.End(liveLog.Events(goavpipe.KindOverlay)[0].Timing().Pts+60000))
	liveEvents := liveLog.Events(goavpipe.KindOverlay)
	require.Len(t, liveEvents, 9)
	assert.Zero(t, live.Stats.Errors)
	assert.Equal(t, 9, live.Stats.Events)

	stamped := func(named map[string]goavpipe.OverlayBinding) []goavpipe.Timed {
		r, err := NewKeyLineReader(bytes.NewReader(buf.Bytes()))
		require.NoError(t, err)
		assert.Equal(t, int64(1000), r.Header().Timescale)
		assert.Equal(t, KeyTimer, r.Header().Kinds["clock"])
		b, err := NewBindings(NewVenueFeed(), nil, named)
		require.NoError(t, err)
		log := NewLog()
		s := NewStamper(log, r.Header().Timescale, b)
		for _, rec := range readKeyRecords(t, r) {
			_, err := s.Apply(rec)
			require.NoError(t, err)
		}
		return log.Events(goavpipe.KindOverlay)
	}
	assert.Equal(t, liveEvents, stamped(nil))

	// A layout that shows the score and the game clock only: the stream is the same, the events are that
	// layout's, as a recorder stamping with it makes them
	scoreOnly := map[string]goavpipe.OverlayBinding{"score": {Text: "{score_home}:{score_away}"}, "clock": {Timer: "clock"}}
	otherLog := NewLog()
	other, _ := venueStamper(t, otherLog, nil, scoreOnly)
	venueGame(&feeder{a: other, pts: 1800000000})
	otherEvents := otherLog.Events(goavpipe.KindOverlay)
	assert.Less(t, len(otherEvents), len(liveEvents))
	assert.Equal(t, otherEvents, stamped(scoreOnly))
}

func TestANCKeysRecords(t *testing.T) {
	var recs []KeyRecord
	keys := NewANCKeys(1000, NewVenueFeed(), func(rec KeyRecord) { recs = append(recs, rec) })
	n := 0
	frame := func(payload []byte) int64 {
		pts := int64(1800000000) + int64(n)*1001*90/60
		n++
		got, ok := keys.Feed(&goavpipe.AncPacket{Pts: pts, TimeBaseNum: 1, TimeBaseDen: 90000, Payload: payload})
		require.True(t, ok)
		assert.Equal(t, pts*1000/90000, got)
		return got
	}
	seq := 100
	next := func(id string, fields ...string) []byte { seq++; return venueMessage(seq, id, fields...) }

	_, ok := keys.Feed(&goavpipe.AncPacket{Pts: -1})
	assert.False(t, ok, "a packet without a pts")
	frame(ancFrame())
	assert.Empty(t, recs, "nothing decoded, nothing recorded")

	// The first record is full; the next ones hold what changed
	p := frame(ancFrame(next("17", "Home", "Visitor", "HOM", "VIS")...))
	require.Len(t, recs, 1)
	assert.True(t, recs[0].Full)
	assert.Equal(t, p, recs[0].Pts)
	assert.Equal(t, "HOM", recs[0].Set["home"])
	assert.Equal(t, 0, recs[0].Set["score_home"])
	frame(ancFrame(next("1", "2", "0")...))
	require.Len(t, recs, 2)
	assert.Equal(t, KeyRecord{Pts: recs[1].Pts, Set: Keys{"score_home": 2}}, recs[1])
	frame(ancFrame(next("1", "2", "0")...))
	assert.Len(t, recs, 2, "a message that changes nothing")

	// A clock is recorded when it appears, starts and stops, with its state at the record's pts, and not with the
	// samples in between
	p = frame(ancFrame(next("30", "12:00", "", "", "0", "0", "1")...))
	require.Len(t, recs, 3)
	assert.Equal(t, Timer{ClockState: goavpipe.ClockState{Ms: 720000}, Pts: p}, recs[2].Set["clock"])
	p = frame(ancFrame(next("30", "12:00", "", "", "0", "0", "0")...))
	require.Len(t, recs, 4)
	assert.Equal(t, KeyRecord{Pts: p, Set: Keys{"clock": Timer{ClockState: goavpipe.ClockState{Ms: 720000, Running: true}, Pts: p}}}, recs[3])
	for i := 1; i <= 3; i++ {
		for k := 0; k < 59; k++ {
			frame(ancFrame())
		}
		frame(ancFrame(next("30", fmt.Sprintf("11:%02d", 60-i), "", "", "0", "0", "0")...))
	}
	assert.Len(t, recs, 4, "samples within tolerance of the running clock")
	p = frame(ancFrame(next("30", "11:57", "", "", "0", "0", "1")...))
	require.Len(t, recs, 5)
	assert.Equal(t, Timer{ClockState: goavpipe.ClockState{Ms: 717000}, Pts: p}, recs[4].Set["clock"])

	// A sample that is off by more than the tolerance is a record
	p = frame(ancFrame(next("30", "11:57", "", "", "0", "0", "0")...))
	require.Len(t, recs, 6)
	for k := 0; k < 59; k++ {
		frame(ancFrame())
	}
	p = frame(ancFrame(next("30", "11:50", "", "", "0", "0", "0")...))
	require.Len(t, recs, 7)
	assert.Equal(t, Timer{ClockState: goavpipe.ClockState{Ms: 710000, Running: true}, Pts: p}, recs[6].Set["clock"])

	assert.Equal(t, 7, keys.Stats.Records)
	assert.Zero(t, keys.Stats.Errors)
	assert.Equal(t, KeyString, keys.Header(0).Kinds["home"])
	assert.Equal(t, "HOM", keys.Keys()["home"])
}

func TestStamperOrder(t *testing.T) {
	b, err := NewBindings(NewVenueFeed(), nil, nil)
	require.NoError(t, err)
	log := NewLog()
	s := NewStamper(log, 1000, b)
	assert.Equal(t, []string{goavpipe.KindOverlay}, log.Kinds())

	made, err := s.Apply(KeyRecord{Pts: 100, Full: true, Set: Keys{"home": "HOM", "time_of_day": "10:00"}})
	require.NoError(t, err)
	assert.True(t, made, "the first record always makes an event")
	made, err = s.Apply(KeyRecord{Pts: 200, Set: Keys{"time_of_day": "10:01"}})
	require.NoError(t, err)
	assert.False(t, made, "a key no slot shows")
	// the order is that of the records: the one at 200 made no event and still counts
	for _, pts := range []int64{99, 150, 199} {
		_, err = s.Apply(KeyRecord{Pts: pts, Set: Keys{"home": "X"}})
		assert.ErrorContains(t, err, fmt.Sprintf("pts %d after one at 200", pts))
		_, err = s.Full(pts)
		assert.ErrorContains(t, err, fmt.Sprintf("pts %d after one at 200", pts))
	}
	assert.Equal(t, "HOM", s.Keys()["home"], "a refused record changes nothing")
	assert.Equal(t, 1, s.Events())
	made, err = s.Apply(KeyRecord{Pts: 300, Full: true, Set: Keys{"away": "VIS"}})
	require.NoError(t, err)
	assert.True(t, made)
	ev := s.Last()
	assert.Equal(t, int64(2), ev.Seq)
	assert.True(t, ev.Slots["home"].Hide, "a full record unsets the keys it does not name")
	assert.Equal(t, "VIS", *ev.Slots["away"].Text)
	assert.Equal(t, 2, s.Events())
}

// A full record holds every key as of its pts: a running timer carried there in whole milliseconds, a countdown
// stopped at 0, everything else as it is.
func TestKeysFullRecord(t *testing.T) {
	const at = 900000
	timer := func(ms int64, running, up bool) Timer {
		return Timer{ClockState: goavpipe.ClockState{Ms: ms, Running: running, Up: up}, Pts: at}
	}
	k := Keys{"home": "HOM", "score_home": 4, "horn": true,
		"clock": timer(720000, true, false), "shot": timer(1500, true, false),
		"break": timer(5000, false, false), "elapsed": timer(1000, true, true)}

	// 2 s and 45 ticks later: half a millisecond is rounded down
	pts := int64(at + 2*90000 + 45)
	rec := k.FullRecord(pts, 90000)
	assert.Equal(t, pts, rec.Pts)
	assert.True(t, rec.Full)
	assert.Empty(t, rec.Unset)
	moved := func(ms int64, running, up bool) Timer {
		return Timer{ClockState: goavpipe.ClockState{Ms: ms, Running: running, Up: up}, Pts: pts}
	}
	assert.Equal(t, Keys{"home": "HOM", "score_home": 4, "horn": true,
		"clock": moved(718000, true, false), "shot": moved(0, true, false),
		"break": moved(5000, false, false), "elapsed": moved(3000, true, true)}, rec.Set)
	assert.Equal(t, timer(720000, true, false), k["clock"], "the keys are not changed")
	assert.Equal(t, rec.Set["clock"], k["clock"].(Timer).At(pts, 90000))

	// read through a full record a running clock can be a millisecond behind: each step drops its own fraction
	clock := Timer{ClockState: goavpipe.ClockState{Ms: 10000, Running: true}}
	assert.Equal(t, int64(9999), clock.At(120, 90000).Ms)
	assert.Equal(t, int64(10000), clock.At(60, 90000).At(120, 90000).Ms)

	// applied to anything, it leaves exactly its keys
	other := Keys{"away": "VIS", "clock": timer(1, false, false)}
	rec.ApplyTo(other)
	assert.Equal(t, rec.Set, other)

	// keys without a value make a full record without keys, which is not an empty record: it unsets every key
	none := Keys{}.FullRecord(pts, 0)
	assert.True(t, none.Full)
	assert.Empty(t, none.Set)
	assert.False(t, none.Empty())

	// as a line and back
	h := KeyHeader{Timescale: 90000, Kinds: map[string]KeyKind{"home": KeyString, "score_home": KeyNumber,
		"horn": KeyBool, "clock": KeyTimer, "shot": KeyTimer, "break": KeyTimer, "elapsed": KeyTimer}}
	buf := &bytes.Buffer{}
	w, err := NewKeyLineWriter(buf, h)
	require.NoError(t, err)
	require.NoError(t, w.Write(rec))
	r, err := NewKeyLineReader(bytes.NewReader(buf.Bytes()))
	require.NoError(t, err)
	read := readKeyRecords(t, r)
	require.Len(t, read, 1)
	assert.Equal(t, rec, read[0])
}

// A stamper's full record changes nothing that is shown and still makes an event, at any pts from the last
// event's on.
func TestStamperFull(t *testing.T) {
	b, err := NewBindings(NewVenueFeed(), nil, nil)
	require.NoError(t, err)
	log := NewLog()
	s := NewStamper(log, 1000, b)

	// before any record: no key has a value
	rec, err := s.Full(50)
	require.NoError(t, err)
	assert.True(t, rec.Full)
	assert.Empty(t, rec.Set)
	assert.Equal(t, 1, s.Events())

	_, err = s.Apply(KeyRecord{Pts: 100, Set: Keys{"home": "HOM", "time_of_day": "10:00",
		"clock": Timer{ClockState: goavpipe.ClockState{Ms: 60000, Running: true}}}})
	require.NoError(t, err)
	shown := s.Last().Slots

	rec, err = s.Full(2600)
	require.NoError(t, err)
	assert.Equal(t, Keys{"home": "HOM", "time_of_day": "10:00",
		"clock": Timer{ClockState: goavpipe.ClockState{Ms: 57500, Running: true}, Pts: 2600}}, rec.Set,
		"every key, also one no slot shows")
	assert.Equal(t, 3, s.Events(), "a full record always makes an event")
	ev := s.Last()
	assert.Equal(t, int64(2600), ev.Pts)
	assert.Equal(t, int64(3), ev.Seq)
	assert.Equal(t, "HOM", *ev.Slots["home"].Text)
	assert.Equal(t, goavpipe.ClockState{Ms: 57500, Running: true}, *ev.Slots["clock"].Clock, "the clock as of the cut")
	for name, v := range shown {
		if name != "clock" {
			assert.Equal(t, v, ev.Slots[name], name)
		}
	}
	assert.Equal(t, rec.Set, s.Keys())

	_, err = s.Full(2599)
	assert.ErrorContains(t, err, "pts 2599 after one at 2600")
	assert.Equal(t, 3, s.Events(), "a refused cut changes nothing")
	_, err = s.Full(2600)
	require.NoError(t, err, "at the last event's pts")
	assert.Equal(t, 4, s.Events())
}

// Every cut of a stamper carries a running clock from the clock's own record, so the cuts do not add up.
func TestStamperFullManyCuts(t *testing.T) {
	b, err := NewBindings(NewVenueFeed(), nil, nil)
	require.NoError(t, err)
	s := NewStamper(NewLog(), 90000, b)
	clock := Timer{ClockState: goavpipe.ClockState{Ms: 600000, Running: true}, Pts: 90}
	_, err = s.Apply(KeyRecord{Pts: 90, Full: true, Set: Keys{"clock": clock}})
	require.NoError(t, err)
	at := int64(90)
	for i := 1; i <= 20; i++ {
		at += 90000 + 89 // each cut alone rounds 89/90 ms away
		rec, err := s.Full(at)
		require.NoError(t, err)
		want := clock.At(at, 90000)
		assert.Equal(t, int64(600000-1000*i-89*i/90), want.Ms)
		assert.Equal(t, Keys{"clock": want}, rec.Set, "cut %d", i)
		assert.Equal(t, rec.Set, s.Keys(), "cut %d: the stamper shows what a reader starting here shows", i)
		assert.Equal(t, want.ClockState, *s.Last().Slots["clock"].Clock, "cut %d", i)
	}
	// a record of the clock is where the next cut carries it from
	_, err = s.Apply(KeyRecord{Pts: at + 90, Set: Keys{"clock": Timer{ClockState: goavpipe.ClockState{Ms: 5000, Running: true}}}})
	require.NoError(t, err)
	rec, err := s.Full(at + 90 + 90000 + 89)
	require.NoError(t, err)
	assert.Equal(t, int64(4000), rec.Set["clock"].(Timer).Ms)
}

// keysCutGame feeds venueGame at 90 kHz with the stream cut at the given pts, and returns the stamper's events,
// the stored stream and the full records the cuts made.
func keysCutGame(t *testing.T, cuts ...int64) ([]goavpipe.Timed, []byte, []KeyRecord) {
	t.Helper()
	feed := NewVenueFeed()
	b, err := NewBindings(feed, nil, nil)
	require.NoError(t, err)
	log := NewLog()
	a := NewANC(log, 90000, feed, b)
	buf := &bytes.Buffer{}
	w, err := NewKeyLineWriter(buf, a.KeyHeader(1800000000))
	require.NoError(t, err)
	a.SetKeyWriter(w)
	var fulls []KeyRecord
	f := &feeder{a: a, pts: 1800000000}
	f.before = func(pts int64) {
		for len(cuts) > 0 && cuts[0] <= pts {
			rec, err := a.Full(cuts[0])
			require.NoError(t, err)
			fulls = append(fulls, rec)
			cuts = cuts[1:]
		}
	}
	venueGame(f)
	require.Empty(t, cuts, "every cut is inside the game")
	assert.Zero(t, a.Stats.Errors)
	return log.Events(goavpipe.KindOverlay), buf.Bytes(), fulls
}

// keysBound binds a stored stream to the default layout and returns the events.
func keysBound(t *testing.T, stream []byte) []goavpipe.Timed {
	t.Helper()
	r, err := NewKeyLineReader(bytes.NewReader(stream))
	require.NoError(t, err)
	b, err := NewBindings(r.Header().WithDefaults(NewVenueFeed().DefaultBindings()), nil, nil)
	require.NoError(t, err)
	log := NewLog()
	s := NewStamper(log, r.Header().Timescale, b)
	for _, rec := range readKeyRecords(t, r) {
		_, err := s.Apply(rec)
		require.NoError(t, err)
	}
	return log.Events(goavpipe.KindOverlay)
}

// A stream cut with full records can be read from any of them: the reader makes the events the recorder's own
// stamper made from there on, and a reader of the whole stream makes all of them. Against the same game stored
// without cuts, a cut adds one event, and a running clock read through cuts is at most a millisecond off.
func TestFullRecordStartsAReader(t *testing.T) {
	const start = 1800000000
	// The game clock starts about 7 frames in and runs for 5 s. One cut before it runs, two while it does,
	// none of them on a frame or on a whole millisecond since the clock's reading; one after it has stopped,
	// before the game's last frame.
	cuts := []int64{start + 5*1501 + 700, start + 100000 + 37, start + 300000 + 71, start + 463000 + 13}
	events, stream, fulls := keysCutGame(t, cuts...)
	require.Len(t, fulls, len(cuts))
	plainEvents, plainStream, _ := keysCutGame(t)
	require.Len(t, events, len(plainEvents)+len(cuts), "a cut makes one event")

	// 1. The whole stream, with its full records, gives the recorder's events
	assert.Equal(t, events, keysBound(t, stream))

	lines := strings.SplitAfter(strings.TrimSuffix(string(stream), "\n"), "\n")
	header := lines[0]
	var fullLines []int
	for i, line := range lines[2:] {
		if strings.Contains(line, `"full":true`) {
			fullLines = append(fullLines, i+2)
		}
	}
	require.Len(t, fullLines, len(cuts), "the stream holds a full record per cut, after its first record")

	slotsOf := func(evs []goavpipe.Timed) (out []goavpipe.OverlayEvent) {
		for _, e := range evs {
			ev := e.(goavpipe.OverlayEvent)
			ev.Seq = 0
			out = append(out, ev)
		}
		return out
	}
	for n, cut := range cuts {
		// 2. A reader that starts at the cut's full record makes the recorder's events from the cut on
		from := keysBound(t, []byte(header+strings.Join(lines[fullLines[n]:], "")+"\n"))
		var want []goavpipe.Timed
		for _, e := range events {
			if e.Timing().Pts >= cut {
				want = append(want, e)
			}
		}
		require.NotEmpty(t, want)
		assert.Equal(t, cut, want[0].Timing().Pts, "cut %d: the recorder's event at the cut", n)
		assert.Equal(t, slotsOf(want), slotsOf(from), "cut %d", n)

		// 3. The full record is the stream without cuts, folded from its start to the cut
		r, err := NewKeyLineReader(bytes.NewReader(plainStream))
		require.NoError(t, err)
		folded, err := KeysAt(r, cut)
		require.NoError(t, err)
		assert.Equal(t, folded.FullRecord(cut, 90000), fulls[n], "cut %d: whatever cuts came before it", n)
	}

	// 4. Against the game without cuts: the same events at the same pts, apart from the cuts' own, with a clock
	// that is at most a millisecond off, after two cuts as after one
	isCut := map[int64]bool{}
	for _, cut := range cuts {
		isCut[cut] = true
	}
	var kept []goavpipe.OverlayEvent
	for _, ev := range slotsOf(events) {
		if !isCut[ev.Pts] {
			kept = append(kept, ev)
		}
	}
	plain := slotsOf(plainEvents)
	require.Len(t, kept, len(plain))
	clockOff := 0
	for i, want := range plain {
		got := kept[i]
		assert.Equal(t, want.Pts, got.Pts, "event %d", i)
		require.Len(t, got.Slots, len(want.Slots), "event %d", i)
		for name, wv := range want.Slots {
			gv := got.Slots[name]
			if wv.Clock != nil && gv.Clock != nil {
				assert.InDelta(t, wv.Clock.Ms, gv.Clock.Ms, 1, "event %d: %s", i, name)
				if wv.Clock.Ms != gv.Clock.Ms {
					clockOff++
				}
				c := *gv.Clock
				c.Ms = wv.Clock.Ms
				gv.Clock = &c
			}
			assert.Equal(t, wv, gv, "event %d: %s", i, name)
		}
	}
	t.Logf("events %d, with %d cuts; clock values a millisecond off the uncut game: %d", len(plain), len(cuts), clockOff)
}

// A timer is carried forward only, in any timescale and over any span.
func TestTimerAt(t *testing.T) {
	down := Timer{ClockState: goavpipe.ClockState{Ms: 60000, Running: true}, Pts: 9000}
	up := Timer{ClockState: goavpipe.ClockState{Ms: 60000, Running: true, Up: true}, Pts: 9000}

	// timescale 0 is the overlay's default
	assert.Equal(t, down.At(9000+goavpipe.OverlayDefaultTimescale, goavpipe.OverlayDefaultTimescale),
		down.At(9000+goavpipe.OverlayDefaultTimescale, 0))
	assert.Equal(t, int64(59000), down.At(9000+goavpipe.OverlayDefaultTimescale, 0).Ms)

	// a pts before the timer's own: the reading as it is, at that pts
	assert.Equal(t, Timer{ClockState: down.ClockState, Pts: 0}, down.At(0, 90000))
	assert.Equal(t, Timer{ClockState: up.ClockState, Pts: 0}, up.At(0, 90000))
	assert.Equal(t, Timer{ClockState: up.ClockState, Pts: 9000}, up.At(9000, 90000))

	// whole milliseconds, rounded down
	assert.Equal(t, int64(60000-1000), down.At(9000+90000+89, 90000).Ms)
	assert.Equal(t, int64(60000+1001), up.At(9000+90000+90, 90000).Ms)

	// 100 years in nanoseconds: the span times 1000 does not fit an int64
	const ns, years = int64(1e9), int64(100 * 365 * 24 * 3600)
	long := Timer{ClockState: goavpipe.ClockState{Running: true, Up: true}}.At(years*ns+1999999, ns)
	assert.Equal(t, years*1000+1, long.Ms)
}

// A record whose event the log refuses is not applied.
func TestStamperLogRefuses(t *testing.T) {
	b, err := NewBindings(NewVenueFeed(), nil, nil)
	require.NoError(t, err)
	log := NewLog()
	require.NoError(t, log.Append(goavpipe.OverlayEvent{
		TimedEvent: goavpipe.TimedEvent{Seq: 1, Pts: 100, Kind: goavpipe.KindOverlay}}))
	s := NewStamper(log, 1000, b)

	// the stamper's first event is seq 1 as well: the log already has it at this pts
	made, err := s.Apply(KeyRecord{Pts: 100, Full: true, Set: Keys{"home": "HOM"}})
	assert.ErrorContains(t, err, "already logged")
	assert.False(t, made)
	assert.Empty(t, s.Keys(), "a refused record changes nothing")
	assert.Nil(t, s.Last())
	_, err = s.Full(100)
	assert.ErrorContains(t, err, "already logged")
	assert.Zero(t, s.Events())

	// once the stamper counts on from the log's events, a record below the refused one's pts is still in order
	s.SetSeq(1)
	made, err = s.Apply(KeyRecord{Pts: 90, Full: true, Set: Keys{"home": "HOM"}})
	require.NoError(t, err)
	assert.True(t, made)
	assert.Equal(t, Keys{"home": "HOM"}, s.Keys())
}

// scriptFeed is a feed that does what step says with each packet and records the keys at the packet's pts.
type scriptFeed struct {
	step func(k Keys, pts int64)
}

func (f *scriptFeed) KeyKinds() map[string]KeyKind {
	return map[string]KeyKind{"clock": KeyTimer, "note": KeyString}
}

func (f *scriptFeed) DefaultBindings() map[string]goavpipe.OverlayBinding { return nil }

func (f *scriptFeed) Decode(_ []anc.Packet, srcPts int64, c *FeedContext) (int, int, error) {
	pts := c.Pts(srcPts)
	if f.step != nil {
		f.step(c.Keys, pts)
	}
	c.Emit(pts)
	return 0, 0, nil
}

// keyRecords is a key writer that keeps the records, or refuses them.
type keyRecords struct {
	recs []KeyRecord
	fail bool
}

func (w *keyRecords) Write(rec KeyRecord) error {
	if w.fail {
		return errors.New("no room")
	}
	w.recs = append(w.recs, rec)
	return nil
}

func (w *keyRecords) End(int64) error { return nil }

// A cut is a record of the stream like any other: it is counted and it is in order with the feed's records.
// Each cut rounds a running clock down by up to a millisecond, from the clock's own record: the cuts of a long
// run do not add up, and make no record of the clock.
func TestANCKeysFull(t *testing.T) {
	const tolerance = 3
	clock := goavpipe.ClockState{Ms: 600000, Running: true}
	feed := &scriptFeed{}
	var recs []KeyRecord
	keys := NewANCKeys(90000, feed, func(rec KeyRecord) { recs = append(recs, rec) })
	keys.ToleranceMs = tolerance
	packet := func(pts int64) {
		keys.Feed(&goavpipe.AncPacket{Pts: pts, TimeBaseNum: 1, TimeBaseDen: 90000, Payload: ancFrame()})
	}

	// before the first packet: a full record without keys, and the feed's first record is then a change
	rec, err := keys.Full(0)
	require.NoError(t, err)
	assert.Equal(t, KeyRecord{Pts: 0, Full: true, Set: Keys{}}, rec)
	feed.step = func(k Keys, pts int64) { k.setTimer("clock", clock, pts) }
	packet(90)
	require.Len(t, recs, 2)
	assert.Equal(t, []KeyRecord{rec, {Pts: 90, Set: Keys{"clock": Timer{ClockState: clock, Pts: 90}}}}, recs)

	// a cut below the last record's pts is refused and makes nothing
	_, err = keys.Full(89)
	assert.ErrorContains(t, err, "full record at pts 89 after a record at 90")
	require.Len(t, recs, 2)
	assert.Equal(t, 2, keys.Stats.Records)

	// a record the feed makes late, below the last one's pts, does not take the stream's last pts back: a cut
	// between the two is still refused
	feed.step = func(k Keys, pts int64) { k["note"] = "late" }
	packet(45)
	require.Len(t, recs, 3)
	assert.Equal(t, int64(45), recs[2].Pts)
	_, err = keys.Full(60)
	assert.ErrorContains(t, err, "full record at pts 60 after a record at 90")
	require.Len(t, recs, 3)
	feed.step = func(k Keys, pts int64) { delete(k, "note") }
	packet(90)
	require.Len(t, recs, 4)

	// The clock runs on by itself: the feed publishes the same state with every packet. 20 cuts, each 89/90 ms
	// past a whole millisecond since the one before, so each rounds nearly a millisecond away; a packet follows
	// each. A reader applies every record.
	reader := Keys{}
	for _, r := range recs {
		r.ApplyTo(reader)
	}
	worst := int64(0)
	at := int64(90)
	for i := 0; i < 20; i++ {
		at += 90000 + 89
		rec, err := keys.Full(at)
		require.NoError(t, err)
		require.True(t, rec.Full)
		exact := Timer{ClockState: clock, Pts: 90}.At(at, 90000)
		assert.Equal(t, Keys{"clock": exact}, rec.Set, "cut %d: the clock carried from its record", i)
		packet(at + 1)
		require.Equal(t, rec, recs[len(recs)-1], "cut %d: the packet after it makes no record", i)
		rec.ApplyTo(reader)
		// what the reader shows a little later against the clock carried from its record in one step
		later := at + 45000 + 44
		off := reader["clock"].(Timer).At(later, 90000).Ms - Timer{ClockState: clock, Pts: 90}.At(later, 90000).Ms
		assert.Contains(t, []int64{0, 1}, off, "cut %d", i)
		if off > worst {
			worst = off
		}
	}
	assert.Equal(t, int64(1), worst, "a cut can cost a millisecond")
	require.Len(t, recs, 24)
	assert.Equal(t, len(recs), keys.Stats.Records, "every record is counted, the full ones too")
	assert.Zero(t, keys.Stats.Errors)

	// the feed's samples are still compared with the clock's record: one past the tolerance makes a record
	feed.step = func(k Keys, pts int64) {
		c := Timer{ClockState: clock, Pts: 90}.At(pts, 90000).ClockState
		c.Ms -= tolerance + 1
		k.setTimer("clock", c, pts)
	}
	packet(at + 9000)
	require.Len(t, recs, 25)
	assert.False(t, recs[24].Full)
	assert.Contains(t, recs[24].Set, "clock")
}

// An ANC's cut goes through its keys, its writer and its stamper, and its stats say so at once.
func TestANCFull(t *testing.T) {
	log := NewLog()
	a, _ := venueStamper(t, log, nil, nil)
	w := &keyRecords{}
	a.SetKeyWriter(w)

	// before the first packet
	rec, err := a.Full(10)
	require.NoError(t, err)
	assert.Equal(t, KeyRecord{Pts: 10, Full: true, Set: Keys{}}, rec)
	assert.Equal(t, ANCStats{Records: 1, Events: 1}, a.Stats)

	seq := 0
	next := func(id string, fields ...string) []byte { seq++; return venueMessage(seq, id, fields...) }
	frame := func(pts int64, payload []byte) {
		a.Feed(&goavpipe.AncPacket{Pts: pts, TimeBaseNum: 1, TimeBaseDen: 1000, Payload: payload})
	}
	frame(100, ancFrame(next("17", "Home", "Visitor", "HOM", "VIS")...))
	frame(200, ancFrame(next("30", "12:00", "", "", "0", "0", "0")...))
	require.Len(t, w.recs, 3)
	assert.False(t, w.recs[1].Full, "the stream started with the cut's full record")
	records, events := a.Stats.Records, a.Stats.Events
	require.Equal(t, 3, records)

	// the log is sealed at the last packet: a cut at or below it is refused, and nothing is made
	for _, pts := range []int64{150, 200} {
		_, err = a.Full(pts)
		assert.ErrorContains(t, err, fmt.Sprintf("full record at pts %d in a log sealed at 200", pts))
	}
	require.Len(t, w.recs, 3)
	assert.Equal(t, records, a.Stats.Records)
	assert.Equal(t, events, a.Stats.Events)
	assert.Zero(t, a.Stats.Errors)

	// a cut: the running clock as of it, the same in the record, the stored stream, the event and the keys
	rec, err = a.Full(1200)
	require.NoError(t, err)
	cut := Timer{ClockState: goavpipe.ClockState{Ms: 719000, Running: true}, Pts: 1200}
	assert.Equal(t, cut, rec.Set["clock"])
	require.Len(t, w.recs, 4)
	assert.Equal(t, rec, w.recs[3])
	assert.Equal(t, cut.ClockState, *a.Last().Slots["clock"].Clock)
	assert.Equal(t, int64(1200), a.Last().Pts)
	assert.Equal(t, records+1, a.Stats.Records)
	assert.Equal(t, events+1, a.Stats.Events)

	// a record the writer refuses is counted at once, and still stamped
	w.fail = true
	_, err = a.Full(1300)
	require.NoError(t, err)
	assert.Equal(t, 1, a.Stats.Errors)
	assert.Equal(t, events+2, a.Stats.Events)
	assert.Equal(t, int64(1300), a.Last().Pts)
	w.fail = false

	// a record the log refuses comes back with the error: stored, counted, not stamped
	require.NoError(t, log.Append(goavpipe.OverlayEvent{
		TimedEvent: goavpipe.TimedEvent{Seq: a.Last().Seq + 1, Pts: 1400, Kind: goavpipe.KindOverlay}}))
	rec, err = a.Full(1400)
	assert.ErrorContains(t, err, "already logged")
	assert.True(t, rec.Full)
	assert.Equal(t, rec, w.recs[len(w.recs)-1])
	assert.Equal(t, 2, a.Stats.Errors)
	assert.Equal(t, events+2, a.Stats.Events)
	assert.Equal(t, int64(1300), a.Last().Pts)
}
