package augmentors

import "testing"

func TestTimelineAnchors(t *testing.T) {
	timeline := Timeline{Rate: FrameRate{Num: 50, Den: 1}, RecordingInputPTS90k: 9000000, MetadataInputPTS90k: 8910000}
	for _, tc := range []struct {
		pts   int64
		frame uint64
	}{{0, 50}, {1800, 51}, {2700000, 1550}, {2703600, 1552}} {
		n, valid, err := timeline.Frame(Position{PTS90k: tc.pts})
		if err != nil || !valid || n != tc.frame {
			t.Fatalf("%d -> %d, %t, %v", tc.pts, n, valid, err)
		}
	}
	if _, valid, err := timeline.Frame(Position{PTS90k: -90001}); err != nil || valid {
		t.Fatalf("negative producer position: %t %v", valid, err)
	}
	// Fractional rates use rational arithmetic; no decoded-frame counting or drift.
	timeline = Timeline{Rate: FrameRate{Num: 60000, Den: 1001}}
	if n, valid, err := timeline.Frame(Position{PTS90k: 90090000}); err != nil || !valid || n != 60000 {
		t.Fatalf("%d %t %v", n, valid, err)
	}
}
