# CPU-only SmartFeed API no-op

This is a separate implementation of the seven functions in
`smartfeed_augmentor.h`. It requires only a C11 compiler: no proprietary TGI
library, FFmpeg, CUDA, NVIDIA driver, or GPU.

## Build and smoke-test

From the repository root:

```sh
make -C augmentors/tgi/noop check
```

This builds `libsfa_node_noop.dylib` on macOS or `libsfa_node_noop.so` on Linux,
plus a linked one-frame smoke-test executable. `check` runs:

```sh
augmentors/tgi/noop/sfa_augment_one_frame --noop
```

The `--noop` flag requires `SFA_UNMODIFIED`, verifies all Y/U/V bytes are
unchanged, and checks frame statistics. Without that flag, the smoke test still
expects a real augmentation and fails against this library.

For additional argument-validation, padding/stride, independent-node, and
shared-library export tests:

```sh
go test ./augmentors/tgi/noop
```

The 30-second ABR integration test also accepts a `-noop` test flag. With patched
FFmpeg selected, it builds this library, runs the normal metadata callbacks and
ABR pipeline, and compares all decoded Y/U/V bytes against an augmentation-off
baseline across 15 segments:

```sh
go test -race ./elvxc/cmd -run '^TestAugmentationLivePartABR$' -args -noop
```

Without `-noop`, that test retains its pixel-modifying test renderer and verifies
stage ordering and renderer-error handling. The no-op mode still verifies source
errors, timeout, cancellation, and source release.

## Run elvxc on macOS

Build elvxc normally using the patched FFmpeg installation. Use the regular
augmentation options and select the no-op library:

```sh
bin/elvxc transcode \
  --filename /path/to/live-part.mp4 \
  --format dash --xc-type video --encoder libx264 --profile high \
  --preset medium --crf 18 --enc-width 1280 --enc-height 720 \
  --video-time-base 90000 --video-frame-duration-ts 1800 \
  --video-seg-duration-ts 180000 --seg-duration 2 --force-keyint 100 \
  --start-pts 0 --start-segment 1 --start-frag-index 1 \
  --copy-packaging ats_ts \
  --augmentor tgi --augment-metadata "$PWD/TST/Metadata" \
  --augment-fps 50/1 \
  --augment-library "$PWD/augmentors/tgi/noop/libsfa_node_noop.dylib" \
  --augment-creative CourtSide=/path/to/advert.png
```

Replace the paths, frame rate, and placement name as usual. On Linux use the
`.so` filename. Creative configuration and metadata lookup still run, but the
low-level library never writes frame pixels. The standalone Go video sample
also accepts this library through its existing `--library` option.

The library returns `SFA_UNMODIFIED` for valid I420 frame/metadata arguments and
`SFA_INVALID` for basic argument errors. It does not interpret JSON or emulate
placement, masking, fades, creative selection, or GPU failures. CUDA device
selection is ignored. Statistics count seen, unmodified, and failed calls;
augmented frames and placements stay zero. Nodes retain no caller image/frame
pointers. Build-info and optional log messages explicitly identify the no-op.

This preserves frames at the augmentation boundary. Downstream filters and
encoding continue normally and may change output pixels.
