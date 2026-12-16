package avpipe

import (
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/goavpipe"
)

type augmentationLifecycleSource struct{ closed atomic.Int32 }

func (s *augmentationLifecycleSource) At(augmentors.Position) (*augmentors.Metadata, augmentors.Status, error) {
	return nil, augmentors.Absent, nil
}
func (s *augmentationLifecycleSource) Close() error { s.closed.Add(1); return nil }

func augmentationLifecycleParams(url string, s *augmentationLifecycleSource) *goavpipe.XcParams {
	p := goavpipe.NewXcParams()
	p.Url = url
	p.Format = "mp4"
	p.XcType = goavpipe.XcVideo
	p.Augmentation = &augmentors.Config{Kind: "tgi", Library: "not-loaded-before-run.so", Rate: augmentors.FrameRate{Num: 50, Den: 1}, Creatives: []augmentors.Creative{{Name: "CourtSide", Width: 1, Height: 1, BGRA: []byte{0, 0, 255, 255}}}}
	p.AugmentationSource = s
	return p
}

func TestAugmentationLifecycleCancelBeforeRun(t *testing.T) {
	url := "test://augmentation/cancel-before-run"
	goavpipe.InitUrlIOHandler(url, &xcJobTestInputOpener{}, &xcJobTestOutputOpener{})
	t.Cleanup(func() { goavpipe.Globals.RemoveURLHandlers(url) })
	s := new(augmentationLifecycleSource)
	h, err := XcInit(augmentationLifecycleParams(url, s))
	if err != nil {
		t.Fatal(err)
	}
	defer XcFini(h)
	if err := XcCancel(h); err != nil {
		t.Fatal(err)
	}
	if err := XcRun(h); err != EAV_CANCELLED {
		t.Fatalf("run after cancel: %v", err)
	}
	if err := XcFini(h); err != nil {
		t.Fatal(err)
	}
	if s.closed.Load() != 1 {
		t.Fatalf("source closed %d times", s.closed.Load())
	}
}

func TestAugmentationInitFailureReleasesSource(t *testing.T) {
	url := "test://augmentation/init-failure"
	goavpipe.InitUrlIOHandler(url, &xcJobTestInputOpener{}, &xcJobTestOutputOpener{})
	t.Cleanup(func() { goavpipe.Globals.RemoveURLHandlers(url) })
	s := new(augmentationLifecycleSource)
	p := augmentationLifecycleParams(url, s)
	p.AudioIndex = make([]int32, MaxAudioMux+1)
	if _, err := XcInit(p); err == nil {
		t.Fatal("expected invalid audio configuration")
	}
	if s.closed.Load() != 1 {
		t.Fatalf("source closed %d times", s.closed.Load())
	}
}

type augmentationReferenceLifecycleSource struct{ augmentationLifecycleSource }

func (s *augmentationReferenceLifecycleSource) FrameRate() augmentors.FrameRate {
	return augmentors.FrameRate{Num: 25, Den: 1}
}
func (s *augmentationReferenceLifecycleSource) Query(augmentors.Request) (*augmentors.Metadata, augmentors.Status, error) {
	return nil, augmentors.Absent, nil
}

func TestAugmentationJSONObjectWithFabricSource(t *testing.T) {
	// No local metadata file or creative file is needed when the application
	// supplies its own reference source and decoded assets.
	var config augmentors.Config
	if err := json.Unmarshal([]byte(`{"type":"tgi","tgi":{"library":"not-loaded-before-run.so","sync_mode":"once"}}`), &config); err != nil {
		t.Fatal(err)
	}
	config.Creatives = []augmentors.Creative{{Name: "CourtSide", Width: 1, Height: 1, BGRA: []byte{0, 0, 255, 255}}}
	source := new(augmentationReferenceLifecycleSource)
	params := goavpipe.NewXcParams()
	params.Augmentation = &config
	params.AugmentationSource = source
	handle, err := newAugmentation(params)
	if err != nil {
		t.Fatal(err)
	}
	handle.Cancel()
	handle.Release()
	if source.closed.Load() != 1 {
		t.Fatal("source lifetime was not retained by job")
	}
	if config.Rate.Num != 0 {
		t.Fatal("preparing a job mutated caller configuration")
	}
}
