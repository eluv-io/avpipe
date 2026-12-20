# Augmentor metadata streams

For avpipe/elvxc egress augmentation of live parts, see [AUGMENTORS.md](AUGMENTORS.md).

For the architecture and implementation plan, see [DESIGN.md](DESIGN.md).

The [metadata provider tool and sample](tgi/metadata-provider/README.md) creates,
inspects, and uploads MADS with paced HTTP batches. Run it from the repository
or generate a standalone distribution with
`scripts/export-tgi-metadata-provider.py`.

These Go packages implement [MADS](mads.md) creation and parsing
independently of avpipe, FFmpeg, CUDA, and renderer libraries. The
[Go sample](tgi/sample/README.md) supplies this metadata to a C video pipeline;
the avpipe transcode pipeline also has an exact-frame augmentation callback
with a directory-backed CLI source. The sample replays TS and a text manifest
of MADS parts as live inputs, using the TGI syncer to select documents by key.

- `augmentors/data_stream.go`: generic 14-byte big-endian framing, opaque payloads,
  and rational frame-number/time conversion.
- `augmentors/tgi/data_stream.go`: TGI program/frame protobuf payloads and mask
  compression/reconstruction.
- `augmentors/tgi/v1/mads_tgi.pb.go`: generated Go messages from
  [mads_tgi.proto](tgi/mads_tgi.proto). The protobuf wire package remains
  `mads.tgi.v1`; the Go import path places these helpers under `augmentors/tgi/`.

## Create a TGI stream

The stream starts with a program announcement. For the sample, frame zero is the
producer's origin; frames retain their original zero-based indices when selecting
a range. Missing indices are gaps, not instructions to hold the previous payload.

```go
var stream bytes.Buffer // Any io.Writer, including a file or pipe.
writer := tgi.NewWriter(&stream, 0)
program := &tgi.Program{
    SchemaVersion: 1,
    ProcessingSize: &tgi.Size{Width: 1280, Height: 720},
    TimeRate: &tgi.Rational{Num: 60000, Den: 1001},
}
if err := writer.WriteProgram(0, program); err != nil {
    return err
}

// document is N.json unchanged; mask is processingWidth*processingHeight GRAY8.
// A full-frame region is supported; cropped regions can reduce transport size.
region, err := tgi.NewMaskRegion(0, 0, 1280, 720, mask, tgi.MaskZlib)
if err != nil {
    return err
}
err = writer.WriteFrame(0, &tgi.Frame{
    Document: document,
    Mask: []*tgi.MaskRegion{region},
})
if err != nil {
    return err
}
```

The transport preserves the JSON document without interpretation. `isLive` and
`hasMask` stay inside that document. For a frame with no mask, leave `Mask` empty.
An all-black mask requires an explicit zero-valued region. Fill additional program
fields (source format, producer identity, and origin UTC) when available. Media PTS
anchors and creative configuration belong to the host application.

The generic `augmentors.FrameRate` converts frame indices to nanoseconds and back
using integer rounding, including fractional rates such as 60000/1001. Each
timestamp is calculated independently. No wall-clock or media-PTS association is
inferred; future integration establishes that mapping explicitly.

By default, TGI writers use `frame_offset` (wire code `0x03`, nanoseconds).
`tgi.NewWriterWithTimeSpec(output, 0, augmentors.FrameNumber)` selects direct
zero-based `frame_number` values (wire code `0x04`). The reader accepts both and
exposes the header mode as `Record.TimeSpec`, while `Record.FrameNumber` always
identifies the source frame. Program frame rate is required in either mode.
The generator commands expose this selection as
`--time-spec frame_offset|frame_number`.

## Parse a TGI stream

```go
reader := tgi.NewReader(input, 0) // Any io.Reader.
for {
    record, err := reader.Read()
    if err == io.EOF {
        break
    }
    if err != nil {
        return err
    }
    if record.Program != nil {
        // Program announcement, including processing dimensions and frame rate.
        continue
    }
    // record.FrameNumber identifies the exact source frame.
    // record.Frame.Document is unchanged; record.Mask is reconstructed GRAY8,
    // or nil when no mask regions were supplied. The application pairs it with decoded video.
}
```

Reader state owns a copy of the active program; callers may retain or modify
returned records. Repeated program announcements are supported. Changing the
time rate requires a new stream association and reader/writer. Frames preceding
the first valid program are ignored. TGI schema-v1 change PDUs are skipped.

Raw and zlib regions are supported. Reconstruction starts black and copies
regions in order, so later overlapping regions win. Bounds, exact decoded sizes,
zlib checksums, and trailing compressed data are checked. PNG masks are optional
in the schema and are not supported by this implementation.

## Limits and ownership

Passing zero to a constructor selects the default payload limit of 16 MiB per
PDU. The generic reader skips unknown nonzero PDU types, enforcing their length
limits without allocating payload buffers. Known PDUs require a consistent valid
time specification; transport PTS must fit in 33 bits.

The TGI adapter accepts document schema version 1. Processing masks and total
decoded region bytes are limited to 64 MiB per frame. An empty region list means no mask. All-black masks are represented by at least
one explicit zero-valued region.

EOF between PDUs is clean; partial headers/payloads are truncation errors.
Framing/I/O errors are terminal. TGI payload errors consume only their PDU, so an
application may choose to continue reading. Previously accepted program state
survives a rejected payload. Writers validate before emitting a PDU and stop
permanently on an I/O error that may have left a partial message.

Readers and writers are sequential and not concurrency-safe. They do not close
or flush the underlying I/O object or launch goroutines. The caller supplies
deadlines/cancellation, closes I/O, and decides buffering and late-data policies.

## Tests and generation

```sh
go test ./augmentors/...
```

Generated messages are checked in. With `protoc` and `protoc-gen-go` installed,
regenerate them with:

```sh
go generate ./augmentors/tgi
```

The framing and TGI protocol packages are pure Go. The live video sample uses
cgo and FFmpeg; see its README for native build requirements. With cgo disabled,
its metadata tests and CLI help still work, and video execution reports the
missing native support.


For xc/elvxc JSON configuration, single-file MADS input, and live UDP replay, see
[AUGMENTORS.md](AUGMENTORS.md). The sample and xc share the TGI ABI 2 session.
