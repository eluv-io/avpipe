package avpipe_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eluv-io/avpipe"
	"github.com/eluv-io/avpipe/broadcastproto/anc"
	"github.com/eluv-io/avpipe/broadcastproto/anctest"
	"github.com/eluv-io/avpipe/goavpipe"
	"github.com/eluv-io/avpipe/goavpipe/stamp"
	"github.com/eluv-io/avpipe/xc"
)

// venueFeed is the venue clock feed of the test clip, message by frame index: teams and a held clock before the
// tip-off at frame 60, a score at 120, the clock stopped at 210 with a correction, hidden text slots never used.
var venueFeed = map[int][]byte{
	5:   anctest.VenueMessage(1, "17", "Home", "Visitor", "HOM", "VIS"),
	6:   anctest.VenueMessage(2, "4", "3", "1", "1st"),
	7:   anctest.VenueMessage(3, "30", "12:00", "", "", "0", "0", "1"),
	8:   anctest.VenueMessage(4, "31", "24", "0", "0", "0"),
	60:  anctest.VenueMessage(5, "30", "12:00", "", "", "0", "0", "0"),
	90:  anctest.VenueMessage(6, "30", "11:59", "", "", "0", "0", "0"),
	120: anctest.VenueMessage(7, "1", "2", "0"),
	150: anctest.VenueMessage(8, "31", "14", "0", "0", "1"),
	210: anctest.VenueMessage(9, "30", "11:54", "", "", "0", "0", "1"),
	240: anctest.VenueMessage(10, "1", "2", "3"),
}

// ancFeedInputOpener opens the TS file and feeds its ancillary stats to a stamper, the way elvxc --overlay-anc and
// the fabric's recorder do. The log is ended when the input closes, so no job waits past the last frame.
type ancFeedInputOpener struct {
	stamper *stamp.ANC
	log     *stamp.Log
	mu      sync.Mutex
	stats   int
}

func (o *ancFeedInputOpener) Open(_ int64, url string) (goavpipe.InputHandler, error) {
	f, err := os.Open(url)
	if err != nil {
		return nil, err
	}
	return &ancFeedInput{ancInput: ancInput{f: f, o: &ancInputOpener{}}, o: o}, nil
}

type ancFeedInput struct {
	ancInput
	o *ancFeedInputOpener
}

func (i *ancFeedInput) Stat(_ int, statType goavpipe.AVStatType, args interface{}) error {
	if statType != goavpipe.AV_IN_STAT_DATA_ANC {
		return nil
	}
	i.o.mu.Lock()
	i.o.stats++
	i.o.mu.Unlock()
	i.o.stamper.Feed(args.(*goavpipe.AncPacket))
	return nil
}

func (i *ancFeedInput) Close() error {
	i.o.log.End(goavpipe.KindOverlay)
	return i.f.Close()
}

// venueOverlayParams is the layout the venue mapping fills: team short names, score, period, and the game clock
// and the shot clock in their venue formats.
func venueOverlayParams(url, font string) *goavpipe.XcParams {
	return &goavpipe.XcParams{
		Format:              "fmp4-segment",
		StartTimeTs:         0,
		DurationTs:          -1,
		StartSegmentStr:     "1",
		SegDuration:         "30",
		VideoBitrate:        1000000,
		Ecodec:              h264Codec,
		EncHeight:           360,
		EncWidth:            640,
		XcType:              goavpipe.XcVideo,
		StreamId:            -1,
		SyncAudioToStreamId: -1,
		Url:                 url,
		DebugFrameLevel:     debugFrameLevel,
		Overlay: &goavpipe.OverlayParams{
			Timescale: 1000,
			Slots: []goavpipe.OverlaySlot{
				{Name: "home", Type: goavpipe.OverlaySlotText, X: 0.05, Y: 0.05, Size: 0.08, Font: font, Color: "white"},
				{Name: "away", Type: goavpipe.OverlaySlotText, X: 0.95, Y: 0.05, Size: 0.08, Font: font, Color: "white", Align: "right"},
				{Name: "score", Type: goavpipe.OverlaySlotText, X: 0.5, Y: 0.05, Size: 0.1, Font: font, Color: "yellow", Align: "center"},
				{Name: "period", Type: goavpipe.OverlaySlotText, X: 0.5, Y: 0.16, Size: 0.06, Font: font, Color: "white", Align: "center"},
				{Name: "clock", Type: goavpipe.OverlaySlotClock, X: 0.5, Y: 0.24, Size: 0.08, Font: font, Color: "white", Align: "center", Format: "game"},
				{Name: "shot", Type: goavpipe.OverlaySlotClock, X: 0.5, Y: 0.34, Size: 0.06, Font: font, Color: "red", Align: "center", Format: "shot"},
			},
		},
	}
}

// writeVenueTS makes the test clip: src as a TS with a time code and the messages of venueFeed in its ST 2038
// stream.
func writeVenueTS(t *testing.T, src, outDir string) string {
	tsPath := path.Join(outDir, "venue.ts")
	_, err := anctest.WriteTS(src, tsPath, func(i int, pts int64) []byte {
		h, m, s, f := anctest.TimecodeAt(i, 30)
		pkts := []anc.Packet{{Line: 9, DID: 0x60, SDID: 0x60, UDW: anctest.TimecodeUDW(h, m, s, f, false, 0)}}
		pkts = append(pkts, anctest.VenuePacket(venueFeed[i]...))
		return anc.EncodePES(pkts)
	})
	require.NoError(t, err)
	return tsPath
}

// TestOverlayFromStoredKeys runs the stored path end to end on the same TS: a scan of the file writes the venue
// feed's keys as a key stream, in the source's 90 kHz; the stream is read back and bound to the layout before
// the job starts. The output must be byte-identical to a job whose stamper is fed by its own ANC stats.
func TestOverlayFromStoredKeys(t *testing.T) {
	src := "./media/bbb_1080p_30fps_10sec.mp4"
	checkFileExists(t, src)
	font := overlayTestFont(t)
	outDir := path.Join(baseOutPath, fn())
	setupOutDir(t, outDir)
	tsPath := writeVenueTS(t, src, outDir)

	// Live: the stats feed the stamper, the job reads the log
	liveDir := path.Join(outDir, "live")
	setupOutDir(t, liveDir)
	log := stamp.NewLog(goavpipe.KindOverlay)
	feed := stamp.NewVenueFeed()
	bindings, err := stamp.NewBindings(feed, nil, nil)
	require.NoError(t, err)
	opener := &ancFeedInputOpener{stamper: stamp.NewANC(log, 1000, feed, bindings), log: log}
	goavpipe.InitIOHandler(opener, &xc.FileOutputOpener{Dir: liveDir})
	params := venueOverlayParams(tsPath, font)
	setFastEncodeParams(params, true)
	params.Events = log.Source(0)
	require.NoError(t, avpipe.Xc(params))
	liveEvents := log.Events(goavpipe.KindOverlay)

	// Stored: scan the file into a key stream
	var recs []stamp.KeyRecord
	var end int64
	keys := stamp.NewANCKeys(90000, stamp.NewVenueFeed(), func(rec stamp.KeyRecord) { recs = append(recs, rec) })
	stream, err := avpipe.ScanANC(tsPath, 0, func(p *goavpipe.AncPacket) error {
		if pts, ok := keys.Feed(p); ok {
			end = pts
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), stream.VideoStartPts, "the clip's video starts at pts 0")
	buf := &bytes.Buffer{}
	w, err := stamp.NewKeyLineWriter(buf, keys.Header(stream.VideoStartPts))
	require.NoError(t, err)
	for _, rec := range recs {
		require.NoError(t, w.Write(rec))
	}
	require.NoError(t, w.End(end))
	assert.True(t, recs[0].Full)
	assert.Equal(t, int64(5*3000), recs[0].Pts, "the teams message at frame 5, in 90 kHz")

	// Read it back and bind it to the layout the live job drew
	r, err := stamp.NewKeyLineReader(buf)
	require.NoError(t, err)
	stored := stamp.NewLog(goavpipe.KindOverlay)
	bindings, err = stamp.NewBindings(r.Header().WithDefaults(stamp.DefaultVenueMapping().Bindings()), nil, nil)
	require.NoError(t, err)
	stamper := stamp.NewStamper(stored, r.Header().Timescale, bindings)
	for {
		rec, err := r.Next()
		if err != nil {
			break
		}
		_, err = stamper.Apply(rec)
		require.NoError(t, err)
	}
	stored.End(goavpipe.KindOverlay)
	require.Len(t, stored.Events(goavpipe.KindOverlay), len(liveEvents))

	storedDir := path.Join(outDir, "stored")
	setupOutDir(t, storedDir)
	goavpipe.InitIOHandler(&ancInputOpener{}, &xc.FileOutputOpener{Dir: storedDir})
	params = venueOverlayParams(tsPath, font)
	setFastEncodeParams(params, true)
	params.Overlay.Timescale = r.Header().Timescale
	params.Events = stored.Source(0)
	require.NoError(t, avpipe.Xc(params))
	assertSameMedia(t, liveDir, storedDir)
}

// TestOverlayFromANC runs the in-band path end to end on a generated TS: the venue clock messages ride in the ST
// 2038 stream, the ANC stat feeds a stamper while the job runs, the compositor waits for each frame's seal and
// draws the events. The output must be byte-identical to a second job given the same events up front.
func TestOverlayFromANC(t *testing.T) {
	src := "./media/bbb_1080p_30fps_10sec.mp4"
	checkFileExists(t, src)
	font := overlayTestFont(t)
	outDir := path.Join(baseOutPath, fn())
	setupOutDir(t, outDir)

	tsPath := writeVenueTS(t, src, outDir)

	// Live: the stats feed the stamper, the job reads the log
	liveDir := path.Join(outDir, "live")
	setupOutDir(t, liveDir)
	log := stamp.NewLog(goavpipe.KindOverlay)
	feed := stamp.NewVenueFeed()
	bindings, err := stamp.NewBindings(feed, nil, nil)
	require.NoError(t, err)
	stamper := stamp.NewANC(log, 1000, feed, bindings)
	opener := &ancFeedInputOpener{stamper: stamper, log: log}
	goavpipe.InitIOHandler(opener, &xc.FileOutputOpener{Dir: liveDir})
	params := venueOverlayParams(tsPath, font)
	setFastEncodeParams(params, true)
	params.Events = log.Source(0)
	require.NoError(t, avpipe.Xc(params))
	assert.Greater(t, opener.stats, 250, "one stat per frame")

	events := log.Events(goavpipe.KindOverlay)
	require.Len(t, events, len(venueFeed)-1, "every message made an event except the game clock sample that follows the running clock")
	st := feed.State()
	assert.Equal(t, [2]int{2, 3}, st.Score)
	assert.True(t, st.Stopped)
	assert.Equal(t, 0, stamper.Stats.BadCRC)
	assert.Equal(t, 0, stamper.Stats.Errors)
	first := events[0].(goavpipe.OverlayEvent)
	assert.Equal(t, int64(5*3000*1000/90000), first.Pts, "the teams message at frame 5, in ms")
	clockStart := events[4].(goavpipe.OverlayEvent)
	assert.Equal(t, goavpipe.ClockState{Ms: 720000, Running: true}, *clockStart.Slots["clock"].Clock)
	assert.Equal(t, int64(60*3000*1000/90000), clockStart.Pts)

	// Up front: the same events through a static source give the same bytes
	staticDir := path.Join(outDir, "static")
	setupOutDir(t, staticDir)
	goavpipe.InitIOHandler(&ancInputOpener{}, &xc.FileOutputOpener{Dir: staticDir})
	params = venueOverlayParams(tsPath, font)
	setFastEncodeParams(params, true)
	params.Events = goavpipe.StaticSource(events, nil)
	require.NoError(t, avpipe.Xc(params))
	assertSameMedia(t, liveDir, staticDir)

	// A part's view: the same events on a timeline that began 100 s before this clip, read through a view with
	// that offset, draw the same picture. The game clock runs in it, so an event handed out with a pts off the
	// job's timeline shows as a wrong clock.
	const partStart = 100000
	recording := stamp.NewLog(goavpipe.KindOverlay)
	for _, e := range events {
		oe := e.(goavpipe.OverlayEvent)
		oe.Pts += partStart
		require.NoError(t, recording.Append(oe))
	}
	recording.End(goavpipe.KindOverlay)
	viewDir := path.Join(outDir, "view")
	setupOutDir(t, viewDir)
	goavpipe.InitIOHandler(&ancInputOpener{}, &xc.FileOutputOpener{Dir: viewDir})
	params = venueOverlayParams(tsPath, font)
	setFastEncodeParams(params, true)
	params.Events = recording.Source(partStart)
	require.NoError(t, avpipe.Xc(params))
	assertSameMedia(t, staticDir, viewDir)

	// Rendered board: the same feed with the board bound to a template, the pictures made by a fake renderer on
	// its own goroutine and put in the log as assets while the job waits for them
	renderDir := path.Join(outDir, "render")
	setupOutDir(t, renderDir)
	log = stamp.NewLog(goavpipe.KindOverlay)
	log.SetAssetFetcher(func(string) {})
	params = venueOverlayParams(tsPath, font)
	params.Overlay.Slots = []goavpipe.OverlaySlot{
		{Name: "board", Type: goavpipe.OverlaySlotImage, X: 0.02, Y: 0.04, Size: 0.4, H: 0.2223}, // 160 px of 720
		{Name: "clock", Type: goavpipe.OverlaySlotClock, X: 0.22, Y: 0.155, Size: 0.045, Font: font, Color: "yellow", Align: "center", Format: "game"},
		{Name: "shot", Type: goavpipe.OverlaySlotClock, X: 0.395, Y: 0.205, Size: 0.04, Font: font, Color: "red", Align: "right", Format: "shot"},
	}
	board, err := stamp.WithBoard(params.Overlay)
	require.NoError(t, err)
	feed = stamp.NewVenueFeed()
	bindings, err = stamp.NewBindings(feed, board, nil)
	require.NoError(t, err)
	var renders atomic.Int32
	bindings.Render = func(hash string, state map[string]any) {
		renders.Add(1)
		go func() {
			time.Sleep(30 * time.Millisecond) // a Chrome render takes about this long
			log.PutAsset(hash, boardPNG(t, state))
		}()
	}
	stamper = stamp.NewANC(log, 1000, feed, bindings)
	opener = &ancFeedInputOpener{stamper: stamper, log: log}
	goavpipe.InitIOHandler(opener, &xc.FileOutputOpener{Dir: renderDir})
	setFastEncodeParams(params, true)
	params.Events = log.Source(0)
	require.NoError(t, avpipe.Xc(params))
	assert.GreaterOrEqual(t, renders.Load(), int32(4), "teams, period, two scores")
	renderEvents := log.Events(goavpipe.KindOverlay)
	last := renderEvents[len(renderEvents)-1].(goavpipe.OverlayEvent)
	final := map[string]any{}
	for _, key := range stamp.BoardKeys {
		if v, ok := stamper.Keys()[key]; ok {
			final[key] = v
		}
	}
	assert.Equal(t, 2, final["score_home"])
	assert.Equal(t, stamp.StateHash(final), last.Slots["board"].Image.Hash, "the board as the feed left it")

	// And the rendered run equals a static run with the same events and pictures
	assets := map[string][]byte{}
	for _, e := range renderEvents {
		if ref := e.(goavpipe.OverlayEvent).Slots["board"].Image; ref != nil {
			b, status, err := log.Source(0).Asset(ref.Hash)
			require.NoError(t, err)
			require.Equal(t, goavpipe.StatusReady, status)
			assets[ref.Hash] = b
		}
	}
	renderStaticDir := path.Join(outDir, "render-static")
	setupOutDir(t, renderStaticDir)
	goavpipe.InitIOHandler(&ancInputOpener{}, &xc.FileOutputOpener{Dir: renderStaticDir})
	params.Events = goavpipe.StaticSource(renderEvents, assets)
	require.NoError(t, avpipe.Xc(params))
	assertSameMedia(t, renderDir, renderStaticDir)
}

// boardPNG stands in for the template renderer: a bar whose colour depends on the state, so different boards are
// different pictures.
func boardPNG(t *testing.T, state map[string]any) []byte {
	t.Helper()
	sum := sha256.Sum256([]byte(fmt.Sprint(state["score_home"], state["score_away"], state["period"], state["home"])))
	img := image.NewNRGBA(image.Rect(0, 0, 512, 128))
	c := color.NRGBA{sum[0], sum[1], sum[2], 200}
	for y := 0; y < 128; y++ {
		for x := 0; x < 512; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}
