# ABR augmentation

The augmentation stage runs on decoded video:
- before presentation filters
- before encoder timestamp changes

It is designed to run in the ABR stage:
- input is a content 'part' (live or VOD)
- output is ABR segments

The augmentation stage is modular - current backend is TGI SmartFeed.

## elvxc support

### Build

```sh
export PKG_CONFIG_PATH="$FFMPEG_DIST/lib/pkgconfig:${PKG_CONFIG_PATH:-}"
go build -o bin/elvxc ./elvxc
```

The augmentor shared library is loaded only when enabled
- SmartFeed augmentation requires Linux x86-64 and NVIDIA
- there is a "no op" version for testing without NVIDIA

#### CPU-only

`make -C augmentors/tgi/noop check`,

Library selector:

`--augment-library "$PWD/augmentors/tgi/noop/libsfa_node_noop.dylib"` in the normal
elvxc command. On Linux use `libsfa_node_noop.so`. Metadata processing remains
enabled; the library returns unchanged frames. See [tgi/noop/README.md](tgi/noop/README.md).

#### elvxc example: a 30-second live part

Use an actual live or VOD part - start at PTS 0.
Metadata filenames represent the frame numbers produced by the augmetation analyzer (N.json, N.raw)

```sh
bin/elvxc transcode \
  --filename /path/to/live-part.mp4 \
  --format dash --xc-type video --encoder libx264 --profile high \
  --preset medium --crf 18 --enc-width 1280 --enc-height 720 \
  --video-time-base 90000 --video-frame-duration-ts 1800 \
  --video-seg-duration-ts 180000 --seg-duration 2 --force-keyint 100 \
  --start-pts 2700000 --start-segment 16 --start-frag-index 151 \
  --copy-packaging ats_ts \
  --augmentor tgi --augment-metadata /path/to/metadata \
  --augment-fps 50/1 --augment-library /path/to/libsfa_node.so \
  --augment-creative CourtSide=/path/to/advert.png \
  --augment-recording-input-pts 9000000 \
  --augment-metadata-input-pts 9000000
```

Augmentation options:

- `--augment-creative Placement=image.png`, repeatable; PNG/JPEG images are decoded
  to straight-alpha BGRA at initialization.
- `--augment-cuda-device -1`: current device, or an explicit device ordinal.
- `--augment-wait-ms 1000`: maximum wait when a source answers "not yet".
- `--augment-fail-on-missing`: fail on an absent frame document instead of pass-through.

## Timestamp mapping

The callback receives `augmentors.Position.PTS90k` - this is the recording PTS in recording timebase.
(recording PTS starts at 0).

```text
query = decoded PTS (local to the part) converted to timescale 90,000
      + StartPts converted to timescale 90,000
```

The metadata directory source maps this query to the metadata frame timeline:

```text
producer ticks = query + recording_input_pts - metadata_input_pts
frame index = round(producer ticks * fps_num / (90000 * fps_den))
```

Both inputs use unwrapped PTS as follows:
- `recording_input_pts` is the input PTS saved for recording frame zero.
- `metadata_input_pts` is the input PTS corresponding to producer metadata frame zero.


## Content Fabric / Go integration

`goavpipe.XcParams` uses the following:

```go
Augmentation       *augmentors.Config
AugmentationSource augmentors.Source
```

The source interface is independent of the specific augmentor:

```go
type Source interface {
    At(augmentors.Position) (*augmentors.Metadata, augmentors.Status, error)
    Close() error
}
```

Status values are: `Available`, `Absent`, and `NotYet`.

TGI augmentor:
- return exact-frame JSON and a processing-sized GRAY8 mask, or nil mask when none exists.
- set `Config.Kind` to `tgi`, supply library path, frame rate, CUDA device and decoded
creative images. 
- for local images use `tgi.LoadCreative`

## Limitations / Notes

- Only progressive, limited-range 8-bit I420 BT.709 SDR parts
  (other formats require implementing explicit normalization)
- Incompatible with: timestamp rewriting, deinterlacing, bypass, HDR/Dolby Vision, multiview
- TGI frame processing and directory lookup are serial

## Verification

```sh
go test -race ./augmentors/...
go test -race . -run '^TestAugmentation'
go test -race ./elvxc/cmd -run '^TestAugmentationLivePartABR$'

# Use the CPU-only no-op API and compare all segments with augmentation disabled.
go test -race ./elvxc/cmd -run '^TestAugmentationLivePartABR$' -args -noop
```
