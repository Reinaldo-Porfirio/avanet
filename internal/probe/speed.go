package probe

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Reinaldo-Porfirio/avanet/internal/domain"
)

// CloudflareURL is the speed test server chosen in Phase 0 (see the plan).
const CloudflareURL = "https://speed.cloudflare.com"

// transferLadder is the sequence of transfer sizes: start small so a slow
// connection wastes nothing, grow until one transfer lasts long enough.
var transferLadder = [...]int64{100_000, 1 * domain.MB, 4 * domain.MB, 10 * domain.MB, 25 * domain.MB, 50 * domain.MB}

const (
	// stallShare: a transfer slower than this share of what the same test had
	// already reached is a stall. TCP only gets faster as transfers grow, so
	// a healthy link never looks like this.
	stallShare = 0.5
	// minReferenceBytes: a smaller transfer may sit whole in the socket
	// buffers, so its rate says nothing about the link.
	minReferenceBytes = 1 * domain.MB
	// transferTimeout ends a transfer that hangs or crawls. The previous step
	// of the ladder, at most ten times smaller, took less than a second, so a
	// healthy transfer needs up to 10 s; at twice that, the speed fell below
	// half, the same collapse stallShare describes.
	transferTimeout = 20 * time.Second
)

// ErrServer means the speed test server answered something unexpected.
var ErrServer = errors.New("speed test server error")

// Speed measures download and upload throughput against a speed test server.
//
// Privacy: the Cloudflare endpoints echo the client's IP address and
// geolocation in cf-meta-* response headers. Speed never reads them; the
// server label comes from CF-RAY, which names Cloudflare's data center.
type Speed struct {
	BaseURL   string        // empty means CloudflareURL; plain http only for loopback (tests)
	UserAgent string        // empty means "AvaNet"
	Target    time.Duration // stop growing once a transfer lasts this long; zero means 1s
	Now       func() time.Time

	timeout time.Duration // zero means transferTimeout; tests shorten it
}

// Run performs a full test within limits. On failure the returned result
// still reports the bytes already used, so callers can charge the budget.
func (s Speed) Run(ctx context.Context, limits domain.TransferLimits) (domain.SpeedResult, error) {
	base, err := s.baseURL()
	if err != nil {
		return domain.SpeedResult{}, err
	}
	if limits.DownloadBytes < transferLadder[0] || limits.UploadBytes < transferLadder[0] {
		return domain.SpeedResult{}, fmt.Errorf("speed test limits below the smallest transfer (%d bytes): %+v", transferLadder[0], limits)
	}

	r := runner{
		base:      base,
		client:    newSpeedClient(),
		userAgent: s.UserAgent,
		target:    s.Target,
		timeout:   s.timeout,
	}
	if r.timeout <= 0 {
		r.timeout = transferTimeout
	}
	if r.userAgent == "" {
		r.userAgent = "AvaNet"
	}
	if r.target <= 0 {
		r.target = time.Second
	}
	now := s.Now
	if now == nil {
		now = time.Now
	}

	result := domain.SpeedResult{Start: now()}

	if result.IdleLatency, err = r.idleLatency(ctx); err != nil {
		return result, err
	}
	// Opens the HTTP connection (TLS included) so the first measured transfer
	// does not pay for it, and learns which data center answers.
	if result.Server, err = r.warmUp(ctx); err != nil {
		return result, err
	}

	down, err := progressive(ctx, limits.DownloadBytes, r.target, r.download, r.reconnect)
	result.DownloadMbps, result.BytesDown = down.mbps, down.used
	result.DownloadCapped, result.DownloadRepeat = down.capped, down.repeat
	if err != nil {
		return result, fmt.Errorf("download: %w", err)
	}

	overhead, err := r.uploadOverhead(ctx)
	if err != nil {
		return result, fmt.Errorf("upload: %w", err)
	}
	up, err := progressive(ctx, limits.UploadBytes, r.target, func(ctx context.Context, size int64) (transfer, error) {
		return r.upload(ctx, size, overhead)
	}, r.reconnect)
	result.UploadMbps, result.BytesUp = up.mbps, up.used
	result.UploadCapped, result.UploadRepeat = up.capped, up.repeat
	if err != nil {
		return result, fmt.Errorf("upload: %w", err)
	}
	return result, nil
}

func (s Speed) baseURL() (*url.URL, error) {
	raw := s.BaseURL
	if raw == "" {
		raw = CloudflareURL
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("speed test URL: %w", err)
	}
	switch {
	case u.Scheme == "https":
		return u, nil
	case u.Scheme == "http" && isLoopback(u.Hostname()):
		return u, nil // local test servers only
	default:
		return nil, fmt.Errorf("speed test URL must use https: %q", raw)
	}
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// newSpeedClient returns a client that follows no redirects (the server must
// answer itself; a redirect could send our traffic elsewhere), asks for no
// compression (it would distort the measurement) and keeps one warm connection.
func newSpeedClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second, // for connecting; transfers have their own
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2:     true,
			DisableCompression:    true,
			MaxIdleConnsPerHost:   1,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// runner holds the state of one test run.
type runner struct {
	base      *url.URL
	client    *http.Client
	userAgent string
	target    time.Duration
	timeout   time.Duration // of each transfer
}

type transfer struct {
	bytes    int64
	duration time.Duration
	mbps     float64
	cut      bool // it timed out: mbps is the average of what did arrive
}

// rate is the transfer as reported to callers.
func (t transfer) rate() domain.TransferRate {
	return domain.TransferRate{Bytes: t.bytes, Mbps: t.mbps}
}

type ladderResult struct {
	mbps   float64
	used   int64
	capped bool
	repeat *domain.TransferRepeat // nil when nothing was repeated
}

// progressive walks the transfer ladder while the next step fits in limit,
// stopping at the first transfer that lasts at least the target duration.
//
// That last transfer is the result, so a passing problem in it would be taken
// for the speed of the link. When it looks wrong (see suspicious), it is
// repeated once over a new connection, if limit allows, and the faster of the
// two counts: a stall only ever slows a transfer, while a slow link is slow
// both times.
func progressive(
	ctx context.Context, limit int64, target time.Duration,
	run func(context.Context, int64) (transfer, error), reconnect func(context.Context) error,
) (ladderResult, error) {
	var res ladderResult
	var fastest float64 // best rate so far, from transfers big enough to trust
	for _, size := range transferLadder {
		if res.used+size > limit {
			res.capped = true
			return res, nil
		}
		t, err := run(ctx, size)
		res.used += t.bytes
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if errors.Is(err, ErrServer) {
			return res, err // it answered, with a refusal: asking again is no use
		}
		first := attempt{t, err}
		if again := repeatSize(size, limit-res.used); first.suspicious(target, fastest) && res.repeat == nil && again > 0 {
			second, secondErr := repeat(ctx, again, run, reconnect)
			res.used += second.bytes
			res.repeat = &domain.TransferRepeat{First: t.rate(), Second: second.rate()}
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			best := fasterOf(first, attempt{second, secondErr})
			t, err = best.transfer, best.err
		}
		if err != nil {
			return res, err
		}
		res.mbps = t.mbps
		if t.cut || t.duration >= target {
			return res, nil
		}
		if size >= minReferenceBytes {
			fastest = max(fastest, t.mbps)
		}
	}
	res.capped = true // even the largest transfer was quicker than the target
	return res, nil
}

// repeatSize is the largest step, up to size, that still fits in room bytes: a
// repeat smaller than the original is still a second look at the link. It is 0
// when only steps too small to be trusted would fit.
func repeatSize(size, room int64) int64 {
	var best int64
	for _, step := range transferLadder {
		if step <= min(size, room) {
			best = step
		}
	}
	if best < min(size, minReferenceBytes) {
		return 0
	}
	return best
}

// attempt is a transfer and how it ended.
type attempt struct {
	transfer
	err error
}

// suspicious reports whether a transfer deserves a second look before it is
// taken for the speed of the link: it failed, timed out, or would end the test
// at a rate that nothing confirms. fastest is the best rate the same test has
// reached so far, 0 while no transfer was big enough to trust. Without it a
// stall and a slow link look the same, and at that point a repeat costs at
// most 1 MB.
func (a attempt) suspicious(target time.Duration, fastest float64) bool {
	if a.err != nil || a.cut {
		return true
	}
	return a.duration >= target && (fastest == 0 || a.mbps < stallShare*fastest)
}

// fasterOf chooses between a transfer that went wrong and its repeat.
func fasterOf(first, second attempt) attempt {
	switch {
	case second.err != nil && first.cut:
		// It hung and then not even the repeat worked: the internet went away,
		// which is an outage and not a speed.
		return second
	case second.err != nil:
		// A failed repeat does not erase a complete measurement: dropping it
		// would hide a link that is really in trouble.
		return first
	case first.err != nil || second.mbps > first.mbps:
		return second
	default:
		return first
	}
}

// repeat runs a transfer again over a new connection. On the old one, TCP
// would still be holding back because of the stall.
func repeat(
	ctx context.Context, size int64,
	run func(context.Context, int64) (transfer, error), reconnect func(context.Context) error,
) (transfer, error) {
	if err := reconnect(ctx); err != nil {
		return transfer{}, err
	}
	return run(ctx, size)
}

// samples is how many times each short calibration is repeated; the minimum
// is kept, since noise only ever adds delay.
const samples = 3

// idleLatency is the TCP handshake time to the server: one network round trip
// with no server processing. (Time to first byte of an HTTP request would add
// the server's own processing, ~40 ms on Cloudflare's speed workers.)
func (r *runner) idleLatency(ctx context.Context) (time.Duration, error) {
	host, port := r.base.Hostname(), r.base.Port()
	if port == "" {
		port = "443"
		if r.base.Scheme == "http" {
			port = "80"
		}
	}
	// Resolve once so DNS time is not counted as latency.
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(addrs) == 0 {
		return 0, fmt.Errorf("resolve %s: %w", host, errors.Join(err, errNoAddress))
	}
	target := net.JoinHostPort(addrs[0].Unmap().String(), port)

	dialer := net.Dialer{Timeout: 5 * time.Second}
	var best time.Duration
	for range samples {
		start := time.Now()
		conn, err := dialer.DialContext(ctx, "tcp", target)
		if err != nil {
			return 0, fmt.Errorf("idle latency: %w", err)
		}
		rtt := time.Since(start)
		if err := conn.Close(); err != nil {
			return 0, fmt.Errorf("idle latency: %w", err)
		}
		if best == 0 || rtt < best {
			best = rtt
		}
	}
	return best, nil
}

// errNoAddress is joined when a lookup succeeds without returning addresses.
var errNoAddress = errors.New("no address found")

// warmUp sends an empty download, opening the connection the transfers reuse.
func (r *runner) warmUp(ctx context.Context) (string, error) {
	resp, err := r.get(ctx, 0)
	if err != nil {
		return "", fmt.Errorf("connect: %w", err)
	}
	if err := drainAndClose(resp, 0); err != nil {
		return "", fmt.Errorf("connect: %w", err)
	}
	return serverLabel(resp.Header, r.base.Hostname()), nil
}

// reconnect replaces the warm connection with a new one, already open. The
// client is replaced too: it could hand out the old connection again, because
// a transfer that hung may not have let go of it yet.
func (r *runner) reconnect(ctx context.Context) error {
	r.client.CloseIdleConnections()
	r.client = newSpeedClient()
	_, err := r.warmUp(ctx)
	return err
}

// uploadTiming is the fixed cost of an upload, measured with empty uploads,
// on each of the two clocks an upload can be timed with.
type uploadTiming struct {
	client time.Duration // request sent → response received, seen by us
	server time.Duration // the server's own receive time (Server-Timing)
	// hasServer: the server reports its timing; without it, uploads fall back
	// to the client clock.
	hasServer bool
}

// uploadOverhead times empty uploads. Their cost (a round trip, the server's
// processing) also applies to every real upload, so it is subtracted.
func (r *runner) uploadOverhead(ctx context.Context) (uploadTiming, error) {
	var best uploadTiming
	for i := range samples {
		t, err := r.timeUpload(ctx, 0)
		if err != nil {
			return uploadTiming{}, err
		}
		if i == 0 {
			best = t.uploadTiming
			continue
		}
		best.client = min(best.client, t.client)
		best.server = min(best.server, t.server)
		best.hasServer = best.hasServer && t.hasServer
	}
	return best, nil
}

// download receives size bytes and returns the transfer rate. When time runs
// out with the data still arriving, what did arrive is the measurement: the
// link was that slow.
func (r *runner) download(ctx context.Context, size int64) (t transfer, err error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	resp, err := r.get(ctx, size)
	if err != nil {
		return transfer{}, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil && !t.cut {
			err = fmt.Errorf("close body: %w", closeErr)
		}
	}()

	// Read at most what was asked for, plus one byte to detect a server that
	// sends more: the budget relies on transfers never exceeding their size.
	body := io.LimitReader(resp.Body, size+1)
	points := []progressPoint{{}}
	buf := make([]byte, 64<<10)
	start := time.Now()
	var total int64
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			total += int64(n)
			points = append(points, progressPoint{at: time.Since(start), bytes: total})
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if errors.Is(readErr, context.DeadlineExceeded) && total > 0 {
			elapsed := time.Since(start)
			return transfer{bytes: total, duration: elapsed, mbps: mbps(total, elapsed), cut: true}, nil
		}
		if readErr != nil {
			return transfer{bytes: total}, fmt.Errorf("read body: %w", readErr)
		}
	}
	if total != size {
		return transfer{bytes: total}, fmt.Errorf("%w: asked for %d bytes, got %d", ErrServer, size, total)
	}

	elapsed := points[len(points)-1].at
	return transfer{bytes: total, duration: elapsed, mbps: throughputMbps(points)}, nil
}

// upload sends size random bytes and returns the transfer rate.
//
// The server's own receive time (Server-Timing: cfSpeedWorker) is used when
// present, as Cloudflare's own speed test does: it cannot be skewed by
// buffering on our side. In Phase 3 validation it agreed with the client
// clock within 1%, which remains the fallback. (curl on Windows measured
// ~25% lower, but the server's clock showed curl itself sending slower.)
// Upload is not slow-start corrected: it is stable from 1 MB.
//
// Unlike a download, an upload that times out measures nothing: part of what
// was sent may still be in this computer's buffers.
func (r *runner) upload(ctx context.Context, size int64, overhead uploadTiming) (transfer, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	t, err := r.timeUpload(ctx, size)
	if err != nil {
		return transfer{bytes: t.sent}, err
	}
	elapsed := t.client - overhead.client
	if t.hasServer && overhead.hasServer {
		elapsed = t.server - overhead.server
	}
	elapsed = max(elapsed, time.Millisecond)
	return transfer{bytes: t.sent, duration: elapsed, mbps: mbps(t.sent, elapsed)}, nil
}

// timedUpload is the raw timing of one upload.
type timedUpload struct {
	uploadTiming
	sent int64
}

func (r *runner) timeUpload(ctx context.Context, size int64) (timedUpload, error) {
	u := r.base.JoinPath("__up")
	body := newRandomReader(size)
	var reqBody io.Reader = body
	if size == 0 {
		reqBody = http.NoBody // a zero-length non-nil body would be sent chunked
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), reqBody)
	if err != nil {
		return timedUpload{}, err
	}
	req.ContentLength = size
	req.Header.Set("User-Agent", r.userAgent)
	req.Header.Set("Content-Type", "application/octet-stream")

	start := time.Now()
	resp, err := r.client.Do(req)
	res := timedUpload{sent: body.sent.Load()}
	if err != nil {
		return res, err
	}
	res.client = time.Since(start)
	res.server, res.hasServer = serverTiming(resp.Header, "cfSpeedWorker")
	if err := drainAndClose(resp, 64<<10); err != nil {
		return res, err
	}
	return res, nil
}

// serverTiming returns the duration of one metric from Server-Timing headers
// (`name;dur=<milliseconds>[;desc=...]`, comma-separated, possibly repeated).
func serverTiming(h http.Header, metric string) (time.Duration, bool) {
	for _, header := range h.Values("Server-Timing") {
		for entry := range strings.SplitSeq(header, ",") {
			params := strings.Split(strings.TrimSpace(entry), ";")
			if !strings.EqualFold(strings.TrimSpace(params[0]), metric) {
				continue
			}
			for _, p := range params[1:] {
				value, found := strings.CutPrefix(strings.TrimSpace(p), "dur=")
				if !found {
					continue
				}
				ms, err := strconv.ParseFloat(value, 64)
				if err != nil || ms < 0 || ms > 3_600_000 {
					return 0, false // malformed or absurd: do not trust it
				}
				return time.Duration(ms * float64(time.Millisecond)), true
			}
		}
	}
	return 0, false
}

func (r *runner) get(ctx context.Context, size int64) (*http.Response, error) {
	u := r.base.JoinPath("__down")
	u.RawQuery = url.Values{"bytes": {strconv.FormatInt(size, 10)}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", r.userAgent)
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: %s", ErrServer, resp.Status)
	}
	return resp, nil
}

// drainAndClose reads at most limit bytes of a response we do not need, so
// the connection can be reused, and checks the status of upload responses.
func drainAndClose(resp *http.Response, limit int64) error {
	_, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, limit))
	closeErr := resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %s", ErrServer, resp.Status)
	}
	return errors.Join(copyErr, closeErr)
}

// serverLabel names the data center from CF-RAY ("<id>-<IATA code>").
func serverLabel(h http.Header, host string) string {
	if ray := h.Get("Cf-Ray"); ray != "" {
		if i := strings.LastIndexByte(ray, '-'); i >= 0 && i < len(ray)-1 {
			return "Cloudflare " + ray[i+1:]
		}
	}
	return host
}

// randomReader yields a number of pseudo-random bytes: incompressible, so
// nothing on the path can shrink the upload, and generated on the fly instead
// of keeping a large buffer in memory.
//
// Each upload has its own, and sent is atomic, because the HTTP client may
// still be reading the body for a moment after a failed request returns.
type randomReader struct {
	rng  *rand.ChaCha8
	size int64
	sent atomic.Int64
}

// newRandomReader seeds the generator from the OS CSPRNG. The bytes only need
// to be incompressible, not secret; a fresh seed avoids sending the same bytes
// every time.
func newRandomReader(size int64) *randomReader {
	var seed [32]byte
	_, _ = cryptorand.Read(seed[:]) // never fails (Go 1.24+: crypto/rand.Read panics instead)
	return &randomReader{rng: rand.NewChaCha8(seed), size: size}
}

func (r *randomReader) Read(p []byte) (int, error) {
	remaining := r.size - r.sent.Load()
	if remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, _ := r.rng.Read(p) // ChaCha8.Read always fills p and returns a nil error
	r.sent.Add(int64(n))
	return n, nil
}
