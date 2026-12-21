package augmentors

import (
	"reflect"
	"testing"
	"time"
)

func TestSyncInfoPartMapping(t *testing.T) {
	first := int64(126000)
	info := SyncInfo{Version: 1, TimelineID: "recording", Rate: FrameRate{Num: 60000, Den: 1001}, FirstSourcePTS90k: &first, Mappings: []SyncMapping{{Version: 1, VideoPTS90k: 126000 + 90090, MetadataFrame: 347112, EffectiveFromPTS90k: 126000}}}
	if err := info.Validate(); err != nil {
		t.Fatal(err)
	}
	part := PartTiming{SourcePTS90k: 126000, LocalPTS90k: 7200}
	for _, test := range []struct {
		pts   int64
		frame uint64
	}{{7200, 347052}, {7200 + 90090, 347112}, {7200 + 180180, 347172}} {
		frame, ok, err := info.Frame(part, test.pts)
		if err != nil || !ok || frame != test.frame {
			t.Fatal(frame, ok, err)
		}
	}
	// An independently rebased later part keeps its recording identity.
	part = PartTiming{SourcePTS90k: 126000 + 180180, LocalPTS90k: 0}
	frame, ok, err := info.Frame(part, 0)
	if err != nil || !ok || frame != 347172 {
		t.Fatal(frame, ok, err)
	}
	// A corrected mapping changes only frames at/after its effective source PTS.
	info.Mappings = append(info.Mappings, SyncMapping{Version: 2, EffectiveFromPTS90k: 126000 + 180180, VideoPTS90k: 126000 + 180180, MetadataFrame: 347173})
	frame, ok, err = info.Frame(part, 0)
	if err != nil || !ok || frame != 347173 {
		t.Fatal(frame, ok, err)
	}
	part.Epoch = 1
	if _, ok, _ := info.Frame(part, 0); ok {
		t.Fatal("used mapping across epochs")
	}
}

func TestSyncPairConfirmationAndCorrection(t *testing.T) {
	s := SyncInfo{Version: 1, TimelineID: "nba", Rate: FrameRate{60000, 1001}}
	now := time.Unix(1000, 0).UTC()
	pair := func(pts int64, frame uint64, changed, want bool) {
		t.Helper()
		ok, err := s.ObservePair(pts, frame, changed, now)
		if err != nil || ok != want {
			t.Fatal(ok, err)
		}
	}
	pair(4765635, 347727, true, true)
	initial := s.Clone()
	now = now.Add(10 * time.Second)
	pair(5665635, 348326, false, true)
	if !reflect.DeepEqual(s.Mappings, initial.Mappings) || s.LastChanged != initial.LastChanged || s.LastUpdated != now {
		t.Fatal(s)
	}
	confirmed := s.Clone()
	now = now.Add(10 * time.Second)
	pair(6387255, 348808, false, false)
	if !reflect.DeepEqual(s, confirmed) {
		t.Fatal(s)
	}
	pair(6387255, 348807, true, true)
	if len(s.Mappings) != 1 || s.LastUpdated != now || s.LastChanged != initial.LastChanged {
		t.Fatal(s)
	}
	pair(6387255, 348808, true, true)
	if len(s.Mappings) != 2 || s.LastChanged != now || s.Mappings[1].Version != 2 {
		t.Fatal(s)
	}
}

func TestFrameRanges(t *testing.T) {
	s := SyncInfo{Version: 1, TimelineID: "nba", Rate: FrameRate{60000, 1001},
		Mappings: []SyncMapping{{Version: 1, EffectiveFromPTS90k: 4765635, VideoPTS90k: 4765635, MetadataFrame: 347727}}}
	check := func(start int64, want ...FrameRange) {
		t.Helper()
		got, err := s.FrameRanges(PartTiming{SourcePTS90k: start, LocalPTS90k: 7200}, 2702700)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal(got, err)
		}
	}
	check(981855)
	check(3684555, FrameRange{347727, 348807})
	check(6387255, FrameRange{348807, 350607})
	s.Mappings = append(s.Mappings, SyncMapping{Version: 2, EffectiveFromPTS90k: 6387255 + 90090, VideoPTS90k: 6387255 + 90090, MetadataFrame: 345000})
	check(6387255, FrameRange{348807, 348867}, FrameRange{345000, 346740})
}
