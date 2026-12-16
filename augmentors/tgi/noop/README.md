# CPU-only SmartFeed API no-op

This is a CPU implementation of the ABI 2 renderer and syncer functions in
`../sdk/`. It requires only a C11 compiler: no proprietary TGI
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

Build elvxc normally using the patched FFmpeg installation. In the augmentor
JSON described in [AUGMENTORS.md](../../AUGMENTORS.md), set `tgi.library` to the
absolute path of `libsfa_node_noop.dylib` (Linux: `.so`). Keep the single MADS file,
creative mappings, and either sync mode. Run the normal command with:

```sh
bin/elvxc transcode ... --augmentor /path/to/augmentor.json
```

The no-op syncer accepts documents but always returns `SFA_NO_OFFSET`: it does
not implement fingerprint matching. Video still passes through to the usual
filters, encoder, and output. Use the explicit test double in the integration
tests to exercise acquisition and rendering on a CPU. The standalone Go sample
also accepts the no-op library via `--library`.

The library returns `SFA_UNMODIFIED` for valid I420 frame/metadata arguments and
`SFA_INVALID` for basic argument errors. It does not interpret JSON or emulate
placement, masking, fades, creative selection, or GPU failures. CUDA device
selection is ignored. Statistics count seen, unmodified, and failed calls;
augmented frames and placements stay zero. Nodes retain no caller image/frame
pointers. Build-info and optional log messages explicitly identify the no-op.

This preserves frames at the augmentation boundary. Downstream filters and
encoding continue normally and may change output pixels.
