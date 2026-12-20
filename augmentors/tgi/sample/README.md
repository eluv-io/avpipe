# Live TGI synchronization and rendering sample

For metadata generation, inspection, and paced HTTP upload, see the companion
[metadata provider tool and sample](../metadata-provider/README.md).

One Go executable replays a video source and stored MADS parts as live inputs,
finds their correspondence with TGI's syncer, and renders a video MP4. The
manifest is **plain text, one metadata part path per line, in chronological
order**. It is not Fabric's JSON metadata manifest.

Go owns metadata parsing, arrival pacing, the rolling metadata cache, creative
loading, cancellation, and CSV tracing. The native C pipeline follows avpipe's
processing order: FFmpeg demux/decode, sync, augmentation, filters, encode/mux.
Video pixels remain in C. All SDK operations, including initialization and
shutdown, run on one locked OS thread. Synchronizer and renderer are loaded
from the same library.

## Build

Requires Go, cgo, and FFmpeg development packages (`libavformat`, `libavcodec`,
`libavutil`, `libavfilter`) with a `libx264` encoder. No FFmpeg executable is used
by the sample. Set pkg-config to the FFmpeg installation used for avpipe:

```sh
export PKG_CONFIG_PATH="$HOME/.local/lib/pkgconfig"
go build -o bin/tgi-sample ./augmentors/tgi/sample
# Or: make -C augmentors/tgi
```

Actual rendering requires the Linux x86-64/NVIDIA TGI **ABI 2** library containing
both `sfa_syncer_*` and renderer symbols. Pass it with `--library`. The matching
vendor headers from `smartfeed-augmentor-node-v0.1.5-26-g1157e5bc2a` are under
`../sdk/`, shared with avpipe xc. The library is loaded at runtime, so it is
not required to compile. The production avpipe renderer currently has its own
SDK interface. The existing renderer-only no-op library does not implement this
sample's syncer API.

## Manifest and run

For a manifest at `/data/nba/metadata.txt`:

```text
# Paths may be absolute or relative to this manifest's directory.
parts/hqt_C9YjuQN1WQ1ZCfRD4mKt1AbDn2AsRyBSduQRZQJ8.bin
parts/hqt_CRM2v7JhKgxTnoLfyXHu1UQt4PEaAuo85Gx1agU3.bin
```

Names are used exactly as written: an extension is not required or appended.
Spaces inside a path are supported without quotes. Blank lines and lines
starting with `#` are ignored. Each part must begin with MADS program data.
Repeated program headers do not restart arrival numbering. Use the order from
Fabric's `data_streams.augmentor_tgi.parts` array; opaque hash names do not sort
chronologically.

```sh
bin/tgi-sample \
  --video /data/nba/nba-iq__3WAFLFgmZ4RneMphtQfb23ryEFRr-trimmed.ts \
  --metadata-manifest /data/nba/metadata.txt \
  --library /opt/tgi/libsfa_node.so \
  --creative LeftTop=/data/creatives/NBA_Oreo.png \
  --creative MidBottomLeft=/data/creatives/NBA_Oreo.png \
  --creative MidTopRight=/data/creatives/NBA_Oreo.png \
  --creative RightBottom=/data/creatives/NBA_Oreo.png \
  --output /tmp/nba-rendered.mp4 \
  --video-delay 1s \
  --duration 60s \
  --trace /tmp/nba-frames.csv
```

`--duration` defaults to the end of the video. Source video must be progressive,
limited-range 8-bit I420 BT.709 SDR with even dimensions. Video and metadata frame
rates must match. Output contains H.264 video in fragmented MP4, starts at PTS
zero, and is available while processing. Audio is not included.

## Live behavior

Both inputs use one monotonic clock established after initialization:

- Video packets are submitted for decoding at their original DTS spacing,
  relative to the first video packet, plus `--video-delay` (default `1s`). Packet
  PTS is used when DTS is absent, with a frame-rate fallback for missing timing.
- Metadata arrives one complete frame record at a time at the MADS program's
  rational frame rate, plus `--metadata-delay` (default `0s`). This is a simulated
  arrival cadence, not a reconstruction of the original network arrival times.
- Arrival pacing uses **record order**, independently of the header Time value.
  A first frame labelled `347052` arrives immediately; it does not cause a
  96-minute wait. Continuous mode permits duplicate header times. The original header time
  is preserved for tracing.
- Records get opaque keys such as `p0-r0`, `p0-r1`, `p1-r0`. Metadata is supplied
  through `sfa_syncer_push_document` by the video worker when it becomes available.
  The reader goroutine never calls the SDK or preloads the complete data set.
- `--sync-mode continuous` (default): every decoded, unmodified picture goes
  through `sfa_syncer_push_frame` with its decoded PTS converted to frames. The
  SDK's returned **document key** selects the JSON and mask; later offset changes
  take effect automatically.
- `--sync-mode once`: use the same acquisition phase until an accepted SDK match
  identifies metadata present in the cache. Anchor that video's frame number to
  the matched MADS frame index, then destroy the syncer. Subsequent selection is
  `metadata_anchor + (video_frame - video_anchor)`, using PTS-derived video frame
  numbers. The SDK's numeric offset is diagnostic; the actual matched MADS entry
  establishes the anchor. Both anchor indices and the document key are logged.
- Once mode requires strictly increasing MADS frame indices across parts.
  `frame_number` supplies the index directly; `frame_offset` is converted from
  nanoseconds using the program's rational rate. Missing indices are allowed;
  duplicate/backward indices fail with an error. Both modes pace metadata by
  record order. Once mode does not correct drift or verify later fingerprints.
  A repeated/backward decoded frame number restarts acquisition; backward packet
  DTS remains an unsupported discontinuity and stops the sample.
- Before acquisition (`NO_OFFSET`), the original picture goes to the output.
  Neither mode adjusts the video frame number supplied to the SDK.
- Missing keys or documents pass the picture through. Previous frame metadata
  is never held over. A positive video delay gives metadata time to arrive;
  synchronization cannot render an already-output picture retroactively.
- JSON and compressed masks stay in a rolling cache, default `60s` and `256 MiB`.
  Only selected masks are reconstructed. Adjust with `--metadata-cache` and
  `--metadata-cache-mib`. Time or byte limits may evict pending/selected metadata;
  evictions and missing metadata are reported. SDK keys are retained for at most
  30 minutes, which is also the maximum host cache window.
- `--filter` (default `null`) runs after augmentation, e.g. `--filter scale=1280:720`.
  `--preset` and `--crf` control libx264; defaults are `medium` and `18`.

A single first partial part may contain only 5.8 seconds. Use several consecutive
parts for acquisition and subsequent rendering: TGI reports roughly 12 seconds
of content to establish synchronization. JSON must contain the original
`timecode` and `frameHash`. Records with `isLive:false` or no placements can
exercise synchronization but will not show advertisements with the real library.

## Trace and diagnostics

The CSV has one row per decoded picture: elapsed replay time, input PTS in 90 kHz,
host frame number, latest supplied document key, arrived-document count, sync
status and offset, selected key, lookup result, original MADS time spec/time,
augmentation status, placement count, and SDK call durations. Input PTS remains
unchanged in this trace even though output PTS starts at zero.

To compare modes, run the same command with `--sync-mode continuous` or
`--sync-mode once`, using separate output/trace paths. Once mode reports
`FIXED_OFFSET` in the CSV after acquisition, with `sync_us=0`; this is host
selection, not a newly verified SDK match. Rendering and fragmented MP4 output
are the same in both modes.

Progress is printed once per second and on every new offset. The final summary
includes frames, augmented/unmodified/unsynced frames, missing metadata,
documents accepted/unusable, and cache evictions. Ctrl-C cancels pacing and closes
the pipeline. Output is written directly to `--output` as fragmented MP4, with an
initialization segment followed by fragments of approximately two seconds of
video. Existing output is overwritten when the encoder output opens. Completed
fragments are flushed to disk during the run, so you can inspect or copy the file
before processing finishes. A player may need to reopen the growing file after
reaching its current end.

On cancellation or failure, the file and CSV are retained. Completed fragments
remain usable; the current incomplete fragment and buffered frames may be lost.
Normal completion flushes the remaining frames and final fragment. The sample
prints the output path at startup.

## Metadata conversion and tests

Use `AUGMENTOR_TGI_METADATA_PROVIDER/` to convert `N.json`/`N.raw` to MADS or parse
MADS summaries. Downloaded Fabric `.bin` parts already contain MADS and can be
listed directly in the text manifest.

```sh
go test -race ./augmentors/tgi/sample/...
```

Integration tests compile a clearly marked CPU test double of the ABI 2 API and
create a short TS with B-frames. They exercise live pacing, repeated MADS frame
labels, ordered part transitions, acquisition, offset changes, document-key
selection, fixed mapping with frame-number/frame-offset metadata and gaps,
rendering before scaling, decoder flush, cancellation, ABI failures,
and refusing to forward damaged frames. These tests require `cc`, `ffmpeg`, and
`ffprobe`. The test double does not implement TGI fingerprint matching or GPU
rendering; those need a real-library run on the target Linux node.
