package goavpipe

import (
	"sync"

	"github.com/eluv-io/common-go/media/pktpool"
)

const traceIo bool = false

type InputOpener interface {
	// Open returns an InputHandler or an error
	// fd determines uniquely opening input.
	// url determines input string for transcoding
	Open(fd int64, url string) (InputHandler, error)
}

type InputHandler interface {
	// Read reads from input stream into buf.
	// Returns (0, nil) to indicate EOF.
	Read(buf []byte) (int, error)

	// Seek to specific offset of the input.
	Seek(offset int64, whence int) (int64, error)

	// Close the input.
	Close() error

	// Size returns the size of input, if the size is not known returns 0 or -1.
	Size() int64

	// Stat reports some stats
	Stat(streamIndex int, statType AVStatType, statArgs interface{}) error
}

// PacketReader is an optional capability that an InputHandler may implement to read directly into a pooled packet
// instead of a plain []byte. A caller that detects this (e.g. AVPipeReadInput) can read the payload once, into
// memory it can also hand off elsewhere via the pool's reference counting, instead of reading into a throwaway
// buffer and copying it a second time.
type PacketReader interface {
	ReadPacket() (pktpool.Resource, error)
}

type OutputOpener interface {
	// Open returns an OutputHandler or an error
	// h determines uniquely opening input.
	// fd determines uniquely opening output.
	//
	// streamIndex and segIndex name the output: segIndex counts the segments of one output stream from the
	// job's first; it is 0 for an output that is not a segment, -1 for a manifest and -2 for a key file.
	//
	// pts depends on outType:
	//   - An extracted image (FrameImage): the pts of the frame, as in the image's name.
	//   - A media segment (DASHVideoSegment, DASHAudioSegment, FMP4VideoSegment, FMP4AudioSegment, MP4Segment,
	//     MpegtsSegment): the pts of the segment's first frame as it is handed to the muxer, in the output
	//     stream's time base, which is the one the output's frame-written stats report
	//     (AV_OUT_STAT_FRAME_WRITTEN, EncodingFrameStats). It is on the job's output timeline, the one
	//     EncodingFrameStats.LastPts is on, and stays on it when the muxer restarts the timestamps inside
	//     each segment file ("fmp4-segment"). Frames are written in decode order, so the first frame is the
	//     segment's key frame. A muxer opens a segment's file while it writes that frame; a segment
	//     opened at another time has pts NoPts. That is the first segment of the formats that open it with
	//     the header, before any frame ("fmp4-segment", "segment"), and every segment of an MPEG-TS copy
	//     (MpegtsSegment), whose streams are interleaved by the muxer.
	//   - Anything else (init segments, manifests, whole-file outputs): 0.
	Open(h, fd int64, streamIndex, segIndex int, pts int64, outType AVType) (OutputHandler, error)
}

type MuxOutputOpener interface {
	// Open returns an OutputHandler or an error
	// url and fd determines uniquely opening output.
	Open(url string, fd int64, outType AVType) (OutputHandler, error)
}

type OutputHandler interface {
	// Write writes encoded stream to the output.
	Write(buf []byte) (int, error)

	// Seek to specific offset of the output.
	Seek(offset int64, whence int) (int64, error)

	// Close the output.
	Close() error

	// Stat reports some stats
	Stat(streamIndex int, avType AVType, statType AVStatType, statArgs interface{}) error
}

type BypassProcessor interface {
	Start(fd int64) error
	Cancel()
	Status() (running bool, err error)
	Wait()
	XcParams() *XcParams
}

// Global table of handlers
var gHandlers = make(map[int64]any)
var gMuxHandlers = make(map[int64]OutputHandler)
var gURLInputOpeners = make(map[string]InputOpener)           // Keeps InputOpener for specific URL
var gURLOutputOpeners = make(map[string]OutputOpener)         // Keeps OutputOpener for specific URL
var gURLMuxOutputOpeners = make(map[string]MuxOutputOpener)   // Keeps MuxOutputOpener for specific URL
var gURLOutputOpenersByHandler = make(map[int64]OutputOpener) // Keeps OutputOpener for specific URL
var gBypassProcessors = make(map[int32]BypassProcessor)       // Keeps processors that bypass libavpipe/ffmpeg

// gHandleNum is used for both FDs and handles so that they will not collide if misused.
var gHandleNum int64
var gMutex sync.Mutex
var gInputOpener InputOpener
var gOutputOpener OutputOpener
var gMuxOutputOpener MuxOutputOpener

// GlobalsT wraps the global variables used in avpipe. It should be gradually replaced in the
// future, but for now is a global singleton.
type GlobalsT struct{}

var Globals = &GlobalsT{}

func (g *GlobalsT) GetNextFD() int64 {
	gMutex.Lock()
	gHandleNum++
	fd := gHandleNum
	gMutex.Unlock()
	return fd
}

func (g *GlobalsT) AssignOutputOpener(opener OutputOpener) (fd int64) {
	gMutex.Lock()
	defer gMutex.Unlock()

	if opener == nil {
		return -1
	}

	gHandleNum++
	fd = gHandleNum
	gURLOutputOpenersByHandler[fd] = opener
	return fd
}

func (g *GlobalsT) PutCIOHandler(fd int64, h any) {
	gMutex.Lock()
	defer gMutex.Unlock()

	gHandlers[fd] = h
}

// GetCIOHandler returns an 'any' type so that it can exist with the rest of the globals, yet does
// not require C to be built.
func (g *GlobalsT) GetCIOHandler(fd int64) (any, bool) {
	gMutex.Lock()
	defer gMutex.Unlock()

	v, ok := gHandlers[fd]
	return v, ok
}

func (g *GlobalsT) DeleteCIOHandlerAndOutputOpeners(fd int64) {
	gMutex.Lock()
	defer gMutex.Unlock()

	delete(gHandlers, fd)
	delete(gURLOutputOpenersByHandler, fd)
}

// RemoveURLHandlers removes the per-URL input and output openers registered by
// InitUrlIOHandler (or InitUrlIOHandlerIfNotPresent) for the given URL.
//
// Callers set URL handlers immediately before starting a job — Xc, Mux, or
// Probe — and those functions are responsible for removing them when the job
// finishes (including on error). The typical call site is a deferred call at
// the top of the job function, placed after the URL handlers are known to be
// registered (i.e. after the early-return param-validation block but before
// the C call).
func (g *GlobalsT) RemoveURLHandlers(url string) {
	gMutex.Lock()
	defer gMutex.Unlock()

	delete(gURLInputOpeners, url)
	delete(gURLOutputOpeners, url)
}

func (g *GlobalsT) GetMuxOutputHandler(fd int64) OutputHandler {
	gMutex.Lock()
	defer gMutex.Unlock()

	return gMuxHandlers[fd]
}

// InitBypassProcessor initializes a processor that bypasses libavpipe/ffmpeg completely. The returned handle is
// negative to distinguish it from regular handles.
func (g *GlobalsT) InitBypassProcessor(processor BypassProcessor) int32 {
	gMutex.Lock()
	defer gMutex.Unlock()

	gHandleNum++
	// generate a negative handle to mark bypass (smaller than -1 which is used for invalid handles)
	handle := int32(-1 - gHandleNum)

	// processor.SetHandle(handle)
	gBypassProcessors[handle] = processor
	return handle
}

// DeleteBypassProcessor removes the bypass processor for the given handle.
func (g *GlobalsT) DeleteBypassProcessor(handle int32) {
	gMutex.Lock()
	defer gMutex.Unlock()

	delete(gBypassProcessors, handle)
}

// GetBypassProcessor retrieves the bypass processor for the given handle, returning the processor and a boolean
// indicating if it exists.
func (g *GlobalsT) GetBypassProcessor(handle int32) (BypassProcessor, bool) {
	gMutex.Lock()
	defer gMutex.Unlock()

	p, ok := gBypassProcessors[handle]
	return p, ok
}

// InitIOHandler is used to set global input/output opener for avpipe
// If there is no specific input/output opener for a URL, the global
// input/output opener will be used.
func InitIOHandler(inputOpener InputOpener, outputOpener OutputOpener) {
	gInputOpener = inputOpener
	gOutputOpener = outputOpener
}

// InitMuxIOHandler sets the global handlers for muxing (similar to InitIOHandler for transcoding)
func InitMuxIOHandler(inputOpener InputOpener, muxOutputOpener MuxOutputOpener) {
	gInputOpener = inputOpener
	gMuxOutputOpener = muxOutputOpener
}

// InitUrlIOHandler is used to set input/output opener specific to a URL.
// The input/output opener set by this function, is only valid for the URL and will be unset after
// Xc() or Probe() is complete.
func InitUrlIOHandler(url string, inputOpener InputOpener, outputOpener OutputOpener) {
	if inputOpener != nil {
		gMutex.Lock()
		gURLInputOpeners[url] = inputOpener
		gMutex.Unlock()
	}

	if outputOpener != nil {
		gMutex.Lock()
		gURLOutputOpeners[url] = outputOpener
		gMutex.Unlock()
	}
}

func InitUrlIOHandlerIfNotPresent(url string, inputOpener InputOpener, outputOpener OutputOpener) (inSet bool, outSet bool) {
	gMutex.Lock()
	defer gMutex.Unlock()
	if inputOpener != nil {
		if _, ok := gURLInputOpeners[url]; !ok {
			gURLInputOpeners[url] = inputOpener
			inSet = true
		}
	}

	if outputOpener != nil {
		if _, ok := gURLOutputOpeners[url]; !ok {
			gURLOutputOpeners[url] = outputOpener
			outSet = true
		}
	}

	Log.Debug("InitUrlIOHandlerIfNotPresent", "url", url, "urlInputOpener", inSet, "urlOutputOpener", outSet)

	return
}

// InitUrlMuxIOHandler sets specific IO handler for muxing a url/file (similar to InitUrlIOHandler)
// To clean up - call RemoveUrlMuxIOHandler.
func InitUrlMuxIOHandler(url string, inputOpener InputOpener, muxOutputOpener MuxOutputOpener) {
	if inputOpener != nil {
		gMutex.Lock()
		gURLInputOpeners[url] = inputOpener
		gMutex.Unlock()
	}

	if muxOutputOpener != nil {
		gMutex.Lock()
		gURLMuxOutputOpeners[url] = muxOutputOpener
		gMutex.Unlock()
	}
	Log.Debug("InitUrlMuxIOHandler", "url", url, "urlInputOpener", inputOpener == nil, "urlOutputOpener", muxOutputOpener == nil)
}

// RemoveUrlMuxIOHandler removes IO handlers used for muxing a url/file
func RemoveUrlMuxIOHandler(url string) {
	gMutex.Lock()
	delete(gURLInputOpeners, url)
	delete(gURLMuxOutputOpeners, url)
	gMutex.Unlock()

	Log.Debug("RemoveUrlMuxIOHandler", "url", url)
}

func GetInputOpener(url string) InputOpener {
	gMutex.Lock()
	defer gMutex.Unlock()
	if inputOpener, ok := gURLInputOpeners[url]; ok {
		Log.Debug("GetInputOpener getting custom opener", "url", url)
		return inputOpener
	}

	Log.Debug("GetInputOpener falling back to global opener", "url", url)

	return gInputOpener
}

func GetGlobalInputOpener() InputOpener {
	gMutex.Lock()
	defer gMutex.Unlock()
	return gInputOpener
}

// GetURLInputOpener returns the input opener registered for url by
// InitUrlIOHandler, or nil if none is registered. Does not fall back to
// the global opener.
func GetURLInputOpener(url string) InputOpener {
	gMutex.Lock()
	defer gMutex.Unlock()
	return gURLInputOpeners[url]
}

func GetOutputOpener(url string) OutputOpener {
	gMutex.Lock()
	defer gMutex.Unlock()
	if outputOpener, ok := gURLOutputOpeners[url]; ok {
		return outputOpener
	}

	return gOutputOpener
}

// GetURLOutputOpener returns the output opener registered for url by
// InitUrlIOHandler, or nil if none is registered. Does not fall back
// to the global opener.
func GetURLOutputOpener(url string) OutputOpener {
	gMutex.Lock()
	defer gMutex.Unlock()
	return gURLOutputOpeners[url]
}

// GetGlobalOutputOpener returns the global output opener set by InitIOHandler,
// or nil if none is set.
func GetGlobalOutputOpener() OutputOpener {
	gMutex.Lock()
	defer gMutex.Unlock()
	return gOutputOpener
}

func GetMuxOutputOpener(url string) MuxOutputOpener {
	Log.Debug("getMuxOutputOpener", "url", url)
	gMutex.Lock()
	defer gMutex.Unlock()
	if muxOutputOpener, ok := gURLMuxOutputOpeners[url]; ok {
		return muxOutputOpener
	}

	return gMuxOutputOpener
}

// PutMuxOutputOpener registers a mux output handler keyed by fd.
// To clean up - call DeleteMuxOutputHandler.
func PutMuxOutputOpener(fd int64, muxOutputHandler OutputHandler) {
	gMutex.Lock()
	gMuxHandlers[fd] = muxOutputHandler
	gMutex.Unlock()
}

// DeleteMuxOutputHandler removes the mux output handler entry for fd.
// Called from AVPipeCloseMuxOutput.
func DeleteMuxOutputHandler(fd int64) {
	gMutex.Lock()
	delete(gMuxHandlers, fd)
	gMutex.Unlock()
}

func GetOutputOpenerByHandler(h int64) OutputOpener {
	gMutex.Lock()
	defer gMutex.Unlock()
	if outputOpener, ok := gURLOutputOpenersByHandler[h]; ok {
		return outputOpener
	}

	return gOutputOpener
}
