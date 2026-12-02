package stamp

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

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
	_, err = s.Apply(KeyRecord{Pts: 99, Set: Keys{"home": "X"}})
	assert.ErrorContains(t, err, "pts 99 after an event at 100")
	assert.Equal(t, "HOM", s.Keys()["home"], "a refused record changes nothing")
	made, err = s.Apply(KeyRecord{Pts: 300, Full: true, Set: Keys{"away": "VIS"}})
	require.NoError(t, err)
	assert.True(t, made)
	ev := s.Last()
	assert.Equal(t, int64(2), ev.Seq)
	assert.True(t, ev.Slots["home"].Hide, "a full record unsets the keys it does not name")
	assert.Equal(t, "VIS", *ev.Slots["away"].Text)
	assert.Equal(t, 2, s.Events())
}
