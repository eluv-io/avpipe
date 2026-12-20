# TGI metadata provider: tool and sample

This is the canonical CLI and sample for creating, inspecting, and replaying TGI
MADS metadata. It uses the shared avpipe protocol packages and has no dependency
on the video synchronization/rendering sample.

## Build and run

In the avpipe repository, use the Go version required by its root `go.mod`
(currently Go 1.26). FFmpeg, CUDA, the TGI SDK, and `protoc` are not needed.
The generated standalone export requires Go 1.21 or newer and only the protobuf
runtime module; generated protobuf source is included.

From `augmentors/tgi/metadata-provider/` (or the exported standalone directory):

```sh
mkdir -p bin
go build -o bin/tgi-metadata-provider .

# Generate a two-frame stream from the supplied synthetic examples.
./bin/tgi-metadata-provider --metadata testdata --fps 30 \
  --output /tmp/metadata.mads

go test ./...
```

To use your own TGI metadata, supply the directory of zero-based `N.json` files
and optional `N.raw` GRAY8 masks:

```sh
./bin/tgi-metadata-provider --metadata /path/to/frame-metadata \
  --fps 60000/1001 --output /tmp/metadata.mads
```

Choose how the MADS header identifies frames with `--time-spec`:

- `frame_offset` (default, wire code `0x03`): Time is the frame offset in nanoseconds.
- `frame_number` (wire code `0x04`): Time is the original zero-based index, such as
  0, 1, 2. Gaps retain their original numbers.

```sh
./bin/tgi-metadata-provider --metadata testdata --fps 50/1 \
  --time-spec frame_number --output /tmp/frame-numbers.mads
./bin/tgi-metadata-provider --parse /tmp/frame-numbers.mads
```

## Parse and summarize a data stream

Print a program summary and one readable line per frame, without dumping binary
data, JSON documents, or mask pixels:

```sh
./bin/tgi-metadata-provider --parse /tmp/metadata.mads

# Or inspect a stream as it is generated:
./bin/tgi-metadata-provider --metadata testdata --fps 30 | \
  ./bin/tgi-metadata-provider --parse -
```

## Replay a large binary directly to HTTPS

The uploader reads an existing MADS file sequentially with bounded memory. It
sends multiple independent POST requests, each containing the active program
header and complete records. Frame payloads, masks, timestamps, and original
frame indices are preserved. No JSON wrapper, base64, FFmpeg, or TGI SDK is needed.

From this directory:

```sh
go build -o bin/tgi-metadata-provider .

# Use the Location URL returned when you create augmentor_tgi.
export DATA_STREAM_URL='https://YOUR-NODE/q/YOUR-OBJECT/call/live/data_streams/augmentor_tgi'
export TGI_METADATA_TOKEN='YOUR-AUTHORIZATION-TOKEN'

./bin/tgi-metadata-provider \
  --input /path/to/bigmads.bin \
  --url "$DATA_STREAM_URL" \
  --realtime \
  --lead 10s \
  --batch-duration 2s \
  --max-post-bytes 67108864
```

`--token TOKEN` overrides `TGI_METADATA_TOKEN`. TLS certificates are verified
normally. HTTP is also supported for local testing. The endpoint must already
exist; this command does not create a recording or data stream.

- `--batch-duration` defaults to `2s`. A batch's frame time span is less than
  this duration; gaps use the original frame indices and do not reset timing.
- `--max-post-bytes` defaults to **64 MiB**, including the program header. A
  batch is sent when either its duration or byte limit is reached. The cap must
  be below 2,000,000,000 bytes. A single record plus its program exceeding the
  cap is rejected; records are never cut across requests.
- `--realtime` uses the rate in the MADS program; no `--fps` is needed. Replay
  time starts at the **first frame in this file**, even if its index is 347052.
  Start it alongside your corresponding live video replay. This clock is local
  to the uploader; it does not read the recorder's live position or perform sync.
- `--lead` defaults to `10s`. The uploader can initially send up to ten seconds
  ahead, then waits before posting a batch whose last frame would exceed that
  lead. A long network stall shifts the pacing schedule instead of generating
  a large catch-up burst; metadata can then lag the original replay clock.
- Omit `--realtime` to send as fast as the endpoint acknowledges each batch.
- `--request-timeout` defaults to `2m` per POST. Ctrl-C cancels waits and active
  requests. Requests are sequential and use a known Content-Length; this is
  separate from HTTP chunked transfer encoding.

Progress goes to stderr, one line per HTTP **204** acknowledgement, with the
accepted frame range, bytes, request duration, lead over local replay time, and
cumulative totals. Normal completion also reports the last confirmed frame.

### Failure and recovery

On a timeout, HTTP error (including **413**), redirect, or malformed input, the
command stops and exits nonzero. It reports the last fully acknowledged batch.
There are **no automatic retries and no redirects**. A failed POST may already
have stored a prefix of its records; the last confirmed frame is not necessarily
Fabric's last stored frame. Do not blindly restart the file on the same stream.
For an unambiguous clean test, start a new recording/data stream. Safe automatic
resume needs an endpoint exposing the last accepted frame; `Upload-Offset`
currently reports only a part byte count and is not a resume cursor.

If you previously hit nginx's 2 GB request limit, the default 64 MiB requests stay
well below it. Large total files are fine: only a batch and a bounded lookahead
record are held in memory. Confirm that any proxy timeout also accommodates the
configured per-request timeout.

## Send a small complete file with curl

For small test files only:

```sh
curl --fail-with-body --request POST \
  --header 'Content-Type: application/octet-stream' \
  --upload-file /tmp/metadata.mads \
  'https://YOUR-ENDPOINT'
```

This sends one request. Use binary replay mode above for large files.

Frame payloads contain JSON, mask regions, UTC, and timecode. An empty region
list means no mask; an explicit zero-valued region represents an all-black mask.

## Run directly from the avpipe repository

From the repository root:

```sh
go run ./augmentors/tgi/metadata-provider \
  --metadata augmentors/tgi/metadata-provider/testdata --fps 30 \
  --output /tmp/metadata.mads

go run ./augmentors/tgi/metadata-provider --parse /tmp/metadata.mads

go run ./augmentors/tgi/metadata-provider \
  --input /path/to/bigmads.bin --url "$DATA_STREAM_URL" --realtime
```

`generate.go`, `parse.go`, and `replay.go` demonstrate generation, protocol
inspection, and paced HTTP upload. `main.go` only selects modes and handles CLI
flags and output files. The separate video sample remains at
`augmentors/tgi/sample/`; neither sample is a dependency of the other.

## Generate the standalone distribution

From the repository root:

```sh
python3 scripts/export-tgi-metadata-provider.py
# Optional alternative destination:
python3 scripts/export-tgi-metadata-provider.py --output /tmp/tgi-metadata-provider
```

The script creates `AUGMENTOR_TGI_METADATA_PROVIDER/` by default, rewrites module
imports, and runs the standalone tests and build before replacing the output.
Only the provider, synthetic examples, protocol implementation and tests,
protobuf schema/generated source, protocol documentation, and license are
included. There are no avpipe module or native SDK dependencies in the export.
It can be shared without the rest of this repository.

The output has its own `go.mod`, README, and `.generated-tgi-metadata-provider`
marker. It is generated: **edit the canonical source, then regenerate**, rather
than editing the distribution. Regenerating replaces a marked output directory,
including locally added files. The script refuses to overwrite an unmarked,
nonempty directory. No built binary is included; recipients run the build
command above.
