# Augmentors

The first ABR implementation is described in
[ABR augmentation instructions](AUGMENTORS.md), including elvxc flags, the Go callback
contract, input-PTS anchors, supported formats, and 30-second live-part tests.

## Run elvxc with the provider's metadata directory

Use the same JSON/raw metadata directory supplied to `tgi-metadata-provider`.
elvxc reads that directory directly; generating a MADS file first is not required.

From the repository root, build against the patched FFmpeg installation:

```sh
export PKG_CONFIG_PATH="$FFMPEG_DIST/lib/pkgconfig:${PKG_CONFIG_PATH:-}"
go build -o bin/elvxc ./elvxc
```

For a 50 fps, 30-second live part starting at local PTS zero:

```sh
bin/elvxc transcode \
  --filename /path/to/live-part.mp4 \
  --format dash --xc-type video \
  --encoder libx264 --profile high --preset medium --crf 18 \
  --enc-width 1280 --enc-height 720 \
  --video-time-base 90000 --video-frame-duration-ts 1800 \
  --video-seg-duration-ts 180000 --seg-duration 2 \
  --force-keyint 100 \
  --start-pts 0 --start-segment 1 --start-frag-index 1 \
  --copy-packaging ats_ts \
  --augmentor tgi \
  --augment-metadata "$PWD/TST/Metadata" \
  --augment-fps 50/1 \
  --augment-library "$PWD/augmentors/tgi/libsfa_node.so" \
  --augment-creative 'PLACEMENT_NAME=/path/to/advert.png'
```

Replace the video path, advert path, and `PLACEMENT_NAME` with a placement name
from the JSON. Repeat `--augment-creative` for additional placements. Output goes
under `O/O<handle>/`. Actual rendering requires Linux x86-64/NVIDIA and a supported
progressive 8-bit I420 SDR part.

For CPU-only testing on macOS, build the no-op SmartFeed API library and run its
smoke test:

```sh
make -C augmentors/tgi/noop check
```

Use the same elvxc command with this library instead:

```sh
--augment-library "$PWD/augmentors/tgi/noop/libsfa_node_noop.dylib"
```

On Linux the filename is `libsfa_node_noop.so`. The augmentation boundary leaves
frames unchanged, while metadata callbacks, filters, encoding, and packaging still
run. No proprietary TGI library, CUDA, or GPU is needed for this mode; elvxc still
requires patched FFmpeg.

The one-frame smoke test accepts `--noop`, and the 30-second ABR integration test
accepts a `-noop` test flag:

```sh
augmentors/tgi/noop/sfa_augment_one_frame --noop
go test -race ./elvxc/cmd -run '^TestAugmentationLivePartABR$' -args -noop
```

See [the no-op README](tgi/noop/README.md) for details.

The example assumes metadata frame zero corresponds to recording frame zero.
If their input-PTS origins differ, add:

```sh
--augment-recording-input-pts RECORDING_FIRST_INPUT_PTS \
--augment-metadata-input-pts METADATA_FRAME_ZERO_INPUT_PTS
```

Both anchors use unwrapped 90 kHz ticks. For later parts, retain the regular ABR
job's start PTS and segment/fragment numbering parameters. The directory provider
passes through frames with missing JSON or masks, so an incomplete metadata
directory augments only frames with usable pairs.

## Approach

Add a generic augmentation stage to the existing `avpipe_xc` pipeline, with TGI
SmartFeed as its first implementation. Keep metadata transport, frame matching,
and renderer behavior separate so other augmentors can reuse the infrastructure.

All helper code lives under `augmentors/`. Code common to all augmentors stays at
the top level; TGI-specific code goes under `augmentors/tgi/`. Changes elsewhere
should be limited to public configuration, build wiring, and pipeline lifecycle
calls.

Use the infrastructure from `pd/overlay_channel`: nonblocking timed lookups,
per-job timeline views, bounded waits, cancellation, and Go/C ownership patterns.
Augmentation requires exact-frame metadata rather than the overlay's held-state
semantics. The existing vertical reader is separate from `EventSource`; migrating
it to a common timed channel is related work, not a prerequisite for TGI.

Support both live ingest, which creates mezzanine live parts, and ABR egress from
those parts. ABR is the primary use case. Preserve the existing Go entry points
and media I/O callbacks.

## Implementation steps

### 1. Define module boundaries and directory layout

Proposed layout:

```text
augmentors/
    augmentor.h          Generic renderer interface
    augmentor.c          Registration, dispatch, lifecycle
    stream.go            Common data-stream reader/framing
    timeline.go          Frame identification and timeline mapping
    source.go            Indexed metadata lookup and readiness
    bridge.go            Go/C ownership and callback helpers
    frame.c              Common frame preparation and processing
    tests...

    tgi/
        adapter.go       TGI payload decoding and mask reconstruction
        tgi.c            SmartFeed API adapter
        tgi.h
        smartfeed_augmentor.h
        tests...
```

Filenames are provisional. Generic code must not understand TGI JSON, protobuf
fields, or placement masks. Define a build/package boundary that permits generic
dispatch without creating a Go import cycle with the TGI adapter. Use thin glue
in the root package where cgo requires it; keep helper implementations here.

**Completion:** responsibilities and dependency direction are agreed before
implementation.

### 2. Define the common frame identity

Identify a frame using a recording/program association, discontinuity identifier,
and presentation position. Preserve this identity before avpipe rewrites
timestamps.

Map MADS time specifications into that identity. For TGI frame offsets, use the
producer's rational frame rate and an explicit mapping onto the recording
timeline. Payload formats may differ, but frame identification is common.

Each job gets a view mapping its local timestamps to the recording timeline.
Ingest and ABR use the same identity model.

**Completion:** matching works across part boundaries, seeks, PTS wrap, and
discontinuities without relying on a job-local frame counter.

### 3. Implement the common data-stream reader

Put MADS framing in `augmentors/stream.go`:

- Handle partial reads, header validation, payload limits, and truncation.
- Deliver opaque payloads with type and frame identity.
- Skip unknown types according to the protocol's compatibility rules.
- Support cancellation and bounded buffering.

Select a payload adapter from configuration; the common header does not identify
which augmentor payload format it contains.

**Completion:** transport tests pass independently of TGI and FFmpeg.

### 4. Define metadata lookup semantics

Reuse the overlay channel's nonblocking lookup and lifecycle conventions, but give
augmentation an exact-frame lookup.

Distinguish:

- Frame metadata is ready.
- Metadata is not ready yet.
- Metadata is definitively absent.
- Stream has ended.
- Lookup failed.

Never hold the previous frame's augmentation payload. Program-level configuration
may persist until changed. Overlay and crop state can retain their own held-state
semantics without imposing them on augmentors.

Share timeline views and ownership patterns with overlay; keep augmentation
helpers under `augmentors/`.

**Completion:** late metadata, known gaps, EOF, and cancellation have explicit,
tested behavior.

### 5. Define the generic augmentor interface

Give every implementation the same conceptual operations:

```text
validate configuration
report input requirements
create instance
process one frame with its matching payload
report statistics
destroy instance
```

Normalize results into:

```text
modified
unchanged
failed with usable frame
damaged frame
```

Input requirements describe pixel format, color contract, memory location, and
ordering constraints. Allow an ordered list of augmentors, initially containing
only TGI.

**Completion:** the pipeline can invoke an augmentor without knowing any `sfa_*`
types.

### 6. Add public configuration and ownership

Extend `XcParams` with optional augmentation configuration and a metadata source.
Keep `Xc`, `XcInit`, `XcRun`, `XcCancel`, `XcFini`, and existing media callbacks
unchanged.

Specify ownership of sources, payload buffers, assets, renderer instances, and C
handles. Close sources on cancellation; release handles only after callbacks have
stopped.

Define missing-data policy: bounded wait followed by skip or fail. Define
renderer-error policy separately. A damaged buffer must never reach an encoder.

**Completion:** disabled augmentation adds no renderer dependency or metadata
activity, and every initialization failure cleans up correctly.

### 7. Implement the TGI payload adapter

Under `augmentors/tgi/`:

- Decode the existing TGI protobuf payload.
- Validate program format and timeline information.
- Reconstruct the processing-size GRAY8 mask from regions.
- Support raw and zlib masks with bounded decompression.
- Pass the JSON document unchanged.
- Preserve no-mask semantics.

Keep creative selection/configuration separate from frame metadata.

**Completion:** captured or synthetic MADS payloads produce validated TGI inputs
without running the GPU renderer.

### 8. Implement the encapsulated TGI renderer

Wrap ABI checking, library loading, creative preparation, `sfa_init`,
`sfa_augment`, statistics, and destruction inside the TGI module.

Use one instance per independent rendering sequence/configuration, called serially
in presentation order. Keep the library optional so ordinary jobs work without
it.

Retain a clean frame when the configured failure policy requires recovery from
`SFA_FRAME_DAMAGED`.

**Completion:** the existing one-frame smoke case works through the generic
interface.

### 9. Insert the stage into avpipe_xc

Establish this ordering:

```text
decode
  → preserve frame identity
  → required input normalization
  → augmentors
  → presentation filters
  → encode/package
```

Presentation filters include rotation, vertical crop, output scaling, fades,
watermarks, and overlay. TGI runs before these filters.

Route ordinary frames and decoder-drain frames through the same augmentation
helper. Preserve timestamps, frame properties, and buffer ownership. Restructure
the existing filter builder as needed so separate deinterlace, rotation, and
watermark branches do not silently omit enabled stages.

Start with progressive SDR input. Explicitly reject unsupported combinations
until their semantics are defined.

**Completion:** a normal Go transcode call produces augmented output through the
existing callbacks.

### 10. Resolve preprocessing compatibility

Add support incrementally for inputs needing conversion:

- Host-memory download for hardware frames.
- I420/range/color conversion.
- Explicit HDR-to-SDR handling if required; changing color tags alone is not a
  conversion.
- Deinterlacing aligned with the sequence TGI analyzed.

For frame-doubling deinterlacing, establish metadata identity for each progressive
output frame. Do not implicitly reuse one payload for both fields.

The preferred contract is that TGI metadata describes the normalized, full-frame
image before presentation crop and output scaling. If analysis used a different
orientation or normalization, rendering must explicitly account for it.

Preserve the overlay branch's fade-before-overlay behavior unless the requested
fade is intended to affect the complete composition, in which case it follows
overlay.

**Completion:** every accepted input has a defined rendering image and metadata
coordinate system.

### 11. Wire ingest and ABR metadata persistence

Default ingest to clean mezzanine parts plus persisted augmentation metadata.
Allow optional ingest rendering.

```text
UDP/RTP input
  → demux/decode
  → frame identity and required normalization
  → optional augmentation and presentation filters
  → mezzanine encode/package
  → live parts through existing callbacks

Metadata inputs
  → timeline mapping
  → indexed metadata and assets associated with the recording
```

Associate parts with timeline mapping, discontinuities, metadata completeness,
asset versions, and effects already baked into the pixels. ABR jobs load the
appropriate metadata window and preceding program/event state. Media availability
and metadata completeness are separate readiness conditions.

Record ingest-applied augmentation and overlay configuration so egress does not
accidentally apply them twice. Packet-copy ingest cannot augment pixels; enabling
augmentation requires a decoded/re-encoded video path.

Define TGI continuity across jobs. Continuous rendering preserves temporal state;
independent segment rendering needs a verified replay/reset strategy. The current
SmartFeed API exposes no state checkpoint, so do not assume a fixed preroll is
sufficient.

**Completion:** ingest and ABR can both augment, with protection against accidental
double application and a defined policy for part boundaries.

### 12. Add shared frame production and caching

Establish correctness without caching first. Then expose two internal boundaries:

```text
decode and required normalization
  → TGI result                         [augmentation cache boundary]
  → presentation geometry and effects
  → composed-frame result              [composition cache boundary]
       ├→ top rendition encoder/package
       ├→ lower rendition scale → encoder/package
       └→ lower rendition scale → encoder/package
```

Cache composed frames for renditions sharing the same presentation. Use the
earlier augmentation result when sharing across different crops or overlays.
Landscape and vertical output generally require separate compositions; creative,
language, overlay, and personalization differences also define separate variants.

Cache frames before encoding, rather than decoding the encoded top rendition as
an intermediate. Select a shared working resolution and frame rate sufficient
for the renditions consuming it.

Give the producer an independent lifecycle so whichever rendition arrives first
can start it. Define:

- Variant keys covering source interval/discontinuity, metadata and asset
  versions, creative selection, renderer configuration, normalization, geometry,
  working resolution, and frame rate.
- Joining concurrent requests to one producer.
- Immutable published frames and independent consumer references.
- Bounded retention, slow-consumer behavior, and eviction/reconstruction policy.
- Cancellation that detaches one consumer without stopping other consumers.
- A consistent identity for results produced after metadata timeouts.

An in-process cache serves colocated jobs. Sharing across processes or hosts needs
an additional storage/service design.

Tightly packed 1080p60 I420 requires approximately 187 MB per second before
allocation overhead. Evaluate a short rolling cache before retaining whole
mezzanine parts in RAM.

**Completion:** matching lower renditions scale and encode shared frames without
rerunning TGI or overlay.

### 13. Validate and roll out in stages

Validate disabled behavior, exact-frame matching, masks, callback parity,
cancellation, flush handling, part boundaries, renderer failures, and cache reuse.

Roll out in this order:

1. Single ABR job on progressive SDR parts.
2. Live metadata arrival and persisted replay.
3. Optional ingest augmentation.
4. Shared ABR frame cache.
5. Additional input formats and augmentors.

Each stage should be independently usable before proceeding to the next.
