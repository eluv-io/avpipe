package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eluv-io/avpipe/augmentors"
	"github.com/eluv-io/avpipe/augmentors/tgi"
	"google.golang.org/protobuf/proto"
)

func replayFixture(t *testing.T, spec augmentors.TimeSpec, frames ...uint64) []byte {
	t.Helper()
	var result bytes.Buffer
	writer := augmentors.NewWriter(&result, 0)
	program := &tgi.Program{SchemaVersion: 1, TimeRate: &tgi.Rational{Num: 10, Den: 1}, ProcessingSize: &tgi.Size{Width: 2, Height: 2}}
	payload, err := proto.Marshal(program)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Write(augmentors.PDU{Type: augmentors.ProgramData, TimeSpec: spec, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	for _, n := range frames {
		payload, err = proto.Marshal(&tgi.Frame{Document: []byte(fmt.Sprintf(`{"frame":%d}`, n))})
		if err != nil {
			t.Fatal(err)
		}
		timestamp := n
		if spec == augmentors.FrameOffset {
			timestamp = n * 100_000_000
		}
		if err := writer.Write(augmentors.PDU{Type: augmentors.FrameData, TimeSpec: spec, Time: timestamp, Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	return result.Bytes()
}
func replayDefaults() replayOptions {
	return replayOptions{URL: "https://example.invalid/stream", MaxPostBytes: 64 << 20, BatchDuration: 200 * time.Millisecond, RequestTimeout: time.Second}
}
func realReplayClock() replayClock { return replayClock{now: time.Now, wait: waitReplay} }

func TestBinaryHTTPSReplay(t *testing.T) {
	for _, spec := range []augmentors.TimeSpec{augmentors.FrameNumber, augmentors.FrameOffset} {
		t.Run(spec.String(), func(t *testing.T) {
			input := replayFixture(t, spec, 347052, 347053, 347054, 347055, 347060)
			var bodies [][]byte
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/octet-stream" || r.Header.Get("Authorization") != "Bearer test-token" {
					t.Error("incorrect request method or headers")
				}
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if int64(len(data)) != r.ContentLength {
					t.Error("POST must have a known Content-Length")
				}
				bodies = append(bodies, data)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			options := replayDefaults()
			options.URL = server.URL
			options.Token = "test-token"
			options.MaxPostBytes = int64(len(replayFixture(t, spec, 347052, 347053)))
			var log bytes.Buffer
			if err := replayMADS(context.Background(), bytes.NewReader(input), server.Client(), options, &log, realReplayClock()); err != nil {
				t.Fatal(err)
			}
			if len(bodies) != 3 {
				t.Fatalf("requests=%d, want 3", len(bodies))
			}
			var got []augmentors.PDU
			for _, body := range bodies {
				if int64(len(body)) > options.MaxPostBytes {
					t.Fatal("request exceeded byte cap")
				}
				reader := augmentors.NewReader(bytes.NewReader(body), 0)
				program, err := reader.Read()
				if err != nil || program.Type != augmentors.ProgramData {
					t.Fatalf("batch program: %v", err)
				}
				for {
					p, err := reader.Read()
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					got = append(got, p)
				}
			}
			reader := augmentors.NewReader(bytes.NewReader(input), 0)
			reader.Read()
			for i, p := range got {
				want, err := reader.Read()
				if err != nil || want.Time != p.Time || want.TimeSpec != p.TimeSpec || !bytes.Equal(want.Payload, p.Payload) {
					t.Fatalf("frame %d changed: %v", i, err)
				}
			}
			if len(got) != 5 || !strings.Contains(log.String(), "complete requests=3 frames=5") {
				t.Fatal(log.String())
			}
		})
	}
}

type replayTransport func(*http.Request) (*http.Response, error)

func (f replayTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func replayResponse(status int) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("test response")), Header: make(http.Header)}
}

func TestReplayPacingAndStalls(t *testing.T) {
	options := replayDefaults()
	options.Realtime = true
	options.Lead = 200 * time.Millisecond
	now := time.Unix(0, 0)
	clock := replayClock{now: func() time.Time { return now }, wait: func(ctx context.Context, d time.Duration) error {
		if d > 0 {
			now = now.Add(d)
		}
		return ctx.Err()
	}}
	var sent []time.Time
	client := &http.Client{Transport: replayTransport(func(r *http.Request) (*http.Response, error) {
		sent = append(sent, now)
		if len(sent) == 2 {
			now = now.Add(5 * time.Second)
		}
		return replayResponse(204), nil
	})}
	var log bytes.Buffer
	data := replayFixture(t, augmentors.FrameNumber, 100, 101, 102, 103, 104, 105, 106, 107, 108, 109)
	if err := replayMADS(context.Background(), bytes.NewReader(data), client, options, &log, clock); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{0, 100 * time.Millisecond, 5100 * time.Millisecond, 5300 * time.Millisecond, 5500 * time.Millisecond}
	if len(sent) != len(want) {
		t.Fatalf("sent %d requests", len(sent))
	}
	for i, s := range sent {
		if got := s.Sub(time.Unix(0, 0)); got != want[i] {
			t.Fatalf("request %d at %s, want %s", i, got, want[i])
		}
	}
}

func TestReplayStopsWithoutRetry(t *testing.T) {
	for _, status := range []int{413, 500, 307} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			calls := 0
			options := replayDefaults()
			client := &http.Client{Transport: replayTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 2 {
					return replayResponse(status), nil
				}
				return replayResponse(204), nil
			})}
			var log bytes.Buffer
			err := replayMADS(context.Background(), bytes.NewReader(replayFixture(t, augmentors.FrameNumber, 10, 11, 12, 13, 14)), client, options, &log, realReplayClock())
			if err == nil || calls != 2 || !strings.Contains(log.String(), "last confirmed frame=11") || !strings.Contains(err.Error(), "not retried") {
				t.Fatalf("calls=%d err=%v log=%s", calls, err, log.String())
			}
		})
	}
}

func TestReplayRejectsMalformedOrOversizedInput(t *testing.T) {
	valid := replayFixture(t, augmentors.FrameNumber, 0, 1)
	for _, test := range []struct {
		name string
		data []byte
		cap  int64
	}{
		{"truncated", valid[:len(valid)-1], 64 << 20},
		{"duplicate", replayFixture(t, augmentors.FrameNumber, 5, 5), 64 << 20},
		{"oversized", valid, 28},
		{"empty", nil, 64 << 20},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: replayTransport(func(r *http.Request) (*http.Response, error) { calls++; return replayResponse(204), nil })}
			options := replayDefaults()
			options.MaxPostBytes = test.cap
			err := replayMADS(context.Background(), bytes.NewReader(test.data), client, options, io.Discard, realReplayClock())
			if err == nil || calls != 0 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		})
	}
}

func TestReplayCancellationWhilePacing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	client := &http.Client{Transport: replayTransport(func(r *http.Request) (*http.Response, error) { calls++; return replayResponse(204), nil })}
	options := replayDefaults()
	options.Realtime = true
	clock := replayClock{now: time.Now, wait: func(ctx context.Context, d time.Duration) error { cancel(); return waitReplay(ctx, d) }}
	err := replayMADS(ctx, bytes.NewReader(replayFixture(t, augmentors.FrameNumber, 0, 1)), client, options, io.Discard, clock)
	if err != context.Canceled || calls != 0 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestReplayCommandFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--input", "file"},
		{"--input", "file", "--url", "https://example.invalid", "--fps", "30"},
		{"--parse", "file", "--input", "file"},
		{"--input", "file", "--url", "https://example.invalid", "--max-post-bytes", "2000000000"},
	} {
		if err := run(context.Background(), args, io.Discard, io.Discard); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer env-token" {
			t.Error("missing env token")
		}
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(204)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "input.mads")
	if err := os.WriteFile(path, replayFixture(t, augmentors.FrameNumber, 0, 1), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TGI_METADATA_TOKEN", "env-token")
	var log bytes.Buffer
	if err := run(context.Background(), []string{"--input", path, "--url", server.URL}, io.Discard, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "complete requests=1 frames=2") {
		t.Fatal(log.String())
	}
}

func TestReplayDoesNotFollowRedirect(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Location", "/other")
		w.WriteHeader(307)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "input.mads")
	if err := os.WriteFile(path, replayFixture(t, augmentors.FrameNumber, 0), 0600); err != nil {
		t.Fatal(err)
	}
	options := replayDefaults()
	options.URL = server.URL
	if err := replayCommand(context.Background(), path, options, io.Discard); err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestReplayTimeoutAndActiveCancellation(t *testing.T) {
	for _, cancelRequest := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelRequest), func(t *testing.T) {
			calls := 0
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				io.Copy(io.Discard, r.Body)
				if cancelRequest {
					cancel()
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			path := filepath.Join(t.TempDir(), "input.mads")
			if err := os.WriteFile(path, replayFixture(t, augmentors.FrameNumber, 0), 0600); err != nil {
				t.Fatal(err)
			}
			options := replayDefaults()
			options.URL = server.URL
			options.RequestTimeout = 100 * time.Millisecond
			err := replayCommand(ctx, path, options, io.Discard)
			server.Close()
			if err == nil || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		})
	}
}

func TestReplayHelpDoesNotPrintEnvironmentToken(t *testing.T) {
	t.Setenv("TGI_METADATA_TOKEN", "secret-environment-value")
	var help bytes.Buffer
	if err := run(context.Background(), []string{"--help"}, io.Discard, &help); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(help.String(), "secret-environment-value") {
		t.Fatal("help disclosed the bearer token")
	}
}
