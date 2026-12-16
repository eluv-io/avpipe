package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/tgi"
	"google.golang.org/protobuf/proto"
)

// Paths are resolved against the manifest's directory. Order is supplied by the
// host, never inferred from opaque part hashes or unreliable MADS timestamps.
func readManifest(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var paths []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for line := 1; scanner.Scan(); line++ {
		name := scanner.Text()
		// A manifest is one unquoted path per line; surrounding whitespace is ignored.
		name = trimLine(name)
		if name == "" || name[0] == '#' {
			continue
		}
		if !filepath.IsAbs(name) {
			name = filepath.Join(filepath.Dir(path), name)
		}
		name, err = filepath.Abs(name)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(name)
		if err != nil {
			return nil, fmt.Errorf("manifest line %d: %w", line, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("manifest line %d: metadata part must be a regular file", line)
		}
		paths = append(paths, name)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("metadata manifest is empty")
	}
	return paths, nil
}

type metadataDocument struct {
	Key      string
	Ordinal  uint64
	Index    uint64
	Part     int
	TimeSpec augmentors.TimeSpec
	Time     uint64
	Program  *tgi.Program
	Frame    *tgi.Frame
	Arrived  time.Time
	Bytes    int64
}
type metadataSource struct {
	paths           []string
	file            *os.File
	reader          *augmentors.Reader
	part            int
	record, ordinal uint64
	program         *tgi.Program
	rate            augmentors.FrameRate
	spec            augmentors.TimeSpec
}

func openMetadata(paths []string) (*metadataSource, error) {
	s := &metadataSource{paths: paths, part: -1}
	if err := s.nextPart(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}
func (s *metadataSource) Close() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
}
func (s *metadataSource) acceptProgram(p augmentors.PDU) error {
	if p.TimeSpec != augmentors.FrameOffset && p.TimeSpec != augmentors.FrameNumber {
		return fmt.Errorf("TGI metadata requires frame_offset or frame_number")
	}
	program := new(tgi.Program)
	if err := proto.Unmarshal(p.Payload, program); err != nil {
		return fmt.Errorf("program protobuf: %w", err)
	}
	if err := tgi.NewWriter(io.Discard, 0).WriteProgram(0, program); err != nil {
		return err
	}
	rate := augmentors.FrameRate{Num: program.TimeRate.Num, Den: program.TimeRate.Den}
	if s.program != nil && (uint64(rate.Num)*uint64(s.rate.Den) != uint64(s.rate.Num)*uint64(rate.Den) || s.spec != p.TimeSpec) {
		return fmt.Errorf("metadata frame rate or time spec changed")
	}
	s.program, s.rate, s.spec = program, rate, p.TimeSpec
	return nil
}
func (s *metadataSource) nextPart() error {
	s.Close()
	s.part++
	s.record = 0
	if s.part >= len(s.paths) {
		return io.EOF
	}
	f, err := os.Open(s.paths[s.part])
	if err != nil {
		return err
	}
	s.file = f
	s.reader = augmentors.NewReader(f, 0)
	p, err := s.reader.Read()
	if err != nil {
		return fmt.Errorf("%s: initial program: %w", s.paths[s.part], err)
	}
	if p.Type != augmentors.ProgramData {
		return fmt.Errorf("%s: part must start with program data", s.paths[s.part])
	}
	if err = s.acceptProgram(p); err != nil {
		return fmt.Errorf("%s: %w", s.paths[s.part], err)
	}
	return nil
}
func (s *metadataSource) Next(ctx context.Context) (*metadataDocument, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p, err := s.reader.Read()
		if err == io.EOF {
			if err = s.nextPart(); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.paths[s.part], err)
		}
		if p.Type == augmentors.ProgramData {
			if err = s.acceptProgram(p); err != nil {
				return nil, err
			}
			continue
		}
		if p.Type != augmentors.FrameData {
			continue
		}
		frame := new(tgi.Frame)
		if err = proto.Unmarshal(p.Payload, frame); err != nil {
			return nil, fmt.Errorf("%s: frame protobuf: %w", s.paths[s.part], err)
		}
		if err = tgi.ValidateSyncDocument(frame.Document); err != nil {
			return nil, fmt.Errorf("%s: %w", s.paths[s.part], err)
		}
		doc := &metadataDocument{Key: fmt.Sprintf("p%d-r%d", s.part, s.record), Ordinal: s.ordinal, Part: s.part, TimeSpec: p.TimeSpec, Time: p.Time, Program: s.program, Frame: frame, Bytes: int64(proto.Size(frame) + proto.Size(s.program))}
		s.record++
		s.ordinal++
		return doc, nil
	}
}

// One queue is shared by the arrival reader and the C video worker. Compressed
// mask bytes stay in the cache; full masks are allocated only for chosen keys.
type metadataCache struct {
	mu               sync.Mutex
	window           time.Duration
	maxBytes, bytes  int64
	entries          []*metadataDocument
	head, pending    int
	byKey            map[string]*metadataDocument
	indexed          bool
	lastIndex        uint64
	byIndex          map[uint64]*metadataDocument
	arrived, evicted uint64
	done             bool
	err              error
}
type cacheStats struct {
	Arrived, Evicted  uint64
	Resident, Pending int
	Bytes             int64
	Done              bool
}

func newCache(window time.Duration, maxBytes int64) *metadataCache {
	return &metadataCache{window: window, maxBytes: maxBytes, byKey: make(map[string]*metadataDocument)}
}
func (c *metadataCache) prune(now time.Time) {
	for c.head < len(c.entries) {
		d := c.entries[c.head]
		if now.Sub(d.Arrived) < c.window && c.bytes <= c.maxBytes {
			break
		}
		delete(c.byKey, d.Key)
		delete(c.byIndex, d.Index)
		c.bytes -= d.Bytes
		c.entries[c.head] = nil
		c.head++
		c.evicted++
	}
	if c.pending < c.head {
		c.pending = c.head
	}
	if c.head >= 1024 && c.head*2 >= len(c.entries) {
		c.entries = append([]*metadataDocument(nil), c.entries[c.head:]...)
		c.pending -= c.head
		c.head = 0
	}
}
func (c *metadataCache) add(d *metadataDocument, now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d.Bytes > c.maxBytes {
		return fmt.Errorf("metadata record exceeds cache byte limit")
	}
	if c.indexed {
		index := d.Time
		if d.TimeSpec == augmentors.FrameOffset {
			rate := augmentors.FrameRate{Num: d.Program.TimeRate.Num, Den: d.Program.TimeRate.Den}
			var err error
			index, err = rate.Frame(d.Time)
			if err != nil {
				return err
			}
		}
		if c.arrived > 0 && index <= c.lastIndex {
			return fmt.Errorf("sync-mode once requires increasing metadata frame indices: %d after %d", index, c.lastIndex)
		}
		d.Index, c.lastIndex = index, index
		if c.byIndex == nil {
			c.byIndex = make(map[uint64]*metadataDocument)
		}
		c.byIndex[index] = d
	}
	d.Arrived = now
	c.byKey[d.Key] = d
	c.entries = append(c.entries, d)
	c.bytes += d.Bytes
	c.arrived++
	c.prune(now)
	return nil
}
func (c *metadataCache) next(now time.Time) (*metadataDocument, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune(now)
	if c.err != nil {
		return nil, false, c.err
	}
	if c.pending >= len(c.entries) {
		return nil, false, nil
	}
	d := c.entries[c.pending]
	c.pending++
	return d, true, nil
}
func (c *metadataCache) get(key string, now time.Time) (*metadataDocument, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune(now)
	d, ok := c.byKey[key]
	return d, ok
}
func (c *metadataCache) getIndex(index uint64, now time.Time) (*metadataDocument, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune(now)
	d, ok := c.byIndex[index]
	return d, ok
}

func (c *metadataCache) finish(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.done = true
	c.err = err
}
func (c *metadataCache) failure() error { c.mu.Lock(); defer c.mu.Unlock(); return c.err }
func (c *metadataCache) snapshot(now time.Time) cacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune(now)
	return cacheStats{c.arrived, c.evicted, len(c.entries) - c.head, len(c.entries) - c.pending, c.bytes, c.done}
}

func replayMetadata(ctx context.Context, source *metadataSource, first *metadataDocument, cache *metadataCache, start time.Time, delay time.Duration) error {
	doc := first
	for {
		ns, err := source.rate.Time(doc.Ordinal)
		if err != nil {
			return err
		}
		if ns > uint64((1<<63-1)-int64(delay)) {
			return fmt.Errorf("metadata replay deadline overflow")
		}
		if err = waitUntil(ctx, start.Add(delay+time.Duration(ns))); err != nil {
			return err
		}
		if err = cache.add(doc, time.Now()); err != nil {
			return err
		}
		doc, err = source.Next(ctx)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
