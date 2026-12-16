package augmentors

import "testing"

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
