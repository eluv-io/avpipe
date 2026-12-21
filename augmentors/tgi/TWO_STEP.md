# Ingest synchronization, then ABR rendering

The xc API supports three TGI job modes in the augmentor JSON:

| `tgi.mode` | Video processing | SDK functions used |
|---|---|---|
| `sync` | Observe original decoded frames; publish mappings; preserve video | Syncer only, no renderer/GPU initialization |
| `render` | Select metadata using a published mapping and part timing; render before filters | Renderer only; no fingerprint matching |
| `sync_render` (default) | Match and render within the same job | Syncer + renderer |

`sync_mode` (`continuous` or `once`) applies to jobs that run the syncer. Ingest
normally uses continuous matching so accepted corrections can be published.
Both stages read one binary MADS file. There is no manifest in elvxc.

## 1. Ingest TS and save synchronization

Copy [ingest.example.json](ingest.example.json), set the MADS/library paths, and
choose `sync_output`. Paths are relative to that JSON file. No creatives or CUDA
device setting is needed for sync-only jobs. Use a recording-specific
`timeline_id`; if omitted, one is generated for the job.

Example for 60000/1001 fps, 30.03-second video parts:

```sh
bin/elvxc transcode \
  --filename 'udp://127.0.0.1:9000?timeout=10000000' \
  --format fmp4-segment --xc-type video --bypass \
  --video-time-base 60000 --video-frame-duration-ts 1001 \
  --video-seg-duration-ts 1801800 --seg-duration 30.03 --force-keyint 60 \
  --start-pts 0 --start-segment 1 --start-frag-index 1 \
  --copy-packaging ats_ts \
  --augmentor /path/to/ingest.json
```

Start the receiver, allow the MADS reference to load, then replay matching TS:

```sh
ffmpeg -re -i source.ts -map 0:v:0 -c:v copy -f mpegts \
  'udp://127.0.0.1:9000?pkt_size=1316'
```

With `--bypass`, packets follow the normal remux path. A parallel decoding
observation on the video worker supplies frames to the syncer; decoded pixels
are never rendered or sent to an encoder. Omitting `--bypass` uses the ordinary
transcode pipeline with synchronization before its filters. Keep frame timing
and geometry consistent with the reference and subsequent rendering.

The CLI requires `fmp4-segment`, one job (`--threads 1`), and no input start-time
seek for this first sync-file workflow. Ingest writes ordinary self-contained
fMP4 parts under `O/O<handle>/`.

`sync_output` is atomically updated on accepted mappings, confirmations, and
completed parts. The snapshot contains the following fields.

- `version`, `timeline_id`, producer `rate`, and timeline `epoch`;
- first decoded source presentation PTS, in unwrapped 90 kHz ticks;
- `last_changed` for the first match or a correction to the PTS-to-frame mapping
- `last_updated` for the most recent accepted document pairing
- mapping history with version, epoch, effective source PTS, matched source PTS,
  and matched MADS frame index
- completed part names and their source/local first presentation PTS pair.

Continuous sync reports a held offset at most once every ten seconds, and only
when the SDK supplies a document whose frame agrees with the mapping. This
confirms the pairing without claiming an independent fingerprint match. A
confirmation preserves the mapping version and effective PTS. Render jobs do
not expire a mapping based on its age.

Part timing is captured from actual muxer frame statistics and parsed fMP4 sample
timing, including composition offsets. It does not assume that parts start at
PTS zero. Reading part timing skips media payloads.

Let acquisition finish: inspect `mappings` for an accepted entry. No-op syncers
never claim a match, so they cannot produce an accepted mapping. Real TGI
acquisition needs original `timecode`/`frameHash` JSON and sufficient overlapping
video. UDP replay supplies the live cadence; a TS file can also be used as input,
but unpaced processing may finish before an asynchronous matcher acquires.

## 2. Render an ABR job from a part

Copy [render.example.json](render.example.json), set the same MADS file, the
saved `sync_input`, renderer library, and creative mappings. Use the actual
provider placement names (`Name_period`, `Name`, or `*`).

```sh
bin/elvxc transcode \
  --filename O/O1/fmp4-vsegment0-00001.mp4 \
  --format dash --xc-type video --encoder libx264 --profile high \
  --preset medium --crf 18 --enc-width 1280 --enc-height 720 \
  --video-time-base 60000 --video-frame-duration-ts 1001 \
  --video-seg-duration-ts 120000 --seg-duration 2 --force-keyint 120 \
  --start-pts 0 --start-segment 1 --start-frag-index 1 \
  --copy-packaging ats_ts \
  --augmentor /path/to/render.json
```

Use the actual generated part path. The CLI matches its basename to `parts` in
the sync file. If the part was renamed or comes from another store, supply the
corresponding timing explicitly in the render JSON:

```json
"part": {
  "source_pts90k": 123456789,
  "local_pts90k": 0,
  "epoch": 0
}
```

These are the same first presentation frame on the ingest source and stored
part timelines. Use real recorded values. The CLI rejects missing part timing,
wrong timeline IDs/rates, and sync files without any accepted mapping.

For each decoded frame, the renderer computes source time from that part anchor,
selects the mapping effective at that source PTS and epoch, and converts the
signed PTS difference to a MADS frame index using the rational rate. No syncer is
loaded or run. `start_pts` and ABR segment/fragment numbers remain packaging
parameters and are not used to identify metadata.

The initial mapping becomes effective at its accepted match, not retroactively.
Earlier frames and missing metadata pass through unchanged. `UNMODIFIED` also
continues to the normal filters and encoder. Later corrections preserve the
prior mapping history. This first CLI workflow stops on a detected source
backward/repeated timestamp; start a new ingest job/timeline after a reset.

## Go API and Fabric adapter

Use `Config.TGI.Mode = "sync"` and `Config.OnSync = func(SyncInfo) error` to
publish detached mapping snapshots from the video worker. The source is an
`augmentors.ReferenceSource`. Sync-only lookup requests use
`DocumentIdentityByKey`, which returns JSON and frame identity without inflating
masks. `OnSync` must not recursively query the same source.

For an ABR job set `Config.TGI.Mode = "render"`, `Config.TGI.SyncInfo` to the
published recording snapshot, and `Config.TGI.Part` to the part's timing record.
The metadata source must support frame-index lookup (use an indexed reference).
Fabric stores these objects in the edge write token. `SyncInfo.FrameRanges`
returns half-open producer frame ranges for the video part, split at any
correction. Egress opens the intersecting MADS parts. A missing document
leaves that frame unchanged and the next lookup still uses its exact index.

Frame PTS conversion, masks, and file-backed recording helpers are under
`augmentors/`; SDK-specific processing stays in `augmentors/tgi/`. The SDK ABI is
2. Tests use CPU libraries with renderer symbols absent during ingest and syncer
symbols absent during ABR, exercising both remux and transcode ingest, B-frame
drain, real UDP replay, multiple parts, mapping corrections, and metadata gaps:

```sh
go test -race ./augmentors/...
go test -race ./elvxc/cmd -run '^TestAugmentationIngestThenABR$' -count=1
```

Real fingerprint matching and GPU rendering still require the real TGI library.
