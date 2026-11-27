/*
Package avpipe has four main interfaces that has to be implemented by the client code:

 1. InputOpener: is the input factory interface that needs an implementation to generate an InputHandler.

 2. InputHandler: is the input handler with Read/Seek/Size/Close methods. An implementation of this
    interface is needed by ffmpeg to process input streams properly.

 3. OutputOpener: is the output factory interface that needs an implementation to generate an OutputHandler.

 4. OutputHandler: is the output handler with Write/Seek/Close methods. An implementation of this
    interface is needed by ffmpeg to write encoded streams properly.

TODO: Call C.free for every C.CString to not leak memory.
*/
package avpipe

// #cgo pkg-config: libavcodec
// #cgo pkg-config: libavfilter
// #cgo pkg-config: libavformat
// #cgo pkg-config: libavutil
// #cgo pkg-config: libswresample
// #cgo pkg-config: libavdevice
// #cgo pkg-config: libswscale
// #cgo pkg-config: libavutil
// #cgo netint pkg-config: xcoder
// #cgo pkg-config: srt
// #cgo CFLAGS: -I${SRCDIR}/libavpipe/include
// #cgo CFLAGS: -I${SRCDIR}/utils/include
// #cgo LDFLAGS: -L${SRCDIR}
// #cgo linux LDFLAGS: -Wl,-rpath,$ORIGIN/../lib

/*
#include <string.h>
#include <stdlib.h>
#include "avpipe_xc.h"
#include "avpipe_overlay.h"
#include "avpipe.h"
#include "elv_log.h"
#include <libavutil/channel_layout.h>

// Helper function to safely access the union member. When cgo encounters a
// C union, it cannot map it to a specific Go type.
static inline uint64_t get_channel_layout_mask(const AVChannelLayout *layout) {
    return layout->u.mask;
}
*/
import "C"
import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"math/rand"
	"runtime/cgo"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/eluv-io/avpipe/broadcastproto/mpegts"
	"github.com/eluv-io/avpipe/goavpipe"
	"github.com/eluv-io/avpipe/goavpipe/avdesc"
	"github.com/eluv-io/avpipe/mp4e"
	"github.com/eluv-io/errors-go"
)

func init() {
	goavpipe.SetXcFn(Xc)
	goavpipe.SetMuxFn(Mux)
	goavpipe.SetXcInitFn(XcInit)
	goavpipe.SetXcRunFn(XcRun)
	goavpipe.SetXcCancelFn(XcCancel)
	goavpipe.SetXcFiniFn(XcFini)
}

const traceIo bool = false

type SeekReadWriteCloser interface {
	io.Seeker
	io.Reader
	io.Writer
	io.Closer
}

const MaxAudioMux = C.MAX_STREAMS

// IOHandler defines handlers that will be called from the C interface functions
type IOHandler interface {
	InReader(buf []byte) (int, error)
	InSeeker(offset C.int64_t, whence C.int) error
	InCloser() error
	InStat(stream_index C.int, avp_stat C.avp_stat_t, stat_args *C.void) error
	OutWriter(fd C.int, buf []byte) (int, error)
	OutSeeker(fd C.int, offset C.int64_t, whence C.int) (int64, error)
	OutCloser(fd C.int) error
	OutStat(stream_index C.int, avp_stat C.avp_stat_t, stat_args *C.void) error
}

// Implement IOHandler
type ioHandler struct {
	input         goavpipe.InputHandler // Input file
	mutex         *sync.Mutex
	outTable      map[int64]goavpipe.OutputHandler // Map of integer handle to output interfaces
	restoreMvhevc bool
	live          bool          // the input is a live source (udp, srt, rtp, rtmp)
	anc           *ancStatQueue // delivers AV_IN_STAT_DATA_ANC off the demux thread; created on the first one
}

// verticalDataReaderHandle owns the Go value referenced by C while a transcode
// is active. Close is separate from release so cancellation can unblock Read
// without invalidating a handle that an in-flight C callback may still use.
type verticalDataReaderHandle struct {
	reader      io.ReadCloser
	url         string // the transcode's URL, for the log lines
	handle      cgo.Handle
	closeOnce   sync.Once
	releaseOnce sync.Once
	closeErr    error
	cancelled   atomic.Bool // set before a cancel closes the reader, so the read that fails as a result is expected
	stats       verticalReadStats
}

const (
	// Slow producer threshold
	verticalSlowReadThreshold   = 500 * time.Millisecond
	verticalSlowReadLogInterval = time.Second
	// Frame interval to emit log lines
	verticalReadLogInterval = 300
)

// verticalReadStats is what readVerticalData saw over one transcode, logged when the handle is released.
type verticalReadStats struct {
	mu             sync.Mutex
	records        int64
	first          uint32
	last           uint32
	readTotal      time.Duration
	readMax        time.Duration
	slowReads      int64
	slowSuppressed int64     // slow reads without a line since the last one that got one
	lastSlowLog    time.Time // when the last slow read got a line
	errors         int64
	eof            bool
	cancelled      bool
}

// record accounts one read and returns the record count, whether this slow read gets a line, and the suppressed count
func (s *verticalReadStats) record(value uint32, hasValue bool, d time.Duration, err error, cancelled bool) (n int64, logSlow bool, suppressed int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readTotal += d
	if d > s.readMax {
		s.readMax = d
	}
	if d >= verticalSlowReadThreshold {
		s.slowReads++
		now := time.Now()
		if s.lastSlowLog.IsZero() || now.Sub(s.lastSlowLog) >= verticalSlowReadLogInterval {
			s.lastSlowLog = now
			logSlow = true
			suppressed = s.slowSuppressed
			s.slowSuppressed = 0
		} else {
			s.slowSuppressed++
		}
	}
	switch {
	case err != nil && cancelled:
		s.cancelled = true
	case err != nil:
		s.errors++
	case !hasValue:
		s.eof = true
	default:
		if s.records == 0 {
			s.first = value
		}
		s.last = value
		s.records++
	}
	return s.records, logSlow, suppressed
}

func (s *verticalReadStats) fields() []interface{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []interface{}{
		"records", s.records,
		"first_value", s.first,
		"last_value", s.last,
		"read_total", s.readTotal,
		"read_max", s.readMax,
		"slow_reads", s.slowReads,
		"slow_threshold", verticalSlowReadThreshold,
		"eof", s.eof,
		"errors", s.errors,
		"cancelled", s.cancelled,
	}
}

func newVerticalDataReaderHandle(reader io.ReadCloser, url string) *verticalDataReaderHandle {
	h := &verticalDataReaderHandle{reader: reader, url: url}
	h.handle = cgo.NewHandle(h)
	return h
}

func (h *verticalDataReaderHandle) readValue() (uint32, bool, error) {
	var data [4]byte
	_, err := io.ReadFull(h.reader, data[:])
	if err == io.EOF {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return binary.LittleEndian.Uint32(data[:]), true, nil
}

func (h *verticalDataReaderHandle) close() error {
	h.closeOnce.Do(func() {
		h.closeErr = h.reader.Close()
	})
	return h.closeErr
}

// cancel closes the reader to unblock a pending read, marking the failure that
// read is about to report as expected rather than an error.
func (h *verticalDataReaderHandle) cancel() error {
	h.cancelled.Store(true)
	return h.close()
}

func (h *verticalDataReaderHandle) release() error {
	h.releaseOnce.Do(func() {
		_ = h.close()
		h.handle.Delete()
		goavpipe.Log.Info("vertical data reader stats", append([]interface{}{"url", h.url}, h.stats.fields()...)...)
	})
	return h.closeErr
}

//export AVPipeReadVerticalData
func AVPipeReadVerticalData(handle C.uintptr_t, value *C.uint32_t) C.int {
	var v uint32
	rc := readVerticalData(uintptr(handle), &v)
	if rc > 0 {
		*value = C.uint32_t(v)
	}
	return C.int(rc)
}

// readVerticalData is AVPipeReadVerticalData with Go types: 1 with the next
// value, 0 at EOF, -1 on error. A handle that XcFini has already deleted is an
// error too: cgo.Handle reports it with a panic, which must not reach the C
// caller, so it is recovered here.
func readVerticalData(handle uintptr, value *uint32) (rc int) {
	defer func() {
		if r := recover(); r != nil {
			goavpipe.Log.Error("AVPipeReadVerticalData()", "reason", "reader handle no longer valid", "panic", r)
			rc = -1
		}
	}()

	h, ok := cgo.Handle(handle).Value().(*verticalDataReaderHandle)
	if !ok {
		goavpipe.Log.Error("AVPipeReadVerticalData()", "reason", "not a vertical data reader handle")
		return -1
	}

	start := time.Now()
	v, hasValue, err := h.readValue()
	d := time.Since(start)
	cancelled := err != nil && h.cancelled.Load()
	n, logSlow, suppressed := h.stats.record(v, hasValue, d, err, cancelled)
	if err != nil {
		if cancelled {
			goavpipe.Log.Debug("AVPipeReadVerticalData()", "reason", "read interrupted by cancel", "err", err,
				"url", h.url, "records", n, "read", d)
		} else {
			goavpipe.Log.Error("AVPipeReadVerticalData()", "reason", "failed to read 4-byte record", "err", err,
				"url", h.url, "records", n, "read", d)
		}
		return -1
	}
	if !hasValue {
		goavpipe.Log.Info("AVPipeReadVerticalData() eof", "url", h.url, "records", n, "read", d)
		return 0
	}
	if n == 1 || n%verticalReadLogInterval == 0 || logSlow {
		fields := []interface{}{"url", h.url, "record", n, "value", v, "read", d}
		if logSlow {
			fields = append(fields, "slow_suppressed", suppressed)
		}
		goavpipe.Log.Info("AVPipeReadVerticalData() progress", fields...)
	}

	*value = v
	return 1
}

func getCIOHandler(fd int64) *ioHandler {
	h, ok := goavpipe.Globals.GetCIOHandler(fd)
	if !ok {
		return nil
	}
	ioh, ok := h.(*ioHandler)
	if !ok {
		return nil
	}
	return ioh
}

//export AVPipeOpenInput
func AVPipeOpenInput(url *C.char, size *C.int64_t) C.int64_t {
	fd, s := AVPipeOpenInputGo(C.GoString((*C.char)(unsafe.Pointer(url))))
	*size = C.int64_t(s)
	return C.int64_t(fd)
}

func AVPipeOpenInputGo(url string) (fd, size int64) {
	urlInputOpener := goavpipe.GetInputOpener(url)
	urlOutputOpener := goavpipe.GetOutputOpener(url)

	if urlInputOpener == nil || urlOutputOpener == nil {
		goavpipe.Log.Error("Input or output opener(s) are not set", "urlInputOpener", urlInputOpener, "urlOutputOpener", urlOutputOpener)
		return -1, 0
	}
	goavpipe.Log.Debug("AVPipeOpenInput()", "url", url)

	fd = goavpipe.Globals.AssignOutputOpener(urlOutputOpener)

	input, err := urlInputOpener.Open(fd, url)
	if err != nil {
		goavpipe.Globals.DeleteCIOHandlerAndOutputOpeners(fd)
		goavpipe.Log.Debug("AVPipeOpenInput()", err, "url", url)
		return -1, 0
	}

	size = input.Size()

	h := &ioHandler{
		input:         input,
		outTable:      make(map[int64]goavpipe.OutputHandler),
		mutex:         &sync.Mutex{},
		restoreMvhevc: shouldRestoreMvhevcForURL(url),
		live:          isLiveURL(url),
	}
	goavpipe.Log.Debug("AVPipeOpenInput()", "url", url, "size", size, "fd", fd)
	goavpipe.Globals.PutCIOHandler(fd, h)
	return fd, size
}

//export AVPipeOpenMuxInput
func AVPipeOpenMuxInput(out_url, url *C.char, size *C.int64_t) C.int64_t {
	filename := C.GoString((*C.char)(unsafe.Pointer(url)))
	out_filename := C.GoString((*C.char)(unsafe.Pointer(out_url)))
	urlInputOpener := goavpipe.GetInputOpener(out_filename)
	urlOutputOpener := goavpipe.GetMuxOutputOpener(out_filename)

	goavpipe.Log.Debug("AVPipeOpenMuxInput()", "url", filename, "out_filename", out_filename)

	if urlInputOpener == nil || urlOutputOpener == nil {
		goavpipe.Log.Error("Input or output opener(s) are not set", "urlInputOpener", urlInputOpener, "urlOutputOpener", urlOutputOpener)
		return C.int64_t(-1)
	}

	fd := goavpipe.Globals.GetNextFD()

	input, err := urlInputOpener.Open(fd, filename)
	if err != nil {
		return C.int64_t(-1)
	}

	*size = C.int64_t(input.Size())

	h := &ioHandler{input: input, outTable: make(map[int64]goavpipe.OutputHandler), mutex: &sync.Mutex{}}
	goavpipe.Log.Debug("AVPipeOpenMuxInput()", "url", filename, "size", *size)
	goavpipe.Globals.PutCIOHandler(fd, h)
	return C.int64_t(fd)
}

//export AVPipeReadInput
func AVPipeReadInput(fd C.int64_t, buf *C.uint8_t, sz C.int) C.int {
	h := getCIOHandler(int64(fd))
	if h == nil {
		return C.int(-1)
	}

	if traceIo {
		goavpipe.Log.Debug("AVPipeReadInput()", "fd", fd, "buf", buf, "sz", sz)
	}

	if pr, ok := h.input.(goavpipe.PacketReader); ok {
		return avPipeReadInputPacket(pr, fd, buf, sz)
	}

	gobuf := make([]byte, sz)

	n, err := h.InReader(gobuf)
	if n > 0 {
		C.memcpy(unsafe.Pointer(buf), unsafe.Pointer(&gobuf[0]), C.size_t(n))
	}

	return avPipeReadInputResult(n, err, fd, buf, sz)
}

// avPipeReadInputPacket implements AVPipeReadInput for InputHandlers that support reading directly into a pooled
// packet, saving the copy into an intermediate gobuf that the plain-[]byte InReader path needs.
func avPipeReadInputPacket(pr goavpipe.PacketReader, fd C.int64_t, buf *C.uint8_t, sz C.int) C.int {
	res, err := pr.ReadPacket()
	if err != nil {
		return avPipeReadInputResult(0, err, fd, buf, sz)
	}
	defer res.Release()

	data := truncateToRequestedSize(res.T.Data, int(sz))
	n := len(data)
	if n > 0 {
		C.memcpy(unsafe.Pointer(buf), unsafe.Pointer(&data[0]), C.size_t(n))
	}
	return avPipeReadInputResult(n, nil, fd, buf, sz)
}

// truncateToRequestedSize bounds data to at most sz bytes, logging a warning when truncation is necessary. ffmpeg
// only ever asked for sz bytes; the plain-[]byte read path can't over-read (its destination buffer is exactly sz
// bytes), but a pooled packet read isn't bounded that way, so this makes the same silent-OS-truncation behavior the
// plain path already has explicit and visible.
func truncateToRequestedSize(data []byte, sz int) []byte {
	if len(data) <= sz {
		return data
	}
	goavpipe.Log.Warn("AVPipeReadInput() packet larger than requested read size, truncating", "len", len(data), "sz", sz)
	return data[:sz]
}

// avPipeReadInputResult applies AVPipeReadInput's error-to-return-code convention, shared by the plain-[]byte and
// PacketReader read paths.
func avPipeReadInputResult(n int, err error, fd C.int64_t, buf *C.uint8_t, sz C.int) C.int {
	if err != nil {
		goavpipe.Log.Warn("AVPipeReadInput()", err, "fd", fd, "buf", buf, "sz", sz)
		if _, ok := errors.GetField(err, goavpipe.ErrRetryField); ok {
			// By convention a return code -1 is considered graceful termination and the avpipe job completes with no error
			// A return code of -EIO is interpreted as a read failure and the avpipe job exits with eav_read_input
			return C.int(-int(syscall.EIO))
		}
		if err == io.EOF {
			return C.int(n)
		}
		return C.int(-1)
	}

	return C.int(n)
}

func (h *ioHandler) InReader(buf []byte) (int, error) {
	n, err := h.input.Read(buf)

	if traceIo {
		goavpipe.Log.Debug("InReader()", "buf_size", len(buf), "n", n, "error", err)
	}
	return n, err
}

//export AVPipeSeekInput
func AVPipeSeekInput(fd C.int64_t, offset C.int64_t, whence C.int) C.int64_t {
	h := getCIOHandler(int64(fd))
	if h == nil {
		return C.int64_t(-1)
	}
	if traceIo {
		goavpipe.Log.Debug("AVPipeSeekInput()", "h", h)
	}

	n, err := h.InSeeker(offset, whence)
	if err != nil {
		return C.int64_t(-1)
	}
	return C.int64_t(n)
}

func (h *ioHandler) InSeeker(offset C.int64_t, whence C.int) (int64, error) {
	// Enhanced debugging for FFmpeg 7.1 SEEK_END issue
	if int(whence) == 2 { // io.SeekEnd
		goavpipe.Log.Debug("InSeeker SEEK_END", "offset", offset, "whence", whence, "input_size", h.input.Size(), "about_to_call_seek", true)
	}

	// FFmpeg 8.0.1: Handle AVSEEK_SIZE - return file size directly without seeking
	if int(whence) == C.AVSEEK_SIZE { // AVSEEK_SIZE
		size := h.input.Size()
		goavpipe.Log.Debug("InSeeker AVSEEK_SIZE", "offset", offset, "whence", whence, "returning_size", size)
		return size, nil
	}

	n, err := h.input.Seek(int64(offset), int(whence))
	if int(whence) == 2 { // io.SeekEnd
		goavpipe.Log.Debug("InSeeker SEEK_END result", "offset", offset, "whence", whence, "returned_pos", n, "error", err)
	}
	goavpipe.Log.Debug("InSeeker()", "offset", offset, "whence", whence, "n", n)
	return n, err
}

//export AVPipeCloseInput
func AVPipeCloseInput(fd C.int64_t) C.int {
	h := getCIOHandler(int64(fd))
	if h == nil {
		return C.int(-1)
	}
	err := h.InCloser()

	goavpipe.Globals.DeleteCIOHandlerAndOutputOpeners(int64(fd))
	if err != nil {
		return C.int(-1)
	}

	goavpipe.Log.Debug("AVPipeCloseInput()", "fd", fd)

	return C.int(0)
}

func (h *ioHandler) InCloser() error {
	if h.anc != nil {
		h.anc.close() // deliver what is queued while the input is still open
	}
	err := h.input.Close()
	goavpipe.Log.Debug("InCloser()", "error", err)
	return err
}

//export AVPipeStatInput
func AVPipeStatInput(fd C.int64_t, stream_index C.int, avp_stat C.avp_stat_t, stat_args unsafe.Pointer) C.int {
	h := getCIOHandler(int64(fd))
	if h == nil {
		return C.int(-1)
	}

	err := h.InStat(stream_index, avp_stat, stat_args)
	if err != nil {
		return C.int(-1)
	}

	return C.int(0)
}

func AVPipeStatInputGo(fd int64, streamIndex int, t goavpipe.AVStatType, args any) (err error) {
	h := getCIOHandler(int64(fd))
	if h == nil {
		return fmt.Errorf("input stats - failed to find input handler (fd=%d)", fd)
	}
	err = h.input.Stat(streamIndex, t, args)
	if err != nil {
		err = fmt.Errorf("input stats - failed to forward (%v)", err)
	}
	return err
}

func (h *ioHandler) InStat(stream_index C.int, avp_stat C.avp_stat_t, stat_args unsafe.Pointer) error {
	var err error

	streamIndex := (int)(stream_index)
	switch avp_stat {
	case C.in_stat_bytes_read:
		statArgs := *(*uint64)(stat_args)
		err = h.input.Stat(streamIndex, goavpipe.AV_IN_STAT_BYTES_READ, &statArgs)
	case C.in_stat_decoding_audio_start_pts:
		statArgs := *(*uint64)(stat_args)
		err = h.input.Stat(streamIndex, goavpipe.AV_IN_STAT_DECODING_AUDIO_START_PTS, &statArgs)
	case C.in_stat_decoding_video_start_pts:
		statArgs := *(*uint64)(stat_args)
		err = h.input.Stat(streamIndex, goavpipe.AV_IN_STAT_DECODING_VIDEO_START_PTS, &statArgs)
	case C.in_stat_audio_frame_read:
		statArgs := *(*uint64)(stat_args)
		err = h.input.Stat(streamIndex, goavpipe.AV_IN_STAT_AUDIO_FRAME_READ, &statArgs)
	case C.in_stat_video_frame_read:
		statArgs := *(*uint64)(stat_args)
		err = h.input.Stat(streamIndex, goavpipe.AV_IN_STAT_VIDEO_FRAME_READ, &statArgs)
	case C.in_stat_first_keyframe_pts:
		statArgs := *(*uint64)(stat_args)
		err = h.input.Stat(streamIndex, goavpipe.AV_IN_STAT_FIRST_KEYFRAME_PTS, &statArgs)
	case C.in_stat_data_scte35:
		statArgs := C.GoString((*C.char)(stat_args))
		err = h.input.Stat(streamIndex, goavpipe.AV_IN_STAT_DATA_SCTE35, statArgs)
	case C.in_stat_mpegts:
		statArgs := C.GoString((*C.char)(stat_args))
		err = h.input.Stat(streamIndex, goavpipe.AV_IN_STAT_MPEGTS, statArgs)
	case C.in_stat_data_anc:
		a := (*C.anc_packet_t)(stat_args)
		pkt := &goavpipe.AncPacket{
			Pts:         int64(a.pts),
			Dts:         int64(a.dts),
			TimeBaseNum: int(a.time_base_num),
			TimeBaseDen: int(a.time_base_den),
			Payload:     C.GoBytes(unsafe.Pointer(a.data), a.size),
		}
		if h.anc == nil {
			h.anc = newAncStatQueue(h.live, func(si int, p *goavpipe.AncPacket) error {
				return h.input.Stat(si, goavpipe.AV_IN_STAT_DATA_ANC, p)
			})
		}
		h.anc.push(streamIndex, pkt)
	}

	return err
}

func (h *ioHandler) putOutTable(fd int64, outHandler goavpipe.OutputHandler) {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	if outHandler != nil {
		h.outTable[fd] = outHandler
	} else {
		delete(h.outTable, fd)
	}
}

func (h *ioHandler) getOutTable(fd int64) goavpipe.OutputHandler {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	return h.outTable[fd]
}

func getAVType(av_type C.int) goavpipe.AVType {
	switch av_type {
	case C.avpipe_video_init_stream:
		return goavpipe.DASHVideoInit
	case C.avpipe_audio_init_stream:
		return goavpipe.DASHAudioInit
	case C.avpipe_manifest:
		return goavpipe.DASHManifest
	case C.avpipe_video_segment:
		return goavpipe.DASHVideoSegment
	case C.avpipe_audio_segment:
		return goavpipe.DASHAudioSegment
	case C.avpipe_master_m3u:
		return goavpipe.HLSMasterM3U
	case C.avpipe_video_m3u:
		return goavpipe.HLSVideoM3U
	case C.avpipe_audio_m3u:
		return goavpipe.HLSAudioM3U
	case C.avpipe_aes_128_key:
		return goavpipe.AES128Key
	case C.avpipe_mp4_stream:
		return goavpipe.MP4Stream
	case C.avpipe_fmp4_stream:
		return goavpipe.FMP4Stream
	case C.avpipe_mp4_segment:
		return goavpipe.MP4Segment
	case C.avpipe_video_fmp4_segment:
		return goavpipe.FMP4VideoSegment
	case C.avpipe_audio_fmp4_segment:
		return goavpipe.FMP4AudioSegment
	case C.avpipe_mux_segment:
		return goavpipe.MuxSegment
	case C.avpipe_image:
		return goavpipe.FrameImage
	case C.avpipe_mpegts_segment:
		return goavpipe.MpegtsSegment
	default:
		return goavpipe.Unknown
	}
}

// TODO(Nate): Standardize all of these handler functions to be a type conversion wrapper around a
// Go function to have as thin a surface as possible of C functions. This lets these be called
// easily from other code.

//export AVPipeOpenOutput
func AVPipeOpenOutput(handler C.int64_t, stream_index, seg_index C.int, pts C.int64_t, stream_type C.int) C.int64_t {
	return C.int64_t(AVPipeOpenOutputGo(int64(handler), int(stream_index), int(seg_index), int64(pts), getAVType(stream_type)))
}

func AVPipeOpenOutputGo(handler int64, stream_index, seg_index int, pts int64, stream_type goavpipe.AVType) int64 {
	h := getCIOHandler(handler)
	if h == nil {
		goavpipe.Log.Error("AVPipeOpenOutput()", "reason", "handler not found", "handler", handler)
		return -1
	}
	fd := goavpipe.Globals.GetNextFD()
	if stream_type == goavpipe.Unknown {
		goavpipe.Log.Error("AVPipeOpenOutput()", "invalid stream type", stream_type)
		return -1
	}

	outputOpener := goavpipe.GetOutputOpenerByHandler(int64(handler))
	if outputOpener == nil {
		goavpipe.Log.Error("AVPipeOpenOutput() nil outputOpener", "handler", handler)
		return -1
	}
	outHandler, err := outputOpener.Open(int64(handler), fd, int(stream_index), int(seg_index), int64(pts), stream_type)
	if err != nil {
		goavpipe.Log.Error("AVPipeOpenOutput()", "out_type", stream_type, "error", err)
		return -1
	}

	outHandler = maybeWrapMvhevcOutputHandler(outHandler, h.restoreMvhevc, stream_type)

	goavpipe.Log.Debug("AVPipeOpenOutput()", "fd", fd, "stream_index", stream_index, "seg_index", seg_index, "pts", pts, "out_type", stream_type)
	h.putOutTable(fd, outHandler)

	return fd
}

//export AVPipeOpenMuxOutput
func AVPipeOpenMuxOutput(url *C.char, stream_type C.int) C.int64_t {
	var out_type goavpipe.AVType

	fd := goavpipe.Globals.GetNextFD()
	switch stream_type {
	case C.avpipe_mp4_segment:
		out_type = goavpipe.MP4Segment
	case C.avpipe_video_fmp4_segment:
		out_type = goavpipe.FMP4VideoSegment
	case C.avpipe_audio_fmp4_segment:
		out_type = goavpipe.FMP4AudioSegment
	default:
		goavpipe.Log.Error("AVPipeOpenOutput()", "invalid stream type", stream_type)
		return C.int64_t(-1)
	}

	filename := C.GoString((*C.char)(unsafe.Pointer(url)))
	muxOutputOpener := goavpipe.GetMuxOutputOpener(filename)
	if muxOutputOpener == nil {
		goavpipe.Log.Error("AVPipeOpenMuxOutput() nil muxOutputOpener", "url", filename)
		return C.int64_t(-1)
	}
	outHandler, err := muxOutputOpener.Open(filename, fd, out_type)
	if err != nil {
		goavpipe.Log.Error("AVPipeOpenOutput()", "out_type", out_type, "error", err)
		return C.int64_t(-1)
	}

	goavpipe.Log.Debug("AVPipeOpenOutput()", "fd", fd, "out_type", out_type)
	goavpipe.PutMuxOutputOpener(fd, outHandler)

	return C.int64_t(fd)
}

//export AVPipeWriteOutput
func AVPipeWriteOutput(handler C.int64_t, fd C.int64_t, buf *C.uint8_t, sz C.int) C.int {
	if sz <= 0 {
		return C.int(0)
	}

	// gobuf := C.GoBytes(unsafe.Pointer(buf), sz)
	// This should be the equivalent of using GoBytes() but safer if the
	// Go implementation uses C pointer to wrap a slice.
	gobuf := make([]byte, sz)
	C.memcpy(unsafe.Pointer(&gobuf[0]), unsafe.Pointer(buf), C.size_t(sz))

	return C.int(AVPipeWriteOutputGo(int64(handler), int64(fd), gobuf, true))
}

// AVPipeWriteOutputGo writes the given buffer to the goavpipe.OutputHandler
// pointed to by fd in the table of handler.
// The allowTake parameter when true commits the caller to no modification of
// the buffer thus allowing the callee to take ownership of the buffer.
func AVPipeWriteOutputGo(handler int64, fd int64, buf []byte, allowTake bool) int {
	if len(buf) == 0 {
		return 0
	}

	h := getCIOHandler(handler)
	if h == nil {
		goavpipe.Log.Error("AVPipeWriteOutputGo()", "handler not found", "handler", handler)
		return -1
	}

	if traceIo {
		goavpipe.Log.Debug("AVPipeWriteOutputGo", "fd", fd, "buf_size", len(buf))
	}

	n, err := h.OutWriter(C.int64_t(fd), buf, allowTake)
	if err != nil {
		return -1
	}
	return n
}

//export AVPipeWriteMuxOutput
func AVPipeWriteMuxOutput(fd C.int64_t, buf *C.uint8_t, sz C.int) C.int {
	if traceIo {
		goavpipe.Log.Debug("AVPipeWriteMuxOutput", "fd", fd, "sz", sz)
	}

	outHandler := goavpipe.Globals.GetMuxOutputHandler(int64(fd))
	if outHandler == nil {
		return C.int(-1)
	}

	gobuf := C.GoBytes(unsafe.Pointer(buf), sz)
	n, err := outHandler.Write(gobuf)
	if err != nil {
		return C.int(-1)
	}

	return C.int(n)
}

func (h *ioHandler) OutWriter(fd C.int64_t, buf []byte, canTake bool) (int, error) {
	// Taker is an optional interface of OutputHandler where 'buf' is taken by
	// the receiver which then assumes the ownership of that buffer (as opposed
	// to the io.Writer where the caller keeps the ownership of the buffer).
	// NOTE:
	// * after calling 'Take' the caller must not modify the passed in buffer.
	// * the Taker interface is defined and used in avcache-go/cache for page segments
	type Taker interface {
		Take(b []byte) error
	}

	outHandler := h.getOutTable(int64(fd))
	if outHandler == nil {
		msg := fmt.Sprintf("OutWriter outTable entry is nil, fd=%d", fd)
		goavpipe.Log.Error(msg)
		return -1, errors.Str(msg)
	}

	var taker Taker
	if canTake {
		taker, _ = outHandler.(Taker)
	}

	var n int
	var err error
	if taker != nil {
		n = len(buf)
		err = taker.Take(buf)
	} else {
		n, err = outHandler.Write(buf)
	}

	if traceIo {
		goavpipe.Log.Debug("OutWriter written", "n", n, "error", err)
	}
	return n, err
}

//export AVPipeSeekOutput
func AVPipeSeekOutput(handler C.int64_t, fd C.int64_t, offset C.int64_t, whence C.int) C.int64_t {
	h := getCIOHandler(int64(handler))
	if h == nil {
		return C.int64_t(-1)
	}
	n, err := h.OutSeeker(fd, offset, whence)
	if err != nil {
		return C.int64_t(-1)
	}
	return C.int64_t(n)
}

//export AVPipeSeekMuxOutput
func AVPipeSeekMuxOutput(fd C.int64_t, offset C.int64_t, whence C.int) C.int64_t {
	outHandler := goavpipe.Globals.GetMuxOutputHandler(int64(fd))
	if outHandler == nil {
		return C.int64_t(-1)
	}

	n, err := outHandler.Seek(int64(offset), int(whence))
	if err != nil {
		return C.int64_t(-1)
	}
	return C.int64_t(n)
}

func (h *ioHandler) OutSeeker(fd C.int64_t, offset C.int64_t, whence C.int) (int64, error) {
	outHandler := h.getOutTable(int64(fd))
	n, err := outHandler.Seek(int64(offset), int(whence))
	goavpipe.Log.Debug("OutSeeker", "err", err)
	return n, err
}

//export AVPipeCloseOutput
func AVPipeCloseOutput(handler C.int64_t, fd C.int64_t) C.int {
	return C.int(AVPipeCloseOutputGo(int64(handler), int64(fd)))
}

func AVPipeCloseOutputGo(handler int64, fd int64) int {
	h := getCIOHandler(handler)
	if h == nil {
		return -1
	}
	defer h.putOutTable(fd, nil)
	err := h.OutCloser(C.int64_t(fd))
	if err != nil {
		return -1
	}

	goavpipe.Log.Debug("AVPipeCloseOutput()", "fd", fd)

	return 0
}

//export AVPipeCloseMuxOutput
func AVPipeCloseMuxOutput(fd C.int64_t) C.int {
	outHandler := goavpipe.Globals.GetMuxOutputHandler(int64(fd))
	if outHandler == nil {
		return C.int(-1)
	}
	defer goavpipe.DeleteMuxOutputHandler(int64(fd))

	err := outHandler.Close()
	if err != nil {
		return C.int(-1)
	}

	return C.int(0)
}

func (h *ioHandler) OutCloser(fd C.int64_t) error {
	outHandler := h.getOutTable(int64(fd))
	if outHandler == nil {
		goavpipe.Log.Warn("OutCloser() outHandler already closed", "fd", int64(fd))
		return nil
	}
	err := outHandler.Close()
	goavpipe.Log.Debug("OutCloser()", "fd", int64(fd), "error", err)
	return err
}

//export AVPipeStatOutput
func AVPipeStatOutput(handler C.int64_t,
	fd C.int64_t,
	stream_index C.int,
	buf_type C.avpipe_buftype_t,
	avp_stat C.avp_stat_t,
	stat_args unsafe.Pointer) C.int {

	h := getCIOHandler(int64(handler))
	if h == nil {
		return C.int(-1)
	}

	err := h.OutStat(fd, stream_index, buf_type, avp_stat, stat_args)
	if err != nil {
		return C.int(-1)
	}

	return C.int(0)
}

//export AVPipeStatMuxOutput
func AVPipeStatMuxOutput(fd C.int64_t, stream_index C.int, avp_stat C.avp_stat_t, stat_args unsafe.Pointer) C.int {
	outHandler := goavpipe.Globals.GetMuxOutputHandler(int64(fd))
	if outHandler == nil {
		return C.int(-1)
	}

	streamIndex := (int)(stream_index)
	var err error
	switch avp_stat {
	case C.out_stat_bytes_written:
		statArgs := *(*uint64)(stat_args)
		err = outHandler.Stat(streamIndex, goavpipe.MuxSegment, goavpipe.AV_OUT_STAT_BYTES_WRITTEN, &statArgs)
	case C.out_stat_encoding_end_pts:
		statArgs := *(*uint64)(stat_args)
		err = outHandler.Stat(streamIndex, goavpipe.MuxSegment, goavpipe.AV_OUT_STAT_ENCODING_END_PTS, &statArgs)
	}

	if err != nil {
		return C.int(-1)
	}

	return C.int(0)
}

type EncodingFrameStats struct {
	TotalFramesWritten int64 `json:"total_frames_written"`   // Total number of frames encoded in xc session
	FramesWritten      int64 `json:"segment_frames_written"` // Number of frames encoded in current segment
	// LastPts is the pts of the frame this stat reports, as handed to the muxer, in TimeBaseNum/TimeBaseDen
	// (the output stream's time base). Frames are written in decode order, so with B-frames it is not
	// monotonic: the written head is the maximum seen.
	LastPts     int64 `json:"last_pts"`
	TimeBaseNum int   `json:"time_base_num"`
	TimeBaseDen int   `json:"time_base_den"`
}

func (h *ioHandler) OutStat(fd C.int64_t,
	stream_index C.int,
	av_type C.avpipe_buftype_t,
	avp_stat C.avp_stat_t,
	stat_args unsafe.Pointer) error {

	var err error
	outHandler := h.getOutTable(int64(fd))
	if outHandler == nil {
		return fmt.Errorf("OutStat nil handler, fd=%d", int64(fd))
	}

	streamIndex := (int)(stream_index)
	avType := getAVType(C.int(av_type))
	switch avp_stat {
	case C.out_stat_bytes_written:
		statArgs := *(*uint64)(stat_args)
		err = outHandler.Stat(streamIndex, avType, goavpipe.AV_OUT_STAT_BYTES_WRITTEN, &statArgs)
	case C.out_stat_encoding_end_pts:
		statArgs := *(*uint64)(stat_args)
		err = outHandler.Stat(streamIndex, avType, goavpipe.AV_OUT_STAT_ENCODING_END_PTS, &statArgs)
	case C.out_stat_start_file:
		statArgs := *(*int)(stat_args)
		err = outHandler.Stat(streamIndex, avType, goavpipe.AV_OUT_STAT_START_FILE, &statArgs)
	case C.out_stat_end_file:
		statArgs := *(*int)(stat_args)
		err = outHandler.Stat(streamIndex, avType, goavpipe.AV_OUT_STAT_END_FILE, &statArgs)
	case C.out_stat_frame_written:
		encodingFramesStats := (*C.encoding_frame_stats_t)(stat_args)
		statArgs := &EncodingFrameStats{
			TotalFramesWritten: int64(encodingFramesStats.total_frames_written),
			FramesWritten:      int64(encodingFramesStats.frames_written),
			LastPts:            int64(encodingFramesStats.last_pts),
			TimeBaseNum:        int(encodingFramesStats.time_base_num),
			TimeBaseDen:        int(encodingFramesStats.time_base_den),
		}
		err = outHandler.Stat(streamIndex, avType, goavpipe.AV_OUT_STAT_FRAME_WRITTEN, statArgs)
	}

	return err
}

//export GenerateAndRegisterHandle
func GenerateAndRegisterHandle() C.int32_t {
	handle := generateI32Handle()
	goavpipe.AssociateGIDWithHandle(handle)
	return C.int32_t(handle)
}

//export AssociateCThreadWithHandle
func AssociateCThreadWithHandle(handle C.int32_t) C.int {
	if int32(handle) == 0 {
		return C.int(0)
	}
	goavpipe.AssociateGIDWithHandle(int32(handle))
	return C.int(0)
}

//export CLog
func CLog(msg *C.char) C.int {
	m := C.GoString((*C.char)(unsafe.Pointer(msg)))
	goavpipe.Log.Info(m)
	return C.int(0)
}

//export CDebug
func CDebug(msg *C.char) C.int {
	m := C.GoString((*C.char)(unsafe.Pointer(msg)))
	goavpipe.Log.Debug(m)
	return C.int(len(m))
}

//export CInfo
func CInfo(msg *C.char) C.int {
	m := C.GoString((*C.char)(unsafe.Pointer(msg)))
	goavpipe.Log.Info(m)
	return C.int(len(m))
}

//export CWarn
func CWarn(msg *C.char) C.int {
	m := C.GoString((*C.char)(unsafe.Pointer(msg)))
	goavpipe.Log.Warn(m)
	return C.int(len(m))
}

//export CError
func CError(msg *C.char) C.int {
	m := C.GoString((*C.char)(unsafe.Pointer(msg)))
	goavpipe.Log.Error(m)
	return C.int(len(m))
}

func SetCLoggers() {
	C.set_loggers()
}

// GetVersion ...
func Version() string {
	return C.GoString((*C.char)(unsafe.Pointer(C.avpipe_version())))
}

func getCParams(params *goavpipe.XcParams) (*C.xcparams_t, error) {
	if len(params.VerticalData) > 0 && params.VerticalDataReader != nil {
		return nil, fmt.Errorf("VerticalData and VerticalDataReader are mutually exclusive")
	}
	if params.VerticalDataReader != nil && params.Vertical == 0 {
		return nil, fmt.Errorf("VerticalDataReader requires vertical cropping to be enabled")
	}

	extractImagesSize := len(params.ExtractImagesTs)

	// same field order as avpipe_xc.h
	cparams := &C.xcparams_t{
		url:                       C.CString(params.Url),
		format:                    C.CString(params.Format),
		start_time_ts:             C.int64_t(params.StartTimeTs),
		start_pts:                 C.int64_t(params.StartPts),
		duration_ts:               C.int64_t(params.DurationTs),
		start_segment_str:         C.CString(params.StartSegmentStr),
		video_bitrate:             C.int(params.VideoBitrate),
		audio_bitrate:             C.int(params.AudioBitrate),
		sample_rate:               C.int(params.SampleRate),
		crf_str:                   C.CString(params.CrfStr),
		preset:                    C.CString(params.Preset),
		rc_max_rate:               C.int(params.RcMaxRate),
		rc_buffer_size:            C.int(params.RcBufferSize),
		audio_seg_duration_ts:     C.int64_t(params.AudioSegDurationTs),
		video_seg_duration_ts:     C.int64_t(params.VideoSegDurationTs),
		seg_duration:              C.CString(params.SegDuration),
		start_fragment_index:      C.int(params.StartFragmentIndex),
		force_keyint:              C.int(params.ForceKeyInt),
		ecodec:                    C.CString(params.Ecodec),
		ecodec2:                   C.CString(params.Ecodec2),
		dcodec:                    C.CString(params.Dcodec),
		dcodec2:                   C.CString(params.Dcodec2),
		enc_height:                C.int(params.EncHeight),
		enc_width:                 C.int(params.EncWidth),
		crypt_iv:                  C.CString(params.CryptIV),
		crypt_key:                 C.CString(params.CryptKey),
		crypt_kid:                 C.CString(params.CryptKID),
		crypt_key_url:             C.CString(params.CryptKeyURL),
		crypt_scheme:              C.crypt_scheme_t(params.CryptScheme),
		xc_type:                   C.xc_type_t(params.XcType),
		watermark_text:            C.CString(params.WatermarkText),
		watermark_timecode:        C.CString(params.WatermarkTimecode),
		watermark_timecode_rate:   C.float(params.WatermarkTimecodeRate),
		watermark_xloc:            C.CString(params.WatermarkXLoc),
		watermark_yloc:            C.CString(params.WatermarkYLoc),
		watermark_relative_sz:     C.float(params.WatermarkRelativeSize),
		watermark_font_color:      C.CString(params.WatermarkFontColor),
		watermark_shadow:          C.int(0),
		watermark_shadow_color:    C.CString(params.WatermarkShadowColor),
		watermark_overlay:         C.CString(params.WatermarkOverlay),
		watermark_overlay_len:     C.int(params.WatermarkOverlayLen),
		watermark_overlay_type:    C.image_type(params.WatermarkOverlayType),
		n_audio:                   C.int(len(params.AudioIndex)),
		channel_layout:            C.int(params.ChannelLayout),
		stream_id:                 C.int(params.StreamId),
		bypass_transcoding:        C.int(0),
		seekable:                  C.int(0),
		max_cll:                   C.CString(params.MaxCLL),
		master_display:            C.CString(params.MasterDisplay),
		video_layout:              C.int(params.VideoLayout),
		bitdepth:                  C.int(params.BitDepth),
		mux_spec:                  C.CString(params.MuxingSpec),
		sync_audio_to_stream_id:   C.int(params.SyncAudioToStreamId),
		gpu_index:                 C.int(params.GPUIndex),
		listen:                    C.int(0),
		connection_timeout:        C.int(params.ConnectionTimeout),
		filter_descriptor:         C.CString(params.FilterDescriptor),
		skip_decoding:             C.int(0),
		use_preprocessed_input:    C.int(0),
		extract_image_interval_ts: C.int64_t(params.ExtractImageIntervalTs),
		extract_images_sz:         C.int(extractImagesSize),
		video_time_base:           C.int(params.VideoTimeBase),
		video_frame_duration_ts:   C.int(params.VideoFrameDurationTs),
		rotate:                    C.int(params.Rotate),
		profile:                   C.CString(params.Profile),
		level:                     C.int(params.Level),
		video_refs:                C.int(params.VideoRefs),
		deinterlace:               C.dif_type(params.Deinterlace),
		timecode:                  C.CString(params.Timecode),
		vertical:                  C.vertical_type(params.Vertical),
		fade:                      C.CString(params.Fade),
		fade_start_frame:          C.int(params.FadeStartFrame),
		fade_end_frame:            C.int(params.FadeEndFrame),
		fade_level_1:              C.double(params.FadeLevel1),
		fade_level_2:              C.double(params.FadeLevel2),

		// All boolean params are handled below
	}

	if params.BypassTranscoding {
		cparams.bypass_transcoding = C.int(1)
	}

	if params.Seekable {
		cparams.seekable = C.int(1)
	}

	if params.WatermarkShadow {
		cparams.watermark_shadow = C.int(1)
	}

	if params.ForceEqualFDuration {
		cparams.force_equal_fduration = C.int(1)
	}

	if params.PreserveDolbyVision {
		cparams.preserve_dolby_vision = C.int(1)
	}

	if params.InputCfg.CopyMode == goavpipe.CopyModeRemuxed {
		cparams.copy_mpegts = C.int(1)
	}

	cparams.anc_stream_id = C.int(params.AncStreamId)

	if params.InputCfg.BypassLibavReader {
		cparams.use_preprocessed_input = C.int(1)
	}

	if params.SkipDecoding {
		cparams.skip_decoding = C.int(1)
	}

	if params.Listen {
		cparams.listen = C.int(1)
	}

	if int32(len(params.AudioIndex)) > MaxAudioMux {
		return nil, fmt.Errorf("Invalid number of audio streams NumAudio=%d", len(params.AudioIndex))
	}

	if params.DebugFrameLevel {
		cparams.debug_frame_level = C.int(1)
	}

	for i := 0; i < len(params.AudioIndex); i++ {
		cparams.audio_index[i] = C.int(params.AudioIndex[i])
	}

	if extractImagesSize > 0 {
		C.init_extract_images((*C.xcparams_t)(unsafe.Pointer(cparams)),
			C.int(extractImagesSize))
		for i := 0; i < extractImagesSize; i++ {
			C.set_extract_images((*C.xcparams_t)(unsafe.Pointer(cparams)),
				C.int(i), C.int64_t(params.ExtractImagesTs[i]))
		}
	}

	if len(params.VerticalData) > 0 {
		rc := C.init_vertical_data((*C.xcparams_t)(unsafe.Pointer(cparams)),
			(*C.uint8_t)(unsafe.Pointer(&params.VerticalData[0])),
			C.int(len(params.VerticalData)))
		if err := avpipeError(rc); err != nil {
			return nil, fmt.Errorf("failed to copy vertical data (%d bytes): %w",
				len(params.VerticalData), err)
		}
	}

	if params.Overlay != nil {
		if err := setCOverlay(cparams, params.Overlay); err != nil {
			freeCOverlay(cparams)
			return nil, fmt.Errorf("overlay: %w", err)
		}
	}

	return cparams, nil
}

func initCVerticalDataReader(cparams *C.xcparams_t, h *verticalDataReaderHandle) {
	if h == nil {
		return
	}

	C.init_vertical_data_reader(
		(*C.xcparams_t)(unsafe.Pointer(cparams)),
		C.uintptr_t(h.handle),
	)
}

func generateI32Handle() int32 {
	// avpipe treats negative handles as evidence of an error, so we generate a non-negative handle
	return rand.Int31()
}

// Xc runs a one-shot transcode job and blocks until it completes. Use this for
// short-lived or non-cancellable operations such as DASH/HLS segment serving
// and image extraction. For long-running jobs that need mid-flight cancellation
// (e.g. mezzanine creation), use XcInit + XcRun + XcCancel instead.
// Takes ownership of params.VerticalDataReader, if set: it is closed before
// Xc returns, whatever the outcome.
func Xc(params *goavpipe.XcParams) error {
	const op = "avpipe.Xc"
	defer goavpipe.XCEnded()

	if params == nil {
		goavpipe.Log.Error(op, "reason", "nil params")
		return EAV_PARAM
	}
	goavpipe.Log.Debug(op, "XcParams", params)
	defer goavpipe.Globals.RemoveURLHandlers(params.Url)

	var verticalDataReader *verticalDataReaderHandle
	if params.VerticalDataReader != nil {
		verticalDataReader = newVerticalDataReaderHandle(params.VerticalDataReader, params.Url)
		defer func() {
			if closeErr := verticalDataReader.release(); closeErr != nil {
				goavpipe.Log.Warn(op, "reason", "failed to close vertical data reader", "err", closeErr)
			}
		}()
	}

	cleanupMvhevcRestore := func() {}
	if isMvhevcLayout(params) {
		cleanupMvhevcRestore = registerMvhevcRestoreURL(params.Url)
	}
	defer cleanupMvhevcRestore()

	cparams, err := getCParams(params)
	if err != nil {
		goavpipe.Log.Error(op, err, "reason", "bad params", "XcParams", params)
		return EAV_PARAM
	}
	defer freeCOverlay(cparams)
	initCVerticalDataReader(cparams, verticalDataReader)

	// The event source is owned here: closed and its handle deleted once xc returns
	eventSource, err := newEventSource(params)
	if err != nil {
		goavpipe.Log.Error(op, err, "reason", "bad params", "XcParams", params)
		return EAV_PARAM
	}
	if eventSource != nil {
		initCEventSource(cparams, eventSource)
		defer eventSource.release()
	}

	rc := C.xc((*C.xcparams_t)(unsafe.Pointer(cparams)))

	err = avpipeError(rc)
	if err != nil {
		goavpipe.Log.Error(op, err, "reason", "xc failed", "rc", rc, "XcParams", params)
	}
	return err
}

// Mux remuxes/packages an already-encoded stream into a container format.
// Equivalent to Xc but forces XcType = XcMux and calls C.mux instead of C.xc.
// Not cancellable.
func Mux(params *goavpipe.XcParams) error {
	const op = "avpipe.Mux"
	defer goavpipe.XCEnded()

	if params == nil {
		goavpipe.Log.Error(op, "reason", "nil params")
		return EAV_PARAM
	}
	params.XcType = goavpipe.XcMux
	goavpipe.Log.Debug(op, "XcParams", params)
	defer goavpipe.Globals.RemoveURLHandlers(params.Url)

	cparams, err := getCParams(params)
	if err != nil {
		goavpipe.Log.Error(op, err, "reason", "bad params", "XcParams", params)
		return EAV_PARAM
	}
	defer freeCOverlay(cparams)

	rc := C.mux((*C.xcparams_t)(unsafe.Pointer(cparams)))

	err = avpipeError(rc)
	if err != nil {
		goavpipe.Log.Error(op, "reason", "mux failed", "rc", rc, "XcParams", params)
	}
	return err
}

func ChannelLayoutName(nbChannels, channelLayout int) string {
	channelName := C.avpipe_channel_name(C.int(nbChannels), C.int(channelLayout))
	if unsafe.Pointer(channelName) != C.NULL {
		channelLayoutName := C.GoString((*C.char)(unsafe.Pointer(channelName)))
		return channelLayoutName
	}

	return ""
}

func ChannelLayout(name string) (mask int) {
	var channelLayout C.AVChannelLayout
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	if rc := C.av_channel_layout_from_string(&channelLayout, cName); rc != 0 {
		goavpipe.Log.Error("ChannelLayout()", "reason", "av_channel_layout_from_string failed", "rc", rc, "name", name)
	} else {
		mask = int(C.get_channel_layout_mask(&channelLayout))
	}
	return
}

func GetPixelFormatName(pixFmt int) string {
	pName := C.get_pix_fmt_name(C.int(pixFmt))
	if unsafe.Pointer(pName) != C.NULL {
		pixelFormatName := C.GoString((*C.char)(unsafe.Pointer(pName)))
		return pixelFormatName
	}

	return ""
}

func GetProfileName(codecId int, profile int) string {
	pName := C.get_profile_name(C.int(codecId), C.int(profile))
	if unsafe.Pointer(pName) != C.NULL {
		profileName := C.GoString((*C.char)(unsafe.Pointer(pName)))
		return profileName
	}

	return ""
}

// Probe runs the C libavformat probe and optionally enhances the output with mp4 specific codec info
// PENDING(SS) Should move this function to avpipe_probe.go
func Probe(params *goavpipe.XcParams) (*goavpipe.ProbeInfo, error) {
	const op = "avpipe.Probe"

	if params == nil {
		goavpipe.Log.Error(op, "reason", "nil params")
		return nil, EAV_PARAM
	}
	goavpipe.Log.Debug(op, "XcParams", params)
	defer goavpipe.Globals.RemoveURLHandlers(params.Url)

	cparams, err := getCParams(params)
	if err != nil {
		goavpipe.Log.Error(op, err, "reason", "bad params", "XcParams", params)
		return nil, EAV_PARAM
	}
	defer freeCOverlay(cparams)

	// Extract MP4 codec info before the C probe while the input opener is still accessible.
	// After C.probe returns, InCloser has already fired and cleared the URL table entry, so
	// extractCodecInfoForProbe would fail to re-open. The handle is kept open so that C.probe can
	// open the same resource concurrently; it is closed via defer when Probe returns.
	//
	// This sequence is designed to work in the Content Fabric context:
	// - we have one req context per URL and one part reader
	// - we create two 'input contexts' pointing to the same reader
	//
	// In order to make this work we implement this sequence:
	// - open the handler for the MP4 extraction first (don't close)
	// - seek back to 0
	// - invoke the C.Probe which opens its own handle then closes its own handle via callbacks
	// - finally close the MP4 extraction handle
	var codecInfos []*mp4e.CodecInfo
	if params.Seekable {
		inputOpener := goavpipe.GetInputOpener(params.Url)
		if inputOpener == nil {
			goavpipe.Log.Debug("MP4 parsing skipped: no input opener", "url", params.Url, "op", op)
		} else if h, openErr := inputOpener.Open(goavpipe.Globals.GetNextFD(), params.Url); openErr != nil {
			goavpipe.Log.Warn("input media open failed", "url", params.Url, "error", openErr, "op", op)
		} else {
			defer func() { _ = h.Close() }()
			if codecInfos, err = extractCodecInfoForProbe(h); err != nil {
				goavpipe.Log.Info("could not extract codec info (expected if input is not MP4)",
					"url", params.Url, "reason", err.Error(), "op", op)
			}
		}
	}

	var cprobe *C.xcprobe_t
	var nStreams C.int

	rc := C.probe((*C.xcparams_t)(unsafe.Pointer(cparams)), (**C.xcprobe_t)(unsafe.Pointer(&cprobe)), (*C.int)(unsafe.Pointer(&nStreams)))
	err = avpipeError(rc)
	if err != nil {
		goavpipe.Log.Error(op, "reason", "probe failed", "rc", rc, "XcParams", params)
		return nil, err
	}

	probeInfo := &goavpipe.ProbeInfo{}
	probeInfo.Streams = make([]goavpipe.StreamInfo, int(nStreams))
	probeArray := (*[1 << 10]C.stream_info_t)(unsafe.Pointer(cprobe.stream_info))
	for i := 0; i < int(nStreams); i++ {
		stream := &probeInfo.Streams[i]
		cs := &probeArray[i]
		stream.StreamIndex = int(cs.stream_index)
		stream.StreamId = int(cs.stream_id)
		stream.CodecType = goavpipe.AVMediaTypeNames[goavpipe.AVMediaType(cs.codec_type)]
		stream.CodecID = int(cs.codec_id)
		stream.CodecName = C.GoString((*C.char)(unsafe.Pointer(&cs.codec_name)))
		stream.CodecTagString = C.GoString((*C.char)(unsafe.Pointer(&cs.codec_tag_string)))
		stream.DurationTs = int64(cs.duration_ts)
		stream.TimeBase = big.NewRat(int64(cs.time_base.num), int64(cs.time_base.den))
		stream.NBFrames = int64(cs.nb_frames)
		stream.StartTime = int64(cs.start_time)
		if int64(cs.avg_frame_rate.den) != 0 {
			stream.AvgFrameRate = big.NewRat(int64(cs.avg_frame_rate.num), int64(cs.avg_frame_rate.den))
		} else {
			stream.AvgFrameRate = big.NewRat(int64(cs.avg_frame_rate.num), int64(1))
		}
		if int64(cs.frame_rate.den) != 0 {
			stream.FrameRate = big.NewRat(int64(cs.frame_rate.num), int64(cs.frame_rate.den))
		} else {
			stream.FrameRate = big.NewRat(int64(cs.frame_rate.num), int64(1))
		}
		stream.SampleRate = int(cs.sample_rate)
		stream.Channels = int(cs.channels)
		if stream.CodecType == "audio" {
			stream.ChannelLayout = int(cs.channel_layout)
			stream.ChannelLayoutName = ChannelLayoutName(stream.Channels, stream.ChannelLayout)
		}
		stream.BitRate = int64(cs.bit_rate)
		stream.HasBFrames = cs.has_b_frames > 0
		stream.Width = int(cs.width)
		stream.Height = int(cs.height)
		if stream.CodecType == "video" {
			pixFmt := int(cs.pix_fmt)
			stream.PixFmt = &pixFmt
		}
		if int64(cs.sample_aspect_ratio.den) != 0 {
			stream.SampleAspectRatio = big.NewRat(int64(cs.sample_aspect_ratio.num), int64(cs.sample_aspect_ratio.den))
		} else {
			stream.SampleAspectRatio = big.NewRat(int64(cs.sample_aspect_ratio.num), int64(1))
		}
		if int64(cs.display_aspect_ratio.den) != 0 {
			stream.DisplayAspectRatio = big.NewRat(int64(cs.display_aspect_ratio.num), int64(cs.display_aspect_ratio.den))
		} else {
			stream.DisplayAspectRatio = big.NewRat(int64(cs.display_aspect_ratio.num), int64(1))
		}
		stream.FieldOrder = goavpipe.AVFieldOrderNames[goavpipe.AVFieldOrder(cs.field_order)]
		// AV_PROFILE_UNKNOWN = AV_LEVEL_UNKNOWN = -99; normalize to 0 so
		// the omitempty tag on Profile/Level actually omits unknown values.
		// Use the raw value for GetProfileName so FFmpeg sees the real sentinel.
		rawProfile := int(cs.profile)
		if rawProfile != -99 {
			stream.Profile = rawProfile
		}
		if l := int(cs.level); l != -99 {
			stream.Level = l
		}
		stream.ProfileName = GetProfileName(stream.CodecID, rawProfile)

		stream.ColorPrimaries = C.GoString((*C.char)(unsafe.Pointer(&cs.color_primaries)))
		stream.ColorTransfer = C.GoString((*C.char)(unsafe.Pointer(&cs.color_transfer)))
		stream.ColorSpace = C.GoString((*C.char)(unsafe.Pointer(&cs.color_space)))
		stream.ColorRange = C.GoString((*C.char)(unsafe.Pointer(&cs.color_range)))
		stream.MasteringDisplay = C.GoString((*C.char)(unsafe.Pointer(&cs.mastering_display)))
		stream.MaxCLL = C.GoString((*C.char)(unsafe.Pointer(&cs.max_cll)))
		stream.Stereo3DType = C.GoString((*C.char)(unsafe.Pointer(&cs.stereo3d_type)))

		rot := float64(cs.side_data.display_matrix.rotation)
		if rot != 0.0 {
			stream.SideData = make([]interface{}, 1)
			stream.SideData[0] = goavpipe.SideDataDisplayMatrix{
				Type:       "Display Matrix",
				Rotation:   rot,
				RotationCw: float64(cs.side_data.display_matrix.rotation_cw),
			}
		}

		if cs.dovi.present != 0 {
			dovi := &avdesc.DOVIInfo{
				VersionMajor:            int(cs.dovi.dv_version_major),
				VersionMinor:            int(cs.dovi.dv_version_minor),
				Profile:                 int(cs.dovi.dv_profile),
				Level:                   int(cs.dovi.dv_level),
				RPUPresent:              cs.dovi.rpu_present_flag != 0,
				ELPresent:               cs.dovi.el_present_flag != 0,
				BLPresent:               cs.dovi.bl_present_flag != 0,
				BLSignalCompatibilityID: int(cs.dovi.dv_bl_signal_compatibility_id),
			}
			dovi.FourCC = avdesc.DOVIFourCC(stream.CodecTagString)
			stream.DOVI = dovi
		}

		if cs.ec3_joc != 0 {
			stream.DolbyAtmos = true
		}

		// Convert AVDictionary data to Tags of type map[string]string using the built in av_dict_get() iterator
		dict := (*C.AVDictionary)(unsafe.Pointer(cs.tags))
		emptyKey := C.CString("")
		var tag *C.AVDictionaryEntry = (*C.AVDictionaryEntry)(unsafe.Pointer(C.av_dict_get(dict, emptyKey, (*C.AVDictionaryEntry)(nil), C.AV_DICT_IGNORE_SUFFIX)))
		if tag != nil {
			stream.Tags = map[string]string{}
			for tag != nil {
				stream.Tags[C.GoString((*C.char)(unsafe.Pointer(tag.key)))] = C.GoString((*C.char)(unsafe.Pointer(tag.value)))
				tag = (*C.AVDictionaryEntry)(unsafe.Pointer(C.av_dict_get(dict, emptyKey, tag, C.AV_DICT_IGNORE_SUFFIX)))
			}
		}
		C.free(unsafe.Pointer(emptyKey))
		C.av_dict_free(&dict)
	}

	probeInfo.Format.FormatName = C.GoString((*C.char)(unsafe.Pointer(cprobe.container_info.format_name)))
	probeInfo.Format.Duration = float64(cprobe.container_info.duration)

	if codecInfos != nil {
		enhanceStreamInfo(probeInfo.Streams, codecInfos)
	}

	C.free(unsafe.Pointer(cprobe.stream_info))
	C.free(unsafe.Pointer(cprobe))

	return probeInfo, nil
}

// cancelableInputOpener is implemented by BypassLibavReader input openers that run their own Go network read loop
// (mpegts/custom). XcCancel uses it to unblock a read that is parked on a dead source: C.xc_cancel only cancels the
// ffmpeg/libav side, so without this the Go read loop stays blocked until it times out on its own and live/stop hangs.
type cancelableInputOpener interface {
	CancelInput()
}

// cancelableInputOpeners maps a live transcode handle to its cancelable input opener. Registered by XcInit when
// BypassLibavReader is set, removed when XcRun completes.
var cancelableInputOpeners sync.Map // int32 handle -> cancelableInputOpener

// xcJob represents the state of an avpipe 'xc' job
// PENDING(SS) - currently only URL mapping but planning to consolidate all job state here
type xcJob struct {
	url                string
	verticalDataReader *verticalDataReaderHandle
	eventSource        *eventSourceHandle // closed by XcCancel, released by XcFini
}

var (
	xcJobsMu sync.Mutex
	xcJobs   = make(map[int32]*xcJob)
)

// putXCJob stores the xcJob in the global map keyed by handle. It is used to track jobs for cancellation and cleanup.
func putXCJob(handle int32, job *xcJob) {
	xcJobsMu.Lock()
	xcJobs[handle] = job
	xcJobsMu.Unlock()
}

// takeXCJob removes the xcJob from the global map keyed by handle and returns it. It is used to retrieve jobs for
// cancellation and cleanup.
func takeXCJob(handle int32) (*xcJob, bool) {
	xcJobsMu.Lock()
	defer xcJobsMu.Unlock()

	job, ok := xcJobs[handle]
	if ok {
		delete(xcJobs, handle)
	}
	return job, ok
}

func getXCJob(handle int32) (*xcJob, bool) {
	xcJobsMu.Lock()
	defer xcJobsMu.Unlock()

	job, ok := xcJobs[handle]
	return job, ok
}

// XcInit initializes a transcode job and returns a handle for it. The actual
// transcoding is started by XcRun(handle) and can be interrupted at any time
// via XcCancel(handle). Every successful XcInit must be paired with XcFini
// after XcRun returns. Use this two-phase form instead of Xc when the caller
// needs cancellation support (e.g. mezzanine creation driven by an LRO).
// Also sets up the MPEGTS sequential opener for live-stream inputs when
// params.UseCustomLiveReader is set.
// Takes ownership of params.VerticalDataReader, if set: it is closed when
// XcInit fails, by XcCancel, and by XcFini.
func XcInit(params *goavpipe.XcParams) (handle int32, retErr error) {
	const op = "avpipe.XcInit"

	if params == nil {
		goavpipe.Log.Error(op, "reason", "nil params")
		return -1, EAV_PARAM
	}
	goavpipe.Log.Debug(op, "XcParams", params)

	eventSource, err := newEventSource(params)
	if err != nil {
		goavpipe.Log.Error(op, err, "reason", "bad params", "XcParams", params)
		return -1, EAV_PARAM
	}
	job := &xcJob{url: params.Url, eventSource: eventSource}
	if params.VerticalDataReader != nil {
		job.verticalDataReader = newVerticalDataReaderHandle(params.VerticalDataReader, params.Url)
	}
	defer func() {
		if retErr != nil {
			// Failures don't return a handle so XcFini cannot be called
			if job.verticalDataReader != nil {
				_ = job.verticalDataReader.release()
			}
			if job.eventSource != nil {
				job.eventSource.release()
			}
			goavpipe.Globals.RemoveURLHandlers(job.url)
		}
	}()

	seqOpenerF := func(inFd int64) mpegts.SequentialOpener {
		// We use 99 as the streamID for mpegts output to avoid collisions with other streams
		// In theory, this writer should not need a streamID, as the mpegts segments are actually a
		// mux of all streams, but the Writing interface requires a streamID.
		return NewAVPipeSequentialOutWriter(inFd, 99, goavpipe.MpegtsSegment)
	}

	if params.InputCfg.CopyMode == goavpipe.CopyModeRawOnly {
		if params.Vertical != 0 || params.VerticalDataReader != nil {
			return -1, errors.E("XcInit", errors.K.Invalid.Default(), "vertical crop requires transcoding")
		}
		goavpipe.Log.Info("initializing bypass processor", "copy_mode", params.InputCfg.CopyMode)
		// Bypass ffmpeg completely and copy the stream verbatim to parts
		bypassProcessor, err := mpegts.NewBypassProcessor(params, seqOpenerF)
		if err != nil {
			return -1, errors.E("XcInit", errors.K.Invalid.Default(), err)
		}
		handle = goavpipe.Globals.InitBypassProcessor(bypassProcessor)
		putXCJob(handle, job)
		return handle, nil
	}

	var bypassOpener goavpipe.InputOpener
	if params.InputCfg.BypassLibavReader {
		var err error
		bypassOpener, err = mpegts.NewAutoInputOpener(params, seqOpenerF)
		if err != nil {
			goavpipe.Log.Error(op, err, "XcParams", params)
			return -1, EAV_PARAM
		}
		goavpipe.InitUrlIOHandlerIfNotPresent(params.Url, bypassOpener, nil)
	}

	cparams, err := getCParams(params)
	if err != nil {
		goavpipe.Log.Error(op, err, "reason", "bad params", "XcParams", params)
		return -1, EAV_PARAM
	}
	defer freeCOverlay(cparams)
	initCVerticalDataReader(cparams, job.verticalDataReader)
	initCEventSource(cparams, job.eventSource)

	var cHandle C.int32_t
	rc := C.xc_init((*C.xcparams_t)(unsafe.Pointer(cparams)), (*C.int32_t)(unsafe.Pointer(&cHandle)))
	err = avpipeError(rc)
	if err != nil {
		goavpipe.Log.Error(op, "reason", "xc_init failed", "rc", rc, "XcParams", params)
		return -1, err
	}
	handle = int32(cHandle)

	// Track the input opener by handle so XcCancel can unblock its Go read loop (see cancelableInputOpener).
	if c, ok := bypassOpener.(cancelableInputOpener); ok {
		cancelableInputOpeners.Store(handle, c)
	}

	if isMvhevcLayout(params) {
		registerMvhevcRestoreHandle(handle, params.Url)
	}

	putXCJob(handle, job)
	return handle, nil
}

// XcRun starts the transcode job previously initialized by XcInit and blocks
// until it completes or is cancelled via XcCancel.
func XcRun(handle int32) (runErr error) {
	defer goavpipe.XCEnded()

	if handle < -1 {
		processor, ok := goavpipe.Globals.GetBypassProcessor(handle)
		if !ok {
			return EAV_BAD_HANDLE
		}
		defer func() {
			goavpipe.Globals.DeleteBypassProcessor(handle)
		}()
		fd, _ := AVPipeOpenInputGo(processor.XcParams().Url)
		if fd < 0 {
			return EAV_OPEN_INPUT
		}
		defer func() {
			if rc := AVPipeCloseInput(C.int64_t(fd)); rc != 0 {
				closeErr := errors.E(
					"XcRun",
					errors.K.IO.Default(),
					"reason", "failed to close raw-only input",
					"fd", fd,
				)
				runErr = errors.Append(runErr, closeErr)
			}
		}()
		err := processor.Start(fd)
		if err != nil {
			return err
		}
		processor.Wait()
		_, err = processor.Status()
		if errors.Is(err, context.Canceled) {
			return EAV_CANCELLED
		}
		return err
	}

	defer unregisterMvhevcRestoreHandle(handle)
	if handle < 0 {
		return EAV_BAD_HANDLE
	}
	defer cancelableInputOpeners.Delete(handle)
	goavpipe.AssociateGIDWithHandle(handle)
	rc := C.xc_run(C.int32_t(handle))
	if rc == 0 {
		return nil
	}

	return avpipeError(rc)
}

// XcFini releases job state for jobs created with XcInit. Every successful XcInit must be paired with XcFini, including
// when XcRun fails or is cancelled with XcCancel. Call it only once XcRun has returned (or without running at all):
// it frees state the running job still uses - the job's output handlers and the VerticalDataReader handle the C
// side reads through. A read through a handle XcFini has already released fails rather than crashing, but the job's
// outputs are gone with the handlers.
func XcFini(handle int32) error {
	job, ok := takeXCJob(handle)
	if !ok {
		return EAV_BAD_HANDLE
	}

	goavpipe.Globals.RemoveURLHandlers(job.url)
	if job.verticalDataReader != nil {
		if err := job.verticalDataReader.release(); err != nil {
			goavpipe.Log.Warn("XcFini", "reason", "failed to close vertical data reader", "err", err)
		}
	}
	if job.eventSource != nil {
		job.eventSource.release()
	}
	return nil
}

// XcCancel interrupts a transcode job started with XcInit + XcRun.
// Safe to call from a different goroutine while XcRun is blocking.
func XcCancel(handle int32) error {
	if handle < -1 {
		processor, ok := goavpipe.Globals.GetBypassProcessor(handle)
		if !ok {
			return EAV_BAD_HANDLE
		}
		processor.Cancel()
		return nil
	}

	defer unregisterMvhevcRestoreHandle(handle)

	// Cancel the ffmpeg/libav side first (sets the cancel flag), then unblock the Go input read loop if this job uses a
	// BypassLibavReader opener. Without the latter, a read parked on a dead source (custom/mpegts input opener) keeps
	// xc_run blocked until the source read times out on its own, so XcCancel (and live/stop) would hang.
	rc := C.xc_cancel(C.int32_t(handle))
	if v, ok := cancelableInputOpeners.Load(handle); ok {
		v.(cancelableInputOpener).CancelInput()
	}
	if job, ok := getXCJob(handle); ok && job.verticalDataReader != nil {
		_ = job.verticalDataReader.cancel()
	}
	if job, ok := getXCJob(handle); ok && job.eventSource != nil {
		job.eventSource.cancel()
	}
	if rc == 0 {
		return nil
	}

	return EAV_CANCEL_FAILED
}

func H264GuessLevel(profile int, bitrate int64, framerate, width, height int) int {
	level := C.avpipe_h264_guess_level(
		C.int(profile),
		C.int64_t(bitrate),
		C.int(framerate),
		C.int(width),
		C.int(height))

	return int(level)
}

func H264GuessProfile(bitdepth, width, height int) int {
	profile := C.avpipe_h264_guess_profile(
		C.int(bitdepth),
		C.int(width),
		C.int(height))

	return int(profile)
}
