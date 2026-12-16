# Augmentation in avpipe xc

For ingest-only synchronization followed by render-only ABR jobs, see
[tgi/TWO_STEP.md](tgi/TWO_STEP.md). The JSON `tgi.mode` selects `sync`, `render`,
or the combined `sync_render` path described below.

Augmentation runs on decoded video before presentation filters, scaling, and
encoder timestamp changes. The regular xc pipeline continues to handle input,
encoding, and ABR packaging. Both live UDP/RTP inputs and recorded parts can use
TGI fingerprint synchronization.

## elvxc configuration

Pass one augmentor option: `--augmentor /path/to/augmentor.json`.

```json
{
  "type": "tgi",
  "tgi": {
    "metadata": "reference.mads",
    "library": "libsfa_node.so",
    "sync_mode": "once",
    "cuda_device": -1,
    "creatives": {
      "CourtSide": "creatives/advert.png"
    }
  }
}
```

All relative paths resolve against the JSON file's directory. Creative mapping
keys match placement names in the TGI document (`Name_period`, then `Name`,
then `*` per the SDK); `CourtSide` above
is illustrative. PNG/JPEG assets are decoded at initialization. See
[tgi/augmentor.example.json](tgi/augmentor.example.json) for the four-placeholder
example. `sync_mode` defaults to `continuous`; omitted `cuda_device` selects -1.

`metadata` is **one binary MADS file**, not a metadata directory or manifest.
Its program supplies the frame rate. Consecutive binary parts can be concatenated
in chronological order, including their repeated program records:

```sh
cat parts/hqt_first.bin parts/hqt_second.bin > reference.mads
```

The file is loaded before xc starts. Compressed masks stay compressed until a
frame is selected. Each job has an independent document cursor over the shared
immutable reference. This initial file implementation retains the complete
reference in memory and does not simulate metadata arrival timing or evict it.
Use a finite reference that fits memory; TGI retains document keys for a
30-minute metadata window. EOF of the metadata file does not end live video.
Missing matches pass through unchanged.

## Build and live replay

Use the avpipe-patched FFmpeg installation:

```sh
export PKG_CONFIG_PATH="$FFMPEG_DIST/lib/pkgconfig:${PKG_CONFIG_PATH:-}"
go build -o bin/elvxc ./elvxc
```

The real TGI library must implement **ABI 2**, including both syncer and renderer,
and requires its supported Linux/NVIDIA environment. The library is loaded at
runtime; building elvxc does not require the proprietary library.

Example receiver for 60000/1001 fps metadata/video:

```sh
bin/elvxc transcode \
  --filename 'udp://127.0.0.1:9000?timeout=10000000' \
  --format dash --xc-type video --encoder libx264 --profile high \
  --preset medium --crf 18 --enc-width 1280 --enc-height 720 \
  --video-time-base 60000 --video-frame-duration-ts 1001 \
  --video-seg-duration-ts 120000 --seg-duration 2 --force-keyint 120 \
  --start-pts 0 --start-segment 1 --start-frag-index 1 \
  --copy-packaging ats_ts \
  --augmentor /path/to/augmentor.json
```

Start the receiver and allow metadata loading to finish, then use your replay
tool, or send the corresponding TS with:

```sh
ffmpeg -re -i source.ts -map 0:v:0 -c:v copy -f mpegts \
  'udp://127.0.0.1:9000?pkt_size=1316'
```

For a recorded part, replace `--filename` with its path and use the ordinary ABR
job's rate, `--start-pts`, segment number, and fragment number. Output goes to the
usual elvxc `O/O<handle>/` directory. These packaging parameters do not alter the
synchronization frame number.

## Synchronization and frame flow

```text
decode -> synchronize/select metadata -> render -> existing filters -> encoder
```

- **continuous:** supply original JSON documents to the syncer, match each
  original decoded frame, and select metadata by the returned opaque document
  key. Later accepted offset changes take effect automatically.
- **once:** acquire an accepted match whose metadata is available. Anchor the
  video's PTS-derived frame number to that document's MADS frame index and stop
  the syncer. Select later records using
  `metadata_anchor + (video_frame - video_anchor)`.
- Once mode accepts increasing `frame_number` values or `frame_offset` values
  converted to indices with the declared rational rate. Gaps remain gaps;
  duplicate or backward metadata indices fail initialization.
- Before acquisition, missing metadata, and renderer `UNMODIFIED` all preserve
  the frame for normal downstream processing. Renderer errors stop the job.
- Synchronization uses decoded source PTS in display order, before output PTS
  rewriting. It does not add the ABR output `start_pts` to that timeline.
- A repeated/backward video frame number invalidates a once-mode anchor and
  restarts acquisition. Positive gaps preserve index-based selection. Once mode
  does not perform periodic fingerprint verification or compensate for drift.

Accepted matches log the source PTS, video frame, SDK diagnostic offset, MADS
frame index, and document key. The stage prints frame/render/missing counters
when it closes. TGI's own matcher logs are forwarded with a `[tgi:...]` prefix.
Acquisition is asynchronous and can require a substantial video interval; earlier
output frames are not rendered retroactively.

Only progressive, limited-range 8-bit I420 BT.709 SDR inputs are supported.
Deinterlacing, timestamp rewriting through equal-frame-duration processing,
bypass, HDR/Dolby Vision, and multiview need further normalization/design work.

## Content Fabric / Go API

The same JSON object unmarshals into `augmentors.Config`:

```go
var config augmentors.Config
if err := json.Unmarshal(augmentorJSON, &config); err != nil {
    return err
}
params.Augmentation = &config
params.AugmentationSource = reference.Source()
```

For a finite MADS input, construct `reference` using
`tgi.ReadReference(reader, config.TGI.SyncMode == "once")`. A Fabric integration
can instead supply its own `augmentors.ReferenceSource` backed by data-stream
parts. That interface supplies a producer frame rate and serialized requests for
next document, document by key, document by frame index, and replay of retained
documents after a timeline reset. Next-document
requests return JSON without inflating masks; exact lookups return JSON and an
optional processing-sized GRAY8 mask, plus the original key and frame identity.
`Close` must safely unblock producers on cancellation. SDK calls stay on the
video's C worker; protobuf parsing remains in Go.

The Go xc entry point resolves TGI settings, takes the rate from the source, and
loads local creative mappings. Fabric can supply already decoded runtime
`Config.Creatives` from its asset cache. It need not use the JSON `metadata`
local-file path when it supplies its own source. Each xc job owns its source
view. No sample package is imported by avpipe or elvxc.

The existing known-timeline `Source.At(Position)` API remains available to Go
callers with a runtime Config and no TGI synchronization settings. That path
keeps the recording-relative PTS mapping for rebased live parts. The elvxc JSON
path uses the synchronized MADS source exclusively.

## Shared implementation and verification

- `augmentors/tgi/session.c`: shared SDK loading, synchronization modes, rendering,
  and counters, used by both xc and the Go sample.
- `augmentors/tgi/reference.go`: single-file MADS reference, compressed masks, and
  indexed source views.
- `augmentors/bridge/`: callback buffers, lifetime/cancellation, and anchor mapping.
- `augmentors/tgi/sdk/`: shared ABI 2 headers.

```sh
go test -race ./augmentors/...
go test -race . -run '^TestAugmentation'
go test -race ./elvxc/cmd -run 'TestAugmentation|TestAugmentorJSON'
# CPU no-op regression of known-timeline ABR jobs:
go test -race ./elvxc/cmd -run '^TestAugmentationLivePartABR$' -args -noop
```

Integration tests use an explicit CPU SDK test double, not real fingerprint
matching. They cover both modes through the CLI and actual local UDP replay,
metadata gaps, rendering before scaling, segment numbering, and output PTS.
Real fingerprint matching and GPU rendering still require a real-library run.
The CPU [no-op library](tgi/noop/README.md) supports ABI 2, returns unchanged
frames, and deliberately never claims a synchronization match.
