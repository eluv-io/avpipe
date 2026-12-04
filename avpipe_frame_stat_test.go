package avpipe_test

import (
	"path"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/eluv-io/avpipe"
	"github.com/eluv-io/avpipe/goavpipe"
	"github.com/eluv-io/avpipe/xc"
)

// frameStatOpener writes like xc.FileOutputOpener and keeps every frame-written stat, and every output it is
// asked to open, in the order they come.
type frameStatOpener struct {
	xc.FileOutputOpener
	mu    sync.Mutex
	stats []avpipe.EncodingFrameStats
	log   []frameStatEvent
}

// frameStatEvent is a frame-written stat, or the opening of an output when open is set.
type frameStatEvent struct {
	open     bool
	outType  goavpipe.AVType
	segIndex int
	pts      int64 // the frame's, or the one the opener was given
}

func (o *frameStatOpener) Open(h, fd int64, streamIndex, segIndex int, pts int64,
	outType goavpipe.AVType) (goavpipe.OutputHandler, error) {

	o.mu.Lock()
	o.log = append(o.log, frameStatEvent{open: true, outType: outType, segIndex: segIndex, pts: pts})
	o.mu.Unlock()
	w, err := o.FileOutputOpener.Open(h, fd, streamIndex, segIndex, pts, outType)
	if err != nil {
		return nil, err
	}
	return &frameStatOutput{OutputHandler: w, o: o}, nil
}

// segments returns the openings of outType's segments in order, and for each the pts of the frame reported
// last before it and first after it (goavpipe.NoPts when there is none).
func (o *frameStatOpener) segments(outType goavpipe.AVType) (opens []frameStatEvent, before, after []int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	last := goavpipe.NoPts
	for _, ev := range o.log {
		switch {
		case !ev.open:
			last = ev.pts
			for i := len(after) - 1; i >= 0 && after[i] == goavpipe.NoPts; i-- {
				after[i] = ev.pts
			}
		case ev.outType == outType:
			opens = append(opens, ev)
			before = append(before, last)
			after = append(after, goavpipe.NoPts)
		}
	}
	return opens, before, after
}

type frameStatOutput struct {
	goavpipe.OutputHandler
	o *frameStatOpener
}

func (w *frameStatOutput) Stat(streamIndex int, avType goavpipe.AVType, statType goavpipe.AVStatType,
	args interface{}) error {

	// a video-only transcode: every frame-written stat is the video stream's
	if statType == goavpipe.AV_OUT_STAT_FRAME_WRITTEN {
		st := *args.(*avpipe.EncodingFrameStats)
		w.o.mu.Lock()
		w.o.stats = append(w.o.stats, st)
		w.o.log = append(w.o.log, frameStatEvent{pts: st.LastPts})
		w.o.mu.Unlock()
	}
	return w.OutputHandler.Stat(streamIndex, avType, statType, args)
}

// Every encoded frame reports its muxed pts and the output time base, so a consumer can keep the written head
// (the overlay log's seal) from the stats alone.
func TestFrameWrittenLastPts(t *testing.T) {
	url := videoBigBuckBunnyPath
	checkFileExists(t, url)
	outPath := path.Join(baseOutPath, fn())
	setupOutDir(t, outPath)

	foo := &frameStatOpener{FileOutputOpener: xc.FileOutputOpener{Dir: outPath}}
	goavpipe.InitIOHandler(&xc.FileInputOpener{URL: url}, foo)

	params := &goavpipe.XcParams{
		Format:             "hls",
		DurationTs:         120000, // 4 s of the 30 fps, 1/30000 clip
		StartSegmentStr:    "1",
		VideoBitrate:       2560000,
		VideoSegDurationTs: 60000,
		Ecodec:             h264Codec,
		EncHeight:          720,
		EncWidth:           1280,
		XcType:             goavpipe.XcVideo,
		StreamId:           -1,
		Url:                url,
	}
	setFastEncodeParams(params, true)
	if err := avpipe.Xc(params); err != nil {
		t.Fatal(err)
	}

	foo.mu.Lock()
	stats := foo.stats
	foo.mu.Unlock()
	if len(stats) < 2 {
		t.Fatalf("frame-written stats: got %d", len(stats))
	}
	last := stats[len(stats)-1]
	if last.TotalFramesWritten < 119 || last.TotalFramesWritten > 121 {
		t.Fatalf("TotalFramesWritten=%d, want about 120 frames", last.TotalFramesWritten)
	}
	// One stat per frame, in order. The first frame's stat fires before the muxer has opened a segment file, so
	// it reaches no output handler: the stats start at frame 2.
	if stats[0].TotalFramesWritten > 2 {
		t.Fatalf("first stat is frame %d", stats[0].TotalFramesWritten)
	}
	pts := make([]int64, len(stats))
	for i, s := range stats {
		if s.TotalFramesWritten != stats[0].TotalFramesWritten+int64(i) {
			t.Fatalf("stat %d is frame %d, want %d", i, s.TotalFramesWritten, stats[0].TotalFramesWritten+int64(i))
		}
		if s.TimeBaseNum <= 0 || s.TimeBaseDen <= 0 || s.TimeBaseNum != last.TimeBaseNum || s.TimeBaseDen != last.TimeBaseDen {
			t.Fatalf("stat %d: time base %d/%d, want one positive time base throughout (%d/%d)",
				i, s.TimeBaseNum, s.TimeBaseDen, last.TimeBaseNum, last.TimeBaseDen)
		}
		pts[i] = s.LastPts
	}
	// ultrafast encodes without B-frames, so the pts arrive in order; sorting keeps the check true for a
	// preset that reorders
	sort.Slice(pts, func(i, j int) bool { return pts[i] < pts[j] })
	d := pts[1] - pts[0]
	if d <= 0 {
		t.Fatalf("frame duration %d from pts %v", d, pts[:2])
	}
	for i := 1; i < len(pts); i++ {
		if pts[i]-pts[i-1] != d {
			t.Fatalf("pts[%d]-pts[%d] = %d, want the frame duration %d", i, i-1, pts[i]-pts[i-1], d)
		}
	}
	// the reported frames span the clip's 4 s, in the reported time base, to within the frames not reported
	seconds := float64(pts[len(pts)-1]-pts[0]+d) * float64(last.TimeBaseNum) / float64(last.TimeBaseDen)
	if seconds < 3.9 || seconds > 4.05 {
		t.Errorf("written span %.4f s in time base %d/%d, want 4 s", seconds, last.TimeBaseNum, last.TimeBaseDen)
	}
}

// A passthrough reports the pts of every copied packet too. The muxer takes the packet, so the pts has to be read
// before the write.
func TestFrameWrittenLastPtsBypass(t *testing.T) {
	url := videoBigBuckBunnyPath
	checkFileExists(t, url)
	outPath := path.Join(baseOutPath, fn())
	setupOutDir(t, outPath)

	foo := &frameStatOpener{FileOutputOpener: xc.FileOutputOpener{Dir: outPath}}
	goavpipe.InitIOHandler(&xc.FileInputOpener{URL: url}, foo)

	params := &goavpipe.XcParams{
		BypassTranscoding:  true,
		Format:             "hls",
		DurationTs:         120000, // 4 s of the 30 fps, 1/30000 clip
		StartSegmentStr:    "1",
		VideoSegDurationTs: 60000,
		Ecodec:             h264Codec,
		XcType:             goavpipe.XcVideo,
		StreamId:           -1,
		Url:                url,
	}
	if err := avpipe.Xc(params); err != nil {
		t.Fatal(err)
	}

	foo.mu.Lock()
	stats := foo.stats
	foo.mu.Unlock()
	if len(stats) < 100 {
		t.Fatalf("frame-written stats: got %d, want about 120", len(stats))
	}
	// Packets are copied in decode order, so the pts are sorted before they are compared
	pts := make([]int64, len(stats))
	for i, s := range stats {
		if s.LastPts < 0 {
			t.Fatalf("stat %d (frame %d): LastPts=%d, want the packet's pts", i, s.TotalFramesWritten, s.LastPts)
		}
		if s.TimeBaseNum <= 0 || s.TimeBaseDen <= 0 {
			t.Fatalf("stat %d: time base %d/%d", i, s.TimeBaseNum, s.TimeBaseDen)
		}
		pts[i] = s.LastPts
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i] < pts[j] })
	d := pts[1] - pts[0]
	if d <= 0 {
		t.Fatalf("frame duration %d from pts %v", d, pts[:2])
	}
	for i := 1; i < len(pts); i++ {
		if pts[i]-pts[i-1] != d {
			t.Fatalf("pts[%d]-pts[%d] = %d, want the frame duration %d", i, i-1, pts[i]-pts[i-1], d)
		}
	}
}

// segmentOpenPts runs a video job on the first seconds of the clip in 2 s segments and returns its opener.
func segmentOpenPts(t *testing.T, format string, bypass bool, seconds int64) *frameStatOpener {
	t.Helper()
	url := videoBigBuckBunnyPath
	checkFileExists(t, url)
	// by the test's name: fn() here would name this helper, and every caller would share a directory
	outPath := path.Join(baseOutPath, "avpipe_test."+strings.ReplaceAll(t.Name(), "/", "."))
	setupOutDir(t, outPath)

	foo := &frameStatOpener{FileOutputOpener: xc.FileOutputOpener{Dir: outPath}}
	goavpipe.InitIOHandler(&xc.FileInputOpener{URL: url}, foo)
	params := &goavpipe.XcParams{
		BypassTranscoding:  bypass,
		Format:             format,
		DurationTs:         seconds * 30000, // the clip is 30 fps, 1/30000
		StartSegmentStr:    "1",
		StartFragmentIndex: 1,
		VideoSegDurationTs: 60000,
		SegDuration:        "2",
		ForceKeyInt:        60,
		Ecodec:             h264Codec,
		XcType:             goavpipe.XcVideo,
		StreamId:           -1,
		Url:                url,
	}
	if !bypass {
		params.VideoBitrate = 2560000
		params.EncHeight, params.EncWidth = 720, 1280
		setFastEncodeParams(params, true)
	}
	if err := avpipe.Xc(params); err != nil {
		t.Fatal(err)
	}
	return foo
}

// firstPts is the lowest pts a frame was reported with.
func (o *frameStatOpener) firstPts() int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	first := goavpipe.NoPts
	for _, st := range o.stats {
		if first == goavpipe.NoPts || st.LastPts < first {
			first = st.LastPts
		}
	}
	return first
}

// The opener of a mezzanine part is given the pts of the part's first frame on the job's timeline, which the
// part's file no longer has: its timestamps restart at 0. The first part is opened with the header, before any
// frame. An encoded frame is reported before it is written, a copied one after: the opener's pts is the part's
// first frame either way.
func TestSegmentOpenPts(t *testing.T) {
	t.Run("encoded", func(t *testing.T) {
		foo := segmentOpenPts(t, "fmp4-segment", false, 6)
		opens, before, _ := foo.segments(goavpipe.FMP4VideoSegment)
		if len(opens) != 3 {
			t.Fatalf("parts opened: %d, want 3: %+v", len(opens), opens)
		}
		foo.mu.Lock()
		st := foo.stats[len(foo.stats)-1]
		foo.mu.Unlock()
		// 2 s in the output stream's time base; the clip's first frame is not at 0
		segTs := 2 * int64(st.TimeBaseDen) / int64(st.TimeBaseNum)
		first := foo.firstPts()
		if opens[0].pts != goavpipe.NoPts {
			t.Errorf("first part: pts %d, want none: it is opened before its first frame", opens[0].pts)
		}
		for i := 1; i < len(opens); i++ {
			if opens[i].segIndex != opens[0].segIndex+i {
				t.Errorf("part %d: segment index %d after %d", i, opens[i].segIndex, opens[0].segIndex)
			}
			if want := first + int64(i)*segTs; opens[i].pts != want {
				t.Errorf("part %d: pts %d, want %d (time base %d/%d)", i, opens[i].pts, want, st.TimeBaseNum, st.TimeBaseDen)
			}
			if opens[i].pts != before[i] {
				t.Errorf("part %d: pts %d, the frame reported before the open has %d", i, opens[i].pts, before[i])
			}
		}
	})
	// A copy is cut at the source's key frames, which are further apart than 2 s
	t.Run("copied", func(t *testing.T) {
		foo := segmentOpenPts(t, "fmp4-segment", true, 30)
		opens, before, after := foo.segments(goavpipe.FMP4VideoSegment)
		if len(opens) < 3 {
			t.Fatalf("parts opened: %d, want 3 or more: %+v", len(opens), opens)
		}
		if opens[0].pts != goavpipe.NoPts {
			t.Errorf("first part: pts %d, want none", opens[0].pts)
		}
		for i := 1; i < len(opens); i++ {
			if opens[i].pts != after[i] || opens[i].pts <= before[i] {
				t.Errorf("part %d: pts %d, the frame reported after the open has %d, the one before it %d",
					i, opens[i].pts, after[i], before[i])
			}
			if i > 1 && opens[i].pts <= opens[i-1].pts {
				t.Errorf("part %d: pts %d after %d", i, opens[i].pts, opens[i-1].pts)
			}
		}
	})
}

// The segments of an ABR job are given their first frame's pts too. Their muxer opens every segment for a
// frame, the first one included.
func TestSegmentOpenPtsHLS(t *testing.T) {
	foo := segmentOpenPts(t, "hls", false, 6)
	opens, _, after := foo.segments(goavpipe.DASHVideoSegment)
	if len(opens) != 3 {
		t.Fatalf("segments opened: %d, want 3: %+v", len(opens), opens)
	}
	foo.mu.Lock()
	st := foo.stats[len(foo.stats)-1]
	foo.mu.Unlock()
	segTs := 2 * int64(st.TimeBaseDen) / int64(st.TimeBaseNum)
	// the first frame's stat reaches no handler (TestFrameWrittenLastPts): the first one reported is frame 2
	if opens[0].pts == goavpipe.NoPts || opens[0].pts >= after[0] || after[0]-opens[0].pts > segTs/30 {
		t.Errorf("first segment: pts %d, want one frame before the first frame reported, %d", opens[0].pts, after[0])
	}
	for i, o := range opens {
		if want := opens[0].pts + int64(i)*segTs; o.pts != want {
			t.Errorf("segment %d: pts %d, want %d (time base %d/%d)", i, o.pts, want, st.TimeBaseNum, st.TimeBaseDen)
		}
	}
	// what is not a segment keeps pts 0
	foo.mu.Lock()
	defer foo.mu.Unlock()
	for _, ev := range foo.log {
		if ev.open && ev.outType != goavpipe.DASHVideoSegment && ev.pts != 0 {
			t.Errorf("%s opened with pts %d, want 0", ev.outType.Name(), ev.pts)
		}
	}
}
