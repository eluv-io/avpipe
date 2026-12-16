package cmd

import (
	"encoding/json"
	"fmt"
	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/tgi"
	"github.com/eluv-io/avpipe/goavpipe"
	"github.com/spf13/cobra"
	"io"
	"os"
	"path/filepath"
)

func augmentationFlags(cmd *cobra.Command) {
	cmd.PersistentFlags().String("augmentor", "", "augmentor JSON configuration file")
}

// The CLI resolves local paths and supplies one immutable MADS reference. Fabric
// uses the same Config JSON and can supply its own ReferenceSource to xc params.
type augmentationSetup struct {
	Source   func() (augmentors.Source, error)
	Recorder *augmentors.SyncRecorder
}

func configureAugmentation(cmd *cobra.Command, params *goavpipe.XcParams) (*augmentationSetup, error) {
	path, _ := cmd.Flags().GetString("augmentor")
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var config augmentors.Config
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&config); err != nil {
		return nil, fmt.Errorf("augmentor JSON: %w", err)
	}
	var extra any
	if err = decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("augmentor JSON must contain one object")
	}
	if config.Kind != "tgi" || config.TGI == nil {
		return nil, fmt.Errorf("augmentor JSON requires type tgi and a tgi object")
	}
	if config.TGI.Mode == "" {
		config.TGI.Mode = "sync_render"
	}
	if config.TGI.Mode != "sync_render" && config.TGI.Mode != "sync" && config.TGI.Mode != "render" {
		return nil, fmt.Errorf("tgi.mode must be sync_render, sync, or render")
	}
	if config.TGI.Metadata == "" {
		return nil, fmt.Errorf("tgi.metadata must name one binary MADS file")
	}
	if config.TGI.SyncMode == "" {
		config.TGI.SyncMode = "continuous"
	}
	if config.TGI.SyncMode != "once" && config.TGI.SyncMode != "continuous" {
		return nil, fmt.Errorf("tgi.sync_mode must be continuous or once")
	}
	base, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	resolve := func(name string) string {
		if name == "" || filepath.IsAbs(name) {
			return name
		}
		return filepath.Join(base, name)
	}
	config.TGI.Metadata = resolve(config.TGI.Metadata)
	config.TGI.Library = resolve(config.TGI.Library)
	config.TGI.SyncInput = resolve(config.TGI.SyncInput)
	config.TGI.SyncOutput = resolve(config.TGI.SyncOutput)
	if config.TGI.Mode == "render" {
		if config.TGI.SyncInput != "" {
			input, err := os.Open(config.TGI.SyncInput)
			if err != nil {
				return nil, err
			}
			var state augmentors.SyncInfo
			decodeErr := json.NewDecoder(input).Decode(&state)
			closeErr := input.Close()
			if decodeErr != nil {
				return nil, decodeErr
			}
			if closeErr != nil {
				return nil, closeErr
			}
			config.TGI.SyncInfo = &state
		}
		if config.TGI.SyncInfo != nil && config.TGI.Part == nil {
			for _, part := range config.TGI.SyncInfo.Parts {
				if part.Name == filepath.Base(params.Url) {
					p := part
					config.TGI.Part = &p
					break
				}
			}
		}
	}
	if config.TGI.Mode == "render" && config.TGI.SyncInfo != nil && config.TGI.Part == nil {
		return nil, fmt.Errorf("no timing entry for part %q; supply tgi.part explicitly if the file was renamed", filepath.Base(params.Url))
	}
	var recorder *augmentors.SyncRecorder
	if config.TGI.Mode == "sync" {
		if config.TGI.SyncOutput == "" {
			return nil, fmt.Errorf("sync mode requires tgi.sync_output")
		}
		threads, _ := cmd.Flags().GetInt32("threads")
		if threads > 1 {
			return nil, fmt.Errorf("sync file output requires --threads 1")
		}
		if params.Format != "fmp4-segment" {
			return nil, fmt.Errorf("sync ingest requires --format fmp4-segment")
		}
		for _, input := range []string{path, config.TGI.Metadata, params.Url, config.TGI.Library} {
			output, _ := filepath.Abs(config.TGI.SyncOutput)
			candidate, _ := filepath.Abs(input)
			if input != "" && output == candidate {
				return nil, fmt.Errorf("sync_output would overwrite input %s", input)
			}
		}
		recorder = augmentors.NewSyncRecorder(config.TGI.SyncOutput)
		config.OnSync = recorder.OnSync
	}
	for name, path := range config.TGI.Creatives {
		config.TGI.Creatives[name] = resolve(path)
	}
	metadata, err := os.Open(config.TGI.Metadata)
	if err != nil {
		return nil, err
	}
	reference, readErr := tgi.ReadReference(metadata, config.TGI.SyncMode == "once" || config.TGI.Mode == "sync" || config.TGI.Mode == "render")
	closeErr := metadata.Close()
	if readErr != nil {
		return nil, fmt.Errorf("MADS reference: %w", readErr)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	prepared, err := tgi.PrepareConfig(&config, reference.FrameRate())
	if err != nil {
		return nil, err
	}
	log.Info("Augmentor metadata loaded", "type", config.Kind, "frames", reference.Len(), "rate", fmt.Sprintf("%d/%d", reference.FrameRate().Num, reference.FrameRate().Den), "mode", prepared.TGI.Mode, "sync_mode", config.TGI.SyncMode)
	params.Augmentation = prepared
	return &augmentationSetup{Source: func() (augmentors.Source, error) { return reference.Source(), nil }, Recorder: recorder}, nil
}
