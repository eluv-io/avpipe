package tgi

import (
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"

	"github.com/eluv-io/avpipe/augmentors"
)

// DirectorySource is a completed-part provider. N.json/N.raw retain original
// producer indices; missing documents/masks are never replaced by older data.
// Reads are local. Content Fabric should instead preload/index metadata and
// implement augmentors.Source with nonblocking lookups over its stored parts.
type DirectorySource struct {
	Directory string
	Timeline  augmentors.Timeline
	closed    atomic.Bool
}

func NewDirectorySource(directory string, timeline augmentors.Timeline) (*DirectorySource, error) {
	if err := timeline.Rate.Validate(); err != nil {
		return nil, err
	}
	info, err := os.Stat(directory)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("metadata path is not a directory")
	}
	return &DirectorySource{Directory: directory, Timeline: timeline}, nil
}

func readMetadataFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		return nil, fmt.Errorf("metadata file %s exceeds limit", path)
	}
	return b, err
}

func (s *DirectorySource) At(position augmentors.Position) (*augmentors.Metadata, augmentors.Status, error) {
	if s.closed.Load() {
		return nil, augmentors.Absent, fmt.Errorf("metadata source is closed")
	}
	n, valid, err := s.Timeline.Frame(position)
	if err != nil || !valid {
		return nil, augmentors.Absent, err
	}
	base := filepath.Join(s.Directory, strconv.FormatUint(n, 10))
	doc, err := readMetadataFile(base+".json", int64(augmentors.DefaultMaxPayload))
	if os.IsNotExist(err) {
		return nil, augmentors.Absent, nil
	}
	if err != nil {
		return nil, augmentors.Absent, err
	}
	var fields struct {
		Width   int   `json:"processingWidth"`
		Height  int   `json:"processingHeight"`
		HasMask *bool `json:"hasMask"`
	}
	if err := json.Unmarshal(doc, &fields); err != nil {
		return nil, augmentors.Absent, fmt.Errorf("frame %d JSON: %w", n, err)
	}
	if fields.Width <= 0 || fields.Height <= 0 || fields.Width > MaxMaskBytes/fields.Height {
		return nil, augmentors.Absent, fmt.Errorf("invalid processing dimensions for frame %d", n)
	}
	m := &augmentors.Metadata{Document: doc, Width: fields.Width, Height: fields.Height}
	// A document explicitly reporting no mask must not draw even if a raw file exists.
	if fields.HasMask != nil && !*fields.HasMask {
		return m, augmentors.Available, nil
	}
	mask, err := readMetadataFile(base+".raw", int64(MaxMaskBytes))
	if os.IsNotExist(err) {
		return m, augmentors.Available, nil
	}
	if err != nil {
		return nil, augmentors.Absent, err
	}
	if len(mask) != fields.Width*fields.Height {
		return nil, augmentors.Absent, fmt.Errorf("frame %d mask size %d, expected %d", n, len(mask), fields.Width*fields.Height)
	}
	m.Mask = mask
	return m, augmentors.Available, nil
}

func (s *DirectorySource) Close() error { s.closed.Store(true); return nil }

func LoadCreative(name, path string) (augmentors.Creative, error) {
	f, err := os.Open(path)
	if err != nil {
		return augmentors.Creative{}, err
	}
	defer f.Close()
	config, _, err := image.DecodeConfig(f)
	if err != nil {
		return augmentors.Creative{}, err
	}
	if config.Width <= 0 || config.Height <= 0 || config.Width > 16384 || config.Height > 16384 || int64(config.Width)*int64(config.Height)*4 > MaxMaskBytes {
		return augmentors.Creative{}, fmt.Errorf("creative image is too large")
	}
	if _, err = f.Seek(0, 0); err != nil {
		return augmentors.Creative{}, err
	}
	im, _, err := image.Decode(f)
	if err != nil {
		return augmentors.Creative{}, err
	}
	b := im.Bounds()
	c := augmentors.Creative{Name: name, Width: b.Dx(), Height: b.Dy(), BGRA: make([]byte, b.Dx()*b.Dy()*4)}
	for y := 0; y < c.Height; y++ {
		for x := 0; x < c.Width; x++ {
			// NRGBA conversion preserves straight alpha for SmartFeed.
			v := color.NRGBAModel.Convert(im.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			i := (y*c.Width + x) * 4
			c.BGRA[i], c.BGRA[i+1], c.BGRA[i+2], c.BGRA[i+3] = v.B, v.G, v.R, v.A
		}
	}
	return c, nil
}
