package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/tgi"
)

type replayOptions struct {
	URL, Token                          string
	Realtime                            bool
	Lead, BatchDuration, RequestTimeout time.Duration
	MaxPostBytes                        int64
}

func (o replayOptions) validate() error {
	u, err := url.Parse(o.URL)
	if err != nil || u == nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("--url must be an HTTP(S) endpoint without userinfo or a fragment")
	}
	if o.MaxPostBytes < 2*augmentors.HeaderSize || o.MaxPostBytes >= 2_000_000_000 {
		return fmt.Errorf("--max-post-bytes must be at least %d and below 2000000000", 2*augmentors.HeaderSize)
	}
	if o.Lead < 0 || o.BatchDuration <= 0 || o.RequestTimeout <= 0 {
		return fmt.Errorf("lead must be nonnegative; batch duration and request timeout must be positive")
	}
	if strings.ContainsAny(o.Token, "\r\n") {
		return fmt.Errorf("invalid bearer token")
	}
	return nil
}

func replayCommand(ctx context.Context, path string, options replayOptions, log io.Writer) error {
	if err := options.validate(); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	// No redirects: preserve POST semantics and avoid forwarding credentials.
	client := &http.Client{Timeout: options.RequestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	return replayMADS(ctx, file, client, options, log, replayClock{now: time.Now, wait: waitReplay})
}

type replayClock struct {
	now  func() time.Time
	wait func(context.Context, time.Duration) error
}

func waitReplay(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Bodies contain complete PDUs and the active program. Only one request is in
// flight. A failed request is never retried: Fabric may already have appended a
// prefix, and neither its frame API nor Upload-Offset provides safe resumption.
func replayMADS(ctx context.Context, input io.Reader, client *http.Client, options replayOptions, log io.Writer, clock replayClock) (err error) {
	if err := options.validate(); err != nil {
		return err
	}
	// Payloads are bounded before allocation. The complete program plus record
	// must also fit the request cap below. No masks or JSON documents are decoded.
	reader := augmentors.NewReader(bufio.NewReaderSize(input, 64<<10), uint32(options.MaxPostBytes))
	var program []byte
	var rate augmentors.FrameRate
	var spec augmentors.TimeSpec
	var body bytes.Buffer
	var first, last, origin, previous uint64
	var batchStart, batchEnd time.Duration
	var started, haveFrame bool
	var start, schedule time.Time
	var requests, confirmedFrames, confirmedBytes uint64
	var batchFrames uint64
	var confirmedLast uint64
	defer func() {
		if err != nil {
			if requests == 0 {
				fmt.Fprintln(log, "stopped; no confirmed frames")
			} else {
				fmt.Fprintf(log, "stopped; last confirmed frame=%d requests=%d frames=%d bytes=%d\n", confirmedLast, requests, confirmedFrames, confirmedBytes)
			}
		}
	}()
	flush := func() error {
		if batchFrames == 0 {
			return nil
		}
		if options.Realtime {
			deadline := schedule.Add(batchEnd - options.Lead)
			now := clock.now()
			// Once past the initial lead, a long network stall shifts the schedule.
			// Do not replay accumulated lateness as a large burst of requests.
			if batchEnd > options.Lead && now.Sub(deadline) > options.BatchDuration {
				schedule = schedule.Add(now.Sub(deadline))
				deadline = now
			}
			if err := clock.wait(ctx, deadline.Sub(now)); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		began := clock.now()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, options.URL, bytes.NewReader(body.Bytes()))
		if err != nil {
			return err
		}
		request.Header.Set("Content-Type", "application/octet-stream")
		if options.Token != "" {
			request.Header.Set("Authorization", "Bearer "+options.Token)
		}
		request.GetBody = nil // Do not make this append request replayable by Transport.
		response, err := client.Do(request)
		if err != nil {
			return fmt.Errorf("POST frames %d..%d failed (batch not retried; partial acceptance is possible): %w", first, last, err)
		}
		// Bound error-body reads. Successful responses are normally empty (204).
		detail, readErr := io.ReadAll(io.LimitReader(response.Body, 4096))
		closeErr := response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			return fmt.Errorf("POST frames %d..%d: HTTP %d: %s (batch not retried; partial acceptance is possible)", first, last, response.StatusCode, strings.TrimSpace(string(detail)))
		}
		// HTTP 204 is the acknowledgement even if closing the response reports an
		// error. The completed batch must not be presented as safe to send again.
		requests++
		confirmedFrames += batchFrames
		confirmedBytes += uint64(body.Len())
		confirmedLast = last
		lead := batchEnd - clock.now().Sub(start)
		fmt.Fprintf(log, "accepted request=%d frames=%d..%d count=%d bytes=%d duration=%s lead=%s total_frames=%d total_bytes=%d\n", requests, first, last, batchFrames, body.Len(), clock.now().Sub(began).Round(time.Millisecond), lead.Round(time.Millisecond), confirmedFrames, confirmedBytes)
		body.Reset()
		batchFrames = 0
		if readErr != nil {
			return fmt.Errorf("reading acknowledged POST response: %w", readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("closing acknowledged POST response: %w", closeErr)
		}
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		p, readErr := reader.Read()
		if readErr == io.EOF {
			if !haveFrame {
				return fmt.Errorf("MADS input contains no frames")
			}
			if err := flush(); err != nil {
				return err
			}
			fmt.Fprintf(log, "complete requests=%d frames=%d bytes=%d last_frame=%d\n", requests, confirmedFrames, confirmedBytes, confirmedLast)
			return nil
		}
		if readErr != nil {
			return fmt.Errorf("read MADS: %w", readErr)
		}
		switch p.Type {
		case augmentors.ProgramData:
			// Validate just the program through the shared TGI protocol implementation.
			var wire bytes.Buffer
			if err := augmentors.NewWriter(&wire, uint32(options.MaxPostBytes)).Write(p); err != nil {
				return err
			}
			record, err := tgi.NewReader(bytes.NewReader(wire.Bytes()), uint32(options.MaxPostBytes)).Read()
			if err != nil {
				return err
			}
			nextRate := augmentors.FrameRate{Num: record.Program.TimeRate.Num, Den: record.Program.TimeRate.Den}
			if len(program) != 0 && (rate != nextRate || spec != p.TimeSpec) {
				return fmt.Errorf("MADS frame rate or time spec changed")
			}
			if int64(wire.Len())+augmentors.HeaderSize > options.MaxPostBytes {
				return fmt.Errorf("program leaves no room for a frame within --max-post-bytes")
			}
			if err := flush(); err != nil {
				return err
			}
			program = bytes.Clone(wire.Bytes())
			rate = nextRate
			spec = p.TimeSpec
		case augmentors.FrameData:
			if len(program) == 0 {
				return fmt.Errorf("MADS program must precede frames")
			}
			frame := p.Time
			if spec == augmentors.FrameOffset {
				frame, err = rate.Frame(p.Time)
				if err != nil {
					return err
				}
			}
			if haveFrame && frame <= previous {
				return fmt.Errorf("MADS frames must increase: %d after %d", frame, previous)
			}
			if !started {
				origin = frame
				start = clock.now()
				schedule = start
				started = true
			}
			offset, err := rate.Time(frame - origin)
			if err != nil || offset > math.MaxInt64 {
				return fmt.Errorf("frame %d exceeds replay timing range", frame)
			}
			elapsed := time.Duration(offset)
			recordBytes := int64(augmentors.HeaderSize) + int64(len(p.Payload))
			if int64(len(program))+recordBytes > options.MaxPostBytes {
				return fmt.Errorf("frame %d plus program exceeds --max-post-bytes", frame)
			}
			if batchFrames != 0 && (elapsed-batchStart >= options.BatchDuration || int64(body.Len())+recordBytes > options.MaxPostBytes) {
				if err := flush(); err != nil {
					return err
				}
			}
			if batchFrames == 0 {
				body.Write(program)
				first = frame
				batchStart = elapsed
			}
			if err := augmentors.NewWriter(&body, uint32(options.MaxPostBytes)).Write(p); err != nil {
				return err
			}
			batchEnd = elapsed
			last = frame
			batchFrames++
			previous = frame
			haveFrame = true
		default:
			return fmt.Errorf("unsupported MADS record type %d", p.Type)
		}
	}
}
