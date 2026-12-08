package cmd

import (
	"fmt"
	"strings"

	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/tgi"
	"github.com/eluv-io/avpipe/augmentors/tgi/sample"
	"github.com/eluv-io/avpipe/goavpipe"
	"github.com/spf13/cobra"
)

func augmentationFlags(cmd *cobra.Command) {
	f := cmd.PersistentFlags()
	f.String("augmentor", "", "augmentation backend: tgi")
	f.String("augment-metadata", "", "directory containing original-index N.json/N.raw metadata")
	f.String("augment-fps", "", "metadata producer rate, e.g. 50/1 or 60000/1001")
	f.String("augment-library", "augmentors/tgi/libsfa_node.so", "path to the augmentor shared library")
	f.StringArray("augment-creative", nil, "Placement=image.png (repeatable)")
	f.Int("augment-cuda-device", -1, "augmentor CUDA device (-1 selects current device)")
	f.Int64("augment-recording-input-pts", 0, "unwrapped input PTS of recording frame zero, in 90 kHz ticks")
	f.Int64("augment-metadata-input-pts", 0, "unwrapped input PTS of metadata frame zero, in 90 kHz ticks")
	f.Int("augment-wait-ms", 1000, "maximum wait for not-yet-available augmentation metadata")
	f.Bool("augment-fail-on-missing", false, "fail instead of passing through frames with no metadata")
}

// The CLI only wires configuration. Directory parsing and timeline lookup remain
// in augmentors/tgi; Content Fabric supplies its own augmentors.Source instead.
func configureAugmentation(cmd *cobra.Command, params *goavpipe.XcParams) (func() (augmentors.Source, error), error) {
	f := cmd.Flags()
	kind, _ := f.GetString("augmentor")
	directory, _ := f.GetString("augment-metadata")
	if kind == "" {
		for _, name := range []string{"augment-metadata", "augment-fps", "augment-library", "augment-creative", "augment-cuda-device", "augment-recording-input-pts", "augment-metadata-input-pts", "augment-wait-ms", "augment-fail-on-missing"} {
			if f.Changed(name) {
				return nil, fmt.Errorf("--%s requires --augmentor tgi", name)
			}
		}
		return nil, nil
	}
	if kind != "tgi" || directory == "" {
		return nil, fmt.Errorf("use --augmentor tgi with --augment-metadata DIR")
	}
	fps, _ := f.GetString("augment-fps")
	rate, err := sample.ParseFrameRate(fps)
	if err != nil {
		return nil, fmt.Errorf("--augment-fps: %w", err)
	}
	library, _ := f.GetString("augment-library")
	device, _ := f.GetInt("augment-cuda-device")
	wait, _ := f.GetInt("augment-wait-ms")
	fail, _ := f.GetBool("augment-fail-on-missing")
	config := &augmentors.Config{Kind: kind, Library: library, Rate: rate, CUDADevice: device, WaitMS: wait, FailOnMissing: fail}
	images, _ := f.GetStringArray("augment-creative")
	for _, value := range images {
		name, path, ok := strings.Cut(value, "=")
		if !ok || name == "" || path == "" {
			return nil, fmt.Errorf("--augment-creative requires Placement=image.png")
		}
		creative, err := tgi.LoadCreative(name, path)
		if err != nil {
			return nil, fmt.Errorf("creative %s: %w", name, err)
		}
		config.Creatives = append(config.Creatives, creative)
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	recordingPTS, _ := f.GetInt64("augment-recording-input-pts")
	metadataPTS, _ := f.GetInt64("augment-metadata-input-pts")
	timeline := augmentors.Timeline{Rate: rate, RecordingInputPTS90k: recordingPTS, MetadataInputPTS90k: metadataPTS}
	// Validate before any jobs start; each job receives its own closeable view.
	view, err := tgi.NewDirectorySource(directory, timeline)
	if err != nil {
		return nil, err
	}
	view.Close()
	params.Augmentation = config
	return func() (augmentors.Source, error) { return tgi.NewDirectorySource(directory, timeline) }, nil
}
