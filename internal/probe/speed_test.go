package probe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Reinaldo-Porfirio/avanet/internal/domain"
)

// fakeSpeedServer imitates the Cloudflare endpoints on a local port.
type fakeSpeedServer struct {
	extraBytes  int64 // sent beyond what was asked (misbehaving server)
	uploadState int   // HTTP status for uploads; 0 means 200
	// serverMsPerMB, when set, makes uploads report Server-Timing like
	// Cloudflare: 40 ms of fixed processing plus this much per MB received.
	serverMsPerMB float64
	uploaded      atomic.Int64
	// stallBytes, when set, makes the first download of that size trickle
	// in, spread over stallFor.
	stallBytes int64
	stallFor   time.Duration
	stalled    atomic.Bool
	// hangs is how many transfers of hangBytes stop halfway, in silence, until
	// the client gives up.
	hangBytes   int64
	hangs       atomic.Int64
	connections atomic.Int64
	closed      chan struct{} // closed when the test ends
}

func (f *fakeSpeedServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /__down", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.ParseInt(r.URL.Query().Get("bytes"), 10, 64)
		if err != nil || n < 0 {
			http.Error(w, "bad bytes", http.StatusBadRequest)
			return
		}
		w.Header().Set("Cf-Ray", "8f1e2d3c4b5a6978-TST")
		w.Header().Set("Content-Type", "application/octet-stream")
		if n > 0 {
			// Like a real network, the body takes a moment after the headers;
			// on loopback it would otherwise arrive below clock resolution.
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			time.Sleep(2 * time.Millisecond)
		}
		if f.hang(n) {
			_, _ = io.CopyN(w, zeroReader{}, n/2)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if n > 0 && n == f.stallBytes && f.stalled.CompareAndSwap(false, true) {
			const chunks = 20
			for range chunks {
				_, _ = io.CopyN(w, zeroReader{}, n/chunks)
				w.(http.Flusher).Flush()
				time.Sleep(f.stallFor / chunks)
			}
			n %= chunks
		}
		_, _ = io.CopyN(w, zeroReader{}, n+f.extraBytes)
	})
	mux.HandleFunc("POST /__up", func(w http.ResponseWriter, r *http.Request) {
		if f.hang(r.ContentLength) {
			_, _ = io.CopyN(io.Discard, r.Body, r.ContentLength/2)
			<-f.closed
			return
		}
		n, _ := io.Copy(io.Discard, r.Body)
		f.uploaded.Add(n)
		if f.serverMsPerMB > 0 {
			dur := 40 + f.serverMsPerMB*float64(n)/domain.MB
			w.Header().Set("Server-Timing", "cfSpeedEdge;dur=9, cfSpeedWorker;dur="+strconv.FormatFloat(dur, 'f', 3, 64))
		}
		if f.uploadState != 0 && n > 0 { // calibration (empty) uploads succeed
			w.WriteHeader(f.uploadState)
		}
	})
	return mux
}

// hang reports whether a transfer of n bytes is one that must hang.
func (f *fakeSpeedServer) hang(n int64) bool {
	return n > 0 && n == f.hangBytes && f.hangs.Add(-1) >= 0
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func startFakeServer(t *testing.T, f *fakeSpeedServer) string {
	t.Helper()
	f.closed = make(chan struct{})
	srv := httptest.NewUnstartedServer(f.handler())
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			f.connections.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(func() {
		close(f.closed)
		srv.Close()
	})
	return srv.URL
}

func TestSpeedRunStopsWhenTransferIsLongEnough(t *testing.T) {
	fake := &fakeSpeedServer{}
	s := Speed{BaseURL: startFakeServer(t, fake), Target: time.Nanosecond}

	res, err := s.Run(context.Background(), domain.TransferLimits{DownloadBytes: 6 * domain.MB, UploadBytes: 2 * domain.MB})
	if err != nil {
		t.Fatal(err)
	}
	// Any transfer lasts more than 1ns: only the first ladder step runs, twice
	// because so small a step is never taken for the result unconfirmed.
	if want := 2 * transferLadder[0]; res.BytesDown != want || res.BytesUp != want {
		t.Errorf("bytes down/up = %d/%d, want %d each", res.BytesDown, res.BytesUp, want)
	}
	if res.DownloadCapped || res.UploadCapped {
		t.Error("test reached its target duration; it must not be flagged as capped")
	}
	if res.DownloadMbps <= 0 || res.UploadMbps <= 0 {
		t.Errorf("throughput down/up = %v/%v, want > 0", res.DownloadMbps, res.UploadMbps)
	}
	if res.Server != "Cloudflare TST" {
		t.Errorf("Server = %q, want the data center from CF-RAY", res.Server)
	}
	if got := fake.uploaded.Load(); got != res.BytesUp {
		t.Errorf("server received %d bytes, result says %d", got, res.BytesUp)
	}
}

// TestSpeedRunTimesUploadsWithServerClock checks that, when the server reports
// its receive time, the upload rate comes from it minus the fixed processing
// measured on empty uploads, not from the (optimistic) client clock.
func TestSpeedRunTimesUploadsWithServerClock(t *testing.T) {
	// 100 ms per MB on the server = 80 Mbps, whatever loopback really does.
	fake := &fakeSpeedServer{serverMsPerMB: 100}
	s := Speed{BaseURL: startFakeServer(t, fake), Target: time.Nanosecond}

	res, err := s.Run(context.Background(), domain.DefaultDataBudget().Mobile.PerTest)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(res.UploadMbps-80) > 0.01 {
		t.Errorf("UploadMbps = %v, want 80 from the server's timing", res.UploadMbps)
	}
}

func TestServerTiming(t *testing.T) {
	h := http.Header{}
	h.Add("Server-Timing", `cfSpeedEdge;dur=9, cfSpeedWorker;dur=1352.5`)
	h.Add("Server-Timing", `cfL4;desc="?proto=TCP&rtt=13216"`)

	if d, ok := serverTiming(h, "cfSpeedWorker"); !ok || d != 1352500*time.Microsecond {
		t.Errorf("cfSpeedWorker = %v, %v; want 1352.5ms", d, ok)
	}
	if _, ok := serverTiming(h, "cfL4"); ok {
		t.Error("a metric without dur must not be reported")
	}
	if _, ok := serverTiming(h, "missing"); ok {
		t.Error("missing metric reported")
	}
	bad := http.Header{"Server-Timing": {"cfSpeedWorker;dur=-5", "cfSpeedWorker;dur=abc"}}
	if _, ok := serverTiming(bad, "cfSpeedWorker"); ok {
		t.Error("malformed durations must be rejected")
	}
}

func TestSpeedRunNeverExceedsLimits(t *testing.T) {
	fake := &fakeSpeedServer{}
	s := Speed{BaseURL: startFakeServer(t, fake), Target: time.Hour} // never "long enough"
	limits := domain.TransferLimits{DownloadBytes: 6 * domain.MB, UploadBytes: 2 * domain.MB}

	res, err := s.Run(context.Background(), limits)
	if err != nil {
		t.Fatal(err)
	}
	// Ladder 0.1 + 1 + 4 MB fits in 6 MB; the next step (10 MB) does not.
	if want := int64(5_100_000); res.BytesDown != want {
		t.Errorf("BytesDown = %d, want %d", res.BytesDown, want)
	}
	if want := int64(1_100_000); res.BytesUp != want {
		t.Errorf("BytesUp = %d, want %d", res.BytesUp, want)
	}
	if !res.DownloadCapped || !res.UploadCapped {
		t.Error("stopping at the byte cap must be flagged")
	}
	if res.BytesDown > limits.DownloadBytes || res.BytesUp > limits.UploadBytes {
		t.Error("limits exceeded")
	}
}

// step scripts one transfer: how fast it went, whether it timed out after
// receiving bytes, or how it failed.
type step struct {
	mbps  float64
	cutAt int64
	err   error
}

// ladderScript plays steps in order, deriving each duration from size and
// rate, and records the sizes asked for ("0" marks a reconnection).
type ladderScript struct {
	steps []step
	sizes []int64
}

func (l *ladderScript) run(_ context.Context, size int64) (transfer, error) {
	s := l.steps[0]
	l.steps = l.steps[1:]
	l.sizes = append(l.sizes, size)
	if s.err != nil {
		return transfer{bytes: size / 2}, s.err
	}
	if s.cutAt > 0 {
		return transfer{bytes: s.cutAt, mbps: s.mbps, duration: transferTimeout, cut: true}, nil
	}
	seconds := float64(size) * 8 / (s.mbps * 1e6)
	return transfer{bytes: size, mbps: s.mbps, duration: time.Duration(seconds * float64(time.Second))}, nil
}

func (l *ladderScript) reconnect(context.Context) error {
	l.sizes = append(l.sizes, 0)
	return nil
}

func TestProgressiveRepeatsStalledTransfer(t *testing.T) {
	const mb = domain.MB
	failed := errors.New("connection reset")
	tests := map[string]struct {
		limit        int64
		steps        []step
		wantSizes    []int64
		wantMbps     float64
		wantRepeated bool
		wantCapped   bool
	}{
		"stall that passes: the repeat counts and the ladder goes on": {
			limit:        100 * mb,
			steps:        []step{{mbps: 50}, {mbps: 200}, {mbps: 400}, {mbps: 38}, {mbps: 500}, {mbps: 550}},
			wantSizes:    []int64{100_000, mb, 4 * mb, 10 * mb, 0, 10 * mb, 25 * mb},
			wantMbps:     550,
			wantRepeated: true,
			wantCapped:   true,
		},
		"slow both times: the link is slow and the result says so": {
			limit:        100 * mb,
			steps:        []step{{mbps: 50}, {mbps: 200}, {mbps: 400}, {mbps: 38}, {mbps: 35}},
			wantSizes:    []int64{100_000, mb, 4 * mb, 10 * mb, 0, 10 * mb},
			wantMbps:     38,
			wantRepeated: true,
		},
		"steady slow link: nothing collapsed, no data spent twice": {
			limit:     100 * mb,
			steps:     []step{{mbps: 900}, {mbps: 38}, {mbps: 38}, {mbps: 38}},
			wantSizes: []int64{100_000, mb, 4 * mb, 10 * mb},
			wantMbps:  38,
		},
		"no room to repeat the same size: a smaller step is the second look": {
			limit:        20 * mb,
			steps:        []step{{mbps: 50}, {mbps: 200}, {mbps: 400}, {mbps: 38}, {mbps: 390}},
			wantSizes:    []int64{100_000, mb, 4 * mb, 10 * mb, 0, 4 * mb},
			wantMbps:     390,
			wantRepeated: true,
			wantCapped:   true,
		},
		"no room to repeat anything worth trusting": {
			limit:     16 * mb,
			steps:     []step{{mbps: 50}, {mbps: 200}, {mbps: 400}, {mbps: 38}},
			wantSizes: []int64{100_000, mb, 4 * mb, 10 * mb},
			wantMbps:  38,
		},
		"hang that passes: the repeat counts and the ladder goes on": {
			limit:        100 * mb,
			steps:        []step{{mbps: 50}, {mbps: 200}, {mbps: 400}, {mbps: 1, cutAt: 3 * mb}, {mbps: 500}, {mbps: 520}, {mbps: 550}},
			wantSizes:    []int64{100_000, mb, 4 * mb, 10 * mb, 0, 10 * mb, 25 * mb, 50 * mb},
			wantMbps:     550,
			wantRepeated: true,
			wantCapped:   true,
		},
		"hangs both times: the link really is that bad": {
			limit:        100 * mb,
			steps:        []step{{mbps: 50}, {mbps: 200}, {mbps: 400}, {mbps: 1.2, cutAt: 3 * mb}, {mbps: 0.8, cutAt: 2 * mb}},
			wantSizes:    []int64{100_000, mb, 4 * mb, 10 * mb, 0, 10 * mb},
			wantMbps:     1.2,
			wantRepeated: true,
		},
		"connection dropped once: the repeat replaces the failure": {
			limit:        100 * mb,
			steps:        []step{{mbps: 50}, {mbps: 200}, {err: failed}, {mbps: 400}, {mbps: 38}},
			wantSizes:    []int64{100_000, mb, 4 * mb, 0, 4 * mb, 10 * mb},
			wantMbps:     38,
			wantRepeated: true,
		},
		"failed repeat keeps the first measurement": {
			limit:        100 * mb,
			steps:        []step{{mbps: 50}, {mbps: 200}, {mbps: 400}, {mbps: 38}, {err: failed}},
			wantSizes:    []int64{100_000, mb, 4 * mb, 10 * mb, 0, 10 * mb},
			wantMbps:     38,
			wantRepeated: true,
		},
		"a second stall is not repeated again": {
			limit:        100 * mb,
			steps:        []step{{mbps: 50}, {mbps: 200}, {mbps: 400}, {mbps: 38}, {mbps: 500}, {mbps: 40}},
			wantSizes:    []int64{100_000, mb, 4 * mb, 10 * mb, 0, 10 * mb, 25 * mb},
			wantMbps:     40,
			wantRepeated: true,
		},
		"stall in the very first step: nothing to compare with, so look again": {
			limit:        100 * mb,
			steps:        []step{{mbps: 0.23}, {mbps: 50}, {mbps: 100}, {mbps: 110}, {mbps: 60}},
			wantSizes:    []int64{100_000, 0, 100_000, mb, 4 * mb, 10 * mb},
			wantMbps:     60,
			wantRepeated: true,
		},
		"stall in the 1 MB step: the first one is too small to compare with": {
			limit:        100 * mb,
			steps:        []step{{mbps: 50}, {mbps: 3}, {mbps: 200}, {mbps: 390}, {mbps: 38}},
			wantSizes:    []int64{100_000, mb, 0, mb, 4 * mb, 10 * mb},
			wantMbps:     38,
			wantRepeated: true,
		},
		"very slow link: slow both times, and it costs only the smallest step": {
			limit:        100 * mb,
			steps:        []step{{mbps: 0.3}, {mbps: 0.25}},
			wantSizes:    []int64{100_000, 0, 100_000},
			wantMbps:     0.3,
			wantRepeated: true,
		},
		"slow link on a small budget: no room for a second look": {
			limit:     2 * mb,
			steps:     []step{{mbps: 50}, {mbps: 3}},
			wantSizes: []int64{100_000, mb},
			wantMbps:  3,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			script := &ladderScript{steps: tt.steps}
			res, err := progressive(t.Context(), tt.limit, time.Second, script.run, script.reconnect)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(script.sizes, tt.wantSizes) {
				t.Errorf("transfers = %v, want %v", script.sizes, tt.wantSizes)
			}
			if res.mbps != tt.wantMbps || (res.repeat != nil) != tt.wantRepeated || res.capped != tt.wantCapped {
				t.Errorf("result = %+v, want %v Mbps, repeated %v, capped %v", res, tt.wantMbps, tt.wantRepeated, tt.wantCapped)
			}
			if res.used > tt.limit {
				t.Errorf("used %d bytes, over the limit of %d", res.used, tt.limit)
			}
		})
	}
}

// The two measurements are kept, or nobody could tell which one counted.
func TestProgressiveReportsBothMeasurements(t *testing.T) {
	failed := errors.New("connection reset")
	healthy := []step{{mbps: 50}, {mbps: 200}, {mbps: 400}}
	tests := map[string]struct {
		steps []step
		want  *domain.TransferRepeat
	}{
		"nothing repeated": {steps: []step{{mbps: 390}, {mbps: 380}, {mbps: 300}}},
		"slow, then fast": {
			steps: []step{{mbps: 38}, {mbps: 500}, {mbps: 180}},
			want: &domain.TransferRepeat{
				First:  domain.TransferRate{Bytes: 10 * domain.MB, Mbps: 38},
				Second: domain.TransferRate{Bytes: 10 * domain.MB, Mbps: 500},
			},
		},
		"failed, then fast": {
			steps: []step{{err: failed}, {mbps: 500}, {mbps: 180}},
			want: &domain.TransferRepeat{
				First:  domain.TransferRate{Bytes: 5 * domain.MB},
				Second: domain.TransferRate{Bytes: 10 * domain.MB, Mbps: 500},
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			script := &ladderScript{steps: slices.Concat(healthy, tt.steps)}
			res, err := progressive(t.Context(), 100*domain.MB, time.Second, script.run, script.reconnect)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(res.repeat, tt.want) {
				t.Errorf("repeat = %+v, want %+v", res.repeat, tt.want)
			}
		})
	}
}

func TestProgressiveFailures(t *testing.T) {
	failed := errors.New("connection reset")
	healthy := []step{{mbps: 50}, {mbps: 200}, {mbps: 400}}
	tests := map[string]struct {
		steps         []step
		reconnectErr  error
		wantErr       error
		wantTransfers int
	}{
		"fails twice":                     {steps: []step{{err: failed}, {err: failed}}, wantErr: failed, wantTransfers: 5},
		"server refuses: not asked again": {steps: []step{{err: ErrServer}}, wantErr: ErrServer, wantTransfers: 4},
		"hangs, then no connection at all: an outage, not a speed": {
			steps: []step{{mbps: 1, cutAt: domain.MB}}, reconnectErr: failed, wantErr: failed, wantTransfers: 4},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			script := &ladderScript{steps: slices.Concat(healthy, tt.steps)}
			reconnect := func(context.Context) error { return tt.reconnectErr }
			res, err := progressive(t.Context(), 100*domain.MB, time.Second, script.run, reconnect)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("error = %v, want %v", err, tt.wantErr)
			}
			if len(script.sizes) != tt.wantTransfers {
				t.Errorf("transfers = %v, want %d", script.sizes, tt.wantTransfers)
			}
			if res.used < 5_100_000 {
				t.Errorf("used = %d: bytes are charged even when the test fails", res.used)
			}
		})
	}
}

func TestProgressiveStopsWhenCancelledDuringRepeat(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	script := &ladderScript{steps: []step{{mbps: 50}, {mbps: 200}, {mbps: 400}, {mbps: 38}}}
	reconnect := func(ctx context.Context) error {
		cancel()
		return ctx.Err()
	}
	res, err := progressive(ctx, 100*domain.MB, time.Second, script.run, reconnect)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if want := int64(15_100_000); res.used != want {
		t.Errorf("used = %d, want %d: bytes are charged even when cancelled", res.used, want)
	}
}

// TestSpeedRunRepeatsStallOverNewConnection covers the same rule end to end.
func TestSpeedRunRepeatsStallOverNewConnection(t *testing.T) {
	fake := &fakeSpeedServer{stallBytes: 4 * domain.MB, stallFor: time.Second}
	s := Speed{BaseURL: startFakeServer(t, fake), Target: 500 * time.Millisecond}

	res, err := s.Run(t.Context(), domain.TransferLimits{DownloadBytes: 10 * domain.MB, UploadBytes: 2 * domain.MB})
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(9_100_000); res.BytesDown != want || res.DownloadRepeat == nil {
		t.Errorf("BytesDown = %d, repeated = %v; want %d with the 4 MB transfer repeated", res.BytesDown, res.DownloadRepeat != nil, want)
	}
	if res.DownloadMbps < 100 {
		t.Errorf("DownloadMbps = %v: the stall was taken for the speed of the link", res.DownloadMbps)
	}
	if res.UploadRepeat != nil {
		t.Error("the upload did not stall")
	}
	// Three idle-latency samples, the test's connection and the new one.
	if got := fake.connections.Load(); got != samples+2 {
		t.Errorf("connections = %d, want %d", got, samples+2)
	}
}

// TestSpeedRunSurvivesHang covers a transfer that stops in silence, end to end.
func TestSpeedRunSurvivesHang(t *testing.T) {
	const timeout = 500 * time.Millisecond
	limits := domain.TransferLimits{DownloadBytes: 10 * domain.MB, UploadBytes: 6 * domain.MB}

	t.Run("in one direction and only once", func(t *testing.T) {
		fake := &fakeSpeedServer{hangBytes: 4 * domain.MB}
		fake.hangs.Store(1)
		s := Speed{BaseURL: startFakeServer(t, fake), timeout: timeout}
		res, err := s.Run(t.Context(), limits)
		if err != nil {
			t.Fatal(err)
		}
		if res.DownloadRepeat == nil || res.UploadRepeat != nil || res.DownloadMbps < 100 {
			t.Errorf("result = %+v, want a fast download after one repeat", res)
		}
		if want := int64(7_100_000); res.BytesDown != want {
			t.Errorf("BytesDown = %d, want %d: the half that arrived is charged", res.BytesDown, want)
		}
	})

	t.Run("every time", func(t *testing.T) {
		fake := &fakeSpeedServer{hangBytes: domain.MB}
		fake.hangs.Store(2) // the download and its repeat; the upload works
		s := Speed{BaseURL: startFakeServer(t, fake), timeout: timeout}
		res, err := s.Run(t.Context(), limits)
		if err != nil {
			t.Fatal(err)
		}
		if res.DownloadMbps <= 0 || res.DownloadMbps > 10 {
			t.Errorf("DownloadMbps = %v, want the little that arrived in %v", res.DownloadMbps, timeout)
		}
	})

	t.Run("upload", func(t *testing.T) {
		fake := &fakeSpeedServer{hangBytes: 4 * domain.MB}
		fake.hangs.Store(1)
		s := Speed{BaseURL: startFakeServer(t, fake), timeout: timeout}
		only := domain.TransferLimits{DownloadBytes: 2 * domain.MB, UploadBytes: 10 * domain.MB}
		res, err := s.Run(t.Context(), only)
		if err != nil {
			t.Fatal(err)
		}
		if res.UploadRepeat == nil || res.UploadMbps < 100 || res.BytesUp > only.UploadBytes {
			t.Errorf("result = %+v, want a fast upload after one repeat, within the limit", res)
		}
	})
}

// The real server speaks HTTP/2, which reports a timeout by another path.
func TestDownloadIsCutOverHTTP2(t *testing.T) {
	fake := &fakeSpeedServer{hangBytes: 4 * domain.MB}
	fake.hangs.Store(1)
	server := httptest.NewUnstartedServer(fake.handler())
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	r := runner{base: base, client: server.Client(), timeout: 500 * time.Millisecond}
	got, err := r.download(t.Context(), 4*domain.MB)
	if err != nil {
		t.Fatal(err)
	}
	if !got.cut || got.bytes != 2*domain.MB || got.duration < r.timeout/2 {
		t.Errorf("transfer = %+v, want it cut with the half that arrived", got)
	}
}

func TestSpeedRunRejectsOversizedResponse(t *testing.T) {
	s := Speed{BaseURL: startFakeServer(t, &fakeSpeedServer{extraBytes: 10}), Target: time.Nanosecond}
	res, err := s.Run(context.Background(), domain.DefaultDataBudget().Mobile.PerTest)
	if !errors.Is(err, ErrServer) {
		t.Fatalf("error = %v, want ErrServer", err)
	}
	if res.BytesDown > transferLadder[0]+1 {
		t.Errorf("read %d bytes; must stop right after the requested size", res.BytesDown)
	}
}

func TestSpeedRunReportsBytesUsedOnFailure(t *testing.T) {
	s := Speed{BaseURL: startFakeServer(t, &fakeSpeedServer{uploadState: http.StatusInternalServerError}), Target: time.Nanosecond}
	res, err := s.Run(context.Background(), domain.DefaultDataBudget().Mobile.PerTest)
	if !errors.Is(err, ErrServer) {
		t.Fatalf("error = %v, want ErrServer", err)
	}
	if res.BytesDown == 0 || res.BytesUp == 0 {
		t.Errorf("bytes used must be reported even on failure, got down=%d up=%d", res.BytesDown, res.BytesUp)
	}
}

func TestSpeedRunDoesNotFollowRedirects(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("redirect was followed to another server")
	}))
	t.Cleanup(elsewhere.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	_, err := Speed{BaseURL: redirector.URL}.Run(context.Background(), domain.DefaultDataBudget().Mobile.PerTest)
	if !errors.Is(err, ErrServer) {
		t.Errorf("error = %v, want ErrServer", err)
	}
}

func TestSpeedRunValidatesConfiguration(t *testing.T) {
	ctx := context.Background()
	limits := domain.DefaultDataBudget().Mobile.PerTest
	for _, base := range []string{"http://speed.example.com", "ftp://127.0.0.1", "://bad"} {
		if _, err := (Speed{BaseURL: base}).Run(ctx, limits); err == nil {
			t.Errorf("BaseURL %q accepted, want error", base)
		}
	}
	if _, err := (Speed{BaseURL: "http://127.0.0.1:1"}).Run(ctx, domain.TransferLimits{DownloadBytes: 10, UploadBytes: 10}); err == nil {
		t.Error("limits below the smallest transfer accepted")
	}
}

func TestSpeedRunHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Speed{BaseURL: startFakeServer(t, &fakeSpeedServer{})}.Run(ctx, domain.DefaultDataBudget().Mobile.PerTest)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

func TestThroughputMbps(t *testing.T) {
	ms := func(v int) time.Duration { return time.Duration(v) * time.Millisecond }

	// 1 MB in 100 ms is too short for a steady window: plain average.
	short := []progressPoint{{0, 0}, {ms(50), 500_000}, {ms(100), 1_000_000}}
	if got := throughputMbps(short); math.Abs(got-80) > 0.01 {
		t.Errorf("short transfer = %v Mbps, want 80", got)
	}

	// Slow start: 1 MB in the first 300 ms, then 10 MB/s. The steady window
	// (after 30% of 1 s) must report 80 Mbps, not the 61.6 Mbps average.
	rampUp := []progressPoint{{0, 0}, {ms(300), 1_000_000}, {ms(650), 4_500_000}, {ms(1000), 8_000_000}}
	if got := throughputMbps(rampUp); math.Abs(got-80) > 0.01 {
		t.Errorf("ramp-up transfer = %v Mbps, want 80", got)
	}

	if got := throughputMbps(nil); got != 0 {
		t.Errorf("no points = %v, want 0", got)
	}
}

func TestRandomReaderYieldsExactlyNBytes(t *testing.T) {
	var buf bytes.Buffer
	n, err := io.Copy(&buf, newRandomReader(100_003))
	if err != nil || n != 100_003 {
		t.Fatalf("copied %d bytes, err %v; want 100003", n, err)
	}
	if bytes.Count(buf.Bytes(), []byte{0}) > 2_000 {
		t.Error("payload looks compressible (too many zero bytes)")
	}
}
