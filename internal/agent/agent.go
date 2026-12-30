// Package agent is AvaNet's background monitor: it runs latency rounds at
// the profile's interval, schedules speed tests within the data budget,
// detects outages and records everything, plus how long it was running
// ("coverage").
package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/Reinaldo-Porfirio/avanet/internal/domain"
	"github.com/Reinaldo-Porfirio/avanet/internal/netinfo"
	"github.com/Reinaldo-Porfirio/avanet/internal/probe"
	"github.com/Reinaldo-Porfirio/avanet/internal/storage"
)

const (
	// outageThreshold consecutive unreachable rounds make an outage.
	outageThreshold = 2
	// A pause longer than gapFactor intervals means the computer slept or
	// hibernated: a new session starts, and it is not counted as an outage.
	gapFactor = 3
	// speedRetryDelay is the wait before the single new attempt of an automatic
	// speed test that failed. Without it, one bad moment would leave the
	// profile's whole interval, up to hours, without a speed measurement.
	speedRetryDelay = 15 * time.Minute
)

// Sources are the measurements the agent combines.
type Sources struct {
	Network func() (domain.Network, error)
	WiFi    func() (domain.WiFi, error)
	Latency LatencyProbe
	// Web measures the same targets over HTTPS. It is asked only when no ping
	// is answered, to tell an outage from a network that blocks pings.
	Web   LatencyProbe
	Speed SpeedRunner
}

// LatencyProbe measures the router (when gateway is valid) and the targets.
type LatencyProbe func(ctx context.Context, gateway netip.Addr, targets []probe.Target) (probe.Round, error)

// Store is the persistence the agent needs (implemented by *storage.DB).
type Store interface {
	UsageStore
	EnsureNetwork(ctx context.Context, n domain.Network, ssid string, at time.Time) (storage.NetworkID, error)
	SaveLatency(ctx context.Context, at time.Time, network storage.NetworkID, samples []domain.TargetLatency) error
	SaveWiFi(ctx context.Context, at time.Time, network storage.NetworkID, w domain.WiFi) error
	SaveSpeedTest(ctx context.Context, network storage.NetworkID, trigger storage.SpeedTrigger, r *domain.SpeedResult) error
	LastSpeedTest(ctx context.Context) (time.Time, bool, error)
	StartOutage(ctx context.Context, network storage.NetworkID, start time.Time) (int64, error)
	EndOutage(ctx context.Context, id int64, end time.Time) error
	CloseOpenOutages(ctx context.Context, at time.Time) error
	StartSession(ctx context.Context, at time.Time) (int64, error)
	Beat(ctx context.Context, session int64, at time.Time) error
	LastBeat(ctx context.Context) (time.Time, bool, error)
}

// Clock abstracts time so tests can run days of monitoring in milliseconds.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Config tunes the agent.
type Config struct {
	Profile domain.Profile
	Logger  *slog.Logger
	Clock   Clock // nil means the real clock
	// OnRound, if set, receives the status after every round (the console
	// mode prints it). It runs on the agent's goroutine and must be quick.
	OnRound func(Status)
	// Reports, if set, is told the time after every round so it can do its
	// daily work when due.
	Reports ReportTicker
}

// ReportTicker does the daily report work when it is due.
type ReportTicker interface {
	Tick(ctx context.Context, now time.Time) error
}

// Status is a snapshot of the latest measurements, for the tray and the panel.
type Status struct {
	At         time.Time
	Network    domain.Network
	Internet   domain.LatencyStats // best internet target of the last round
	BestTarget string
	HasGateway bool
	Gateway    domain.LatencyStats // the router, when HasGateway
	Quality    domain.Quality
	Outage     bool
	// SSID and SignalPercent describe the Wi-Fi in use; SignalPercent is 0 on
	// other connections.
	SSID          string
	SignalPercent int
	LastSpeed     *domain.SpeedResult
	SpeedRunning  bool
	// SpeedNotice explains why the latest requested speed test did not run.
	SpeedNotice string
}

// settingsUpdate is a change waiting for the agent's goroutine to apply it.
type settingsUpdate struct {
	profile domain.Profile
	budget  domain.DataBudget
}

// Agent is the background monitor. Create it with New.
type Agent struct {
	cfg   Config
	src   Sources
	store Store
	clock Clock
	log   *slog.Logger

	manualSpeed     chan struct{}
	settingsChanged chan struct{}

	mu      sync.Mutex
	status  Status
	pending *settingsUpdate

	// Loop state, only touched by Run's goroutine.
	session     int64         // 0: the next heartbeat starts one
	lastSeen    time.Time     // latest heartbeat, stored or not
	lastSaved   time.Time     // latest heartbeat the database accepted
	gapInterval time.Duration // base of the sleep detection
	outages     *outageLog
	pingless    int // consecutive rounds without pings but with web access
	degradation domain.DegradationDetector
	lastSpeed   time.Time // latest automatic speed test
	retrySpeed  time.Time // when to repeat one that failed; zero if none did
}

// New validates the configuration and returns an agent ready to Run.
func New(cfg *Config, sources *Sources, store Store) (*Agent, error) {
	src := *sources // the agent changes its own copy
	switch {
	case cfg.Profile.LightInterval <= 0 || cfg.Profile.SpeedInterval <= 0:
		return nil, fmt.Errorf("invalid profile intervals: %+v", cfg.Profile)
	case cfg.Logger == nil:
		return nil, errors.New("agent needs a logger")
	case src.Network == nil || src.WiFi == nil || src.Latency == nil || src.Web == nil || src.Speed.Run == nil || src.Speed.Counters == nil:
		return nil, errors.New("agent needs every measurement source")
	case store == nil:
		return nil, errors.New("agent needs a store")
	}
	if err := src.Speed.Budget.Validate(); err != nil {
		return nil, err
	}

	clock := cfg.Clock
	if clock == nil {
		clock = realClock{}
	}
	src.Speed.Usage = store
	src.Speed.Now = clock.Now

	outages, err := newOutageLog(store, cfg.Logger)
	if err != nil {
		return nil, err
	}
	return &Agent{
		cfg: *cfg, src: src, store: store, clock: clock, log: cfg.Logger,
		manualSpeed:     make(chan struct{}, 1),
		settingsChanged: make(chan struct{}, 1),
		gapInterval:     cfg.Profile.LightInterval,
		outages:         outages,
	}, nil
}

// Status returns the latest snapshot. Safe for concurrent use.
func (a *Agent) Status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status
}

// RequestSpeedTest asks for a speed test as soon as possible (it still
// respects the data budget). Safe for concurrent use; extra requests while
// one is pending are ignored.
func (a *Agent) RequestSpeedTest() {
	select {
	case a.manualSpeed <- struct{}{}:
	default:
	}
}

// ApplySettings changes the profile and the data budget while the agent runs,
// without restarting it. Safe for concurrent use. The change takes effect
// before the next round, which it also brings forward.
func (a *Agent) ApplySettings(profile *domain.Profile, budget domain.DataBudget) error {
	if profile.LightInterval <= 0 || profile.SpeedInterval <= 0 {
		return fmt.Errorf("invalid profile intervals: %+v", profile)
	}
	if err := budget.Validate(); err != nil {
		return err
	}
	a.mu.Lock()
	a.pending = &settingsUpdate{profile: *profile, budget: budget}
	a.mu.Unlock()

	select {
	case a.settingsChanged <- struct{}{}:
	default:
	}
	return nil
}

// applyPendingSettings runs on the agent's goroutine, between rounds, so a
// round never sees half of a change.
func (a *Agent) applyPendingSettings() {
	a.mu.Lock()
	update := a.pending
	a.pending = nil
	a.mu.Unlock()
	if update == nil {
		return
	}

	// The next round arrives on the old schedule. Judging it by a shorter new
	// interval would mistake the normal wait for the computer having slept.
	a.gapInterval = max(a.cfg.Profile.LightInterval, update.profile.LightInterval)
	a.cfg.Profile = update.profile
	a.src.Speed.Budget = update.budget
	a.log.Info("settings applied", "profile", update.profile.ID, "mobile_enabled", update.budget.MobileEnabled)
}

// Run monitors until ctx is cancelled. It only returns an error if the agent
// cannot start; problems during monitoring are logged and retried.
func (a *Agent) Run(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.recoverPreviousRun(ctx); err != nil {
		return err
	}
	if err := a.beat(ctx, a.clock.Now()); err != nil {
		return err
	}
	last, ok, err := a.store.LastSpeedTest(ctx)
	if err != nil {
		return err
	}
	if ok {
		a.lastSpeed = last
	}
	a.log.Info("monitoring started", "profile", a.cfg.Profile.ID,
		"light_interval", a.cfg.Profile.LightInterval, "speed_interval", a.cfg.Profile.SpeedInterval)

	for ctx.Err() == nil {
		a.applyPendingSettings()
		started := a.clock.Now()
		if err := a.round(ctx); err != nil && ctx.Err() == nil {
			a.log.Error("measurement round failed", "error", err)
		}

		// A pending request is served before waiting: someone clicked the button.
		select {
		case <-a.manualSpeed:
			a.runManualSpeed(ctx)
		default:
		}

		wait := a.cfg.Profile.LightInterval - a.clock.Now().Sub(started)
		select {
		case <-ctx.Done():
		case <-a.clock.After(max(wait, 0)):
		case <-a.settingsChanged:
		case <-a.manualSpeed:
			a.runManualSpeed(ctx)
		}
	}

	a.shutdown(ctx)
	return nil
}

// recoverPreviousRun closes outages a previous run left open, dating their
// end at its last heartbeat (the last moment anything was observed).
func (a *Agent) recoverPreviousRun(ctx context.Context) error {
	last, ok, err := a.store.LastBeat(ctx)
	if err != nil || !ok {
		return err
	}
	return a.store.CloseOpenOutages(ctx, last)
}

// round measures everything once. A failed write is reported but does not end
// the round: the agent keeps watching the connection, and what must not be
// lost (outages) is written later.
func (a *Agent) round(ctx context.Context) error {
	_, saveErr := a.checkpoint(ctx)

	network, netErr := a.src.Network()
	if netErr != nil && !errors.Is(netErr, netinfo.ErrNoConnection) {
		a.log.Warn("network information unavailable", "error", netErr)
	}
	var netID storage.NetworkID
	if netErr == nil {
		var err error
		netID, err = a.recordNetwork(ctx, network, a.clock.Now())
		saveErr = errors.Join(saveErr, err)
	}

	round, reachable, err := a.probeLatency(ctx, network.Gateway)
	if err != nil {
		return errors.Join(saveErr, err)
	}
	paused, err := a.checkpoint(ctx)
	saveErr = errors.Join(saveErr, err)
	if paused {
		return saveErr // the computer slept mid-round: its numbers mean nothing
	}
	saveErr = errors.Join(saveErr,
		a.store.SaveLatency(ctx, round.Start, netID, toSamples(round)),
		a.outages.observe(round.Start, reachable, netID),
		a.outages.flush(ctx))

	best, answered := round.Best()
	degraded := a.degradation.Observe(round.Start, best.Stats.Median, answered)
	a.updateStatus(func(s *Status) {
		s.At, s.Network, s.Outage = round.Start, network, a.outages.ongoing()
		s.Internet, s.BestTarget, s.Quality = best.Stats, best.Target.Name, domain.QuickQuality(best.Stats)
		if !answered {
			s.Quality = domain.QualityPoor
		}
		s.HasGateway = round.Gateway != nil
		if s.HasGateway {
			s.Gateway = round.Gateway.Stats
		}
	})

	// While the database refuses writes, a speed test could not be charged to
	// the data budget, so none runs.
	if netErr == nil && reachable && saveErr == nil {
		a.maybeSpeedTest(ctx, network, netID, degraded)
	}
	if a.cfg.OnRound != nil {
		a.cfg.OnRound(a.Status())
	}
	if a.cfg.Reports != nil {
		// A report problem must never stop the measurements.
		if err := a.cfg.Reports.Tick(ctx, a.clock.Now()); err != nil && ctx.Err() == nil {
			a.log.Error("daily report failed", "error", err)
		}
	}
	return saveErr
}

// probeLatency measures one round and reports whether the internet is
// reachable. Pings that nobody answers mean an outage only if the web does not
// answer either: some company, school and VPN networks block just the pings.
func (a *Agent) probeLatency(ctx context.Context, gateway netip.Addr) (round probe.Round, reachable bool, err error) {
	round, err = a.src.Latency(ctx, gateway, probe.InternetTargets())
	if err != nil {
		return probe.Round{}, false, err
	}
	if round.InternetReachable() {
		a.pingless = 0
		return round, true, nil
	}

	web, err := a.src.Web(ctx, netip.Addr{}, probe.InternetTargets())
	if err != nil {
		return probe.Round{}, false, err
	}
	if !web.InternetReachable() {
		return round, false, nil
	}
	// The first such round may be a real burst of loss, and is kept as such.
	// From the second on, the network blocks pings and the web is the measure.
	a.pingless++
	if a.pingless >= outageThreshold {
		if a.pingless == outageThreshold {
			a.log.Info("this network does not answer pings; measuring latency over HTTPS")
		}
		round.Internet = web.Internet
	}
	return round, true, nil
}

// checkpoint records that the agent is alive now, or that it was paused since
// the last checkpoint. A pause (sleep, hibernation, the clock being changed)
// is neither coverage nor an outage: an ongoing outage ends when last seen.
func (a *Agent) checkpoint(ctx context.Context) (paused bool, err error) {
	now := a.clock.Now()
	if gap := wallTime(a.lastSeen, now); a.isPause(gap) {
		paused = true
		a.log.Info("monitoring gap detected (sleep, hibernation or clock change)", "since", a.lastSeen, "gap", gap.Round(time.Second))
		a.outages.interrupt(a.lastSeen)
		a.session = 0
	}
	return paused, a.beat(ctx, now)
}

// beat extends the session, or starts one when there is none or the database
// refused the heartbeats for so long that extending it would claim coverage
// of a period in which nothing was recorded.
func (a *Agent) beat(ctx context.Context, at time.Time) (err error) {
	if a.session != 0 && a.isPause(wallTime(a.lastSaved, at)) {
		a.session = 0
	}
	a.lastSeen, a.gapInterval = at, a.cfg.Profile.LightInterval

	if a.session == 0 {
		a.session, err = a.store.StartSession(ctx, at)
	} else {
		err = a.store.Beat(ctx, a.session, at)
	}
	if err != nil {
		return err
	}
	a.lastSaved = at
	return nil
}

// isPause reports whether so much time between two heartbeats, in either
// direction, means the monitoring stopped or the clock was changed.
func (a *Agent) isPause(elapsed time.Duration) bool {
	return elapsed.Abs() > gapFactor*a.gapInterval
}

// wallTime is the time between two moments on the computer's clock. Go's
// time.Now also carries a monotonic reading, which Sub prefers and which would
// hide a change of the clock; Round(0) removes it.
func wallTime(from, to time.Time) time.Duration { return to.Round(0).Sub(from.Round(0)) }

func (a *Agent) recordNetwork(ctx context.Context, network domain.Network, now time.Time) (storage.NetworkID, error) {
	var wifi *domain.WiFi
	if network.Kind == domain.ConnectionWiFi {
		if w, err := a.src.WiFi(); err == nil {
			wifi = &w
		} else {
			a.log.Debug("wi-fi details unavailable", "error", err)
		}
	}
	ssid, signal := "", 0
	if wifi != nil {
		ssid, signal = wifi.SSID, wifi.SignalPercent
	}
	a.updateStatus(func(s *Status) { s.SSID, s.SignalPercent = ssid, signal })
	id, err := a.store.EnsureNetwork(ctx, network, ssid, now)
	if err != nil {
		return 0, err
	}
	if wifi != nil {
		if err := a.store.SaveWiFi(ctx, now, id, *wifi); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// maybeSpeedTest runs a scheduled or adaptive test when one is due.
func (a *Agent) maybeSpeedTest(ctx context.Context, network domain.Network, netID storage.NetworkID, degraded bool) {
	now := a.clock.Now()
	limits, used, planErr := a.src.Speed.Plan(ctx, network)
	if planErr != nil {
		if !errors.Is(planErr, domain.ErrMobileDataDisabled) && !errors.Is(planErr, domain.ErrBudgetExhausted) {
			a.log.Error("speed test planning failed", "error", planErr)
		}
		return
	}

	class := domain.ClassOf(network)
	next := domain.NextSpeedTest(domain.SpeedSchedule{
		Now: now, Last: a.lastSpeed, Interval: a.cfg.Profile.SpeedInterval,
		RemainingBytes: a.src.Speed.Budget.Daily(class) - used, TestCost: limits.Total(),
		EndOfDay: domain.EndOfLocalDay(now),
	})
	retry := !a.retrySpeed.IsZero() && !now.Before(a.retrySpeed)
	switch {
	case !now.Before(next) || retry:
		a.runSpeedTest(ctx, network, netID, storage.TriggerScheduled)
	case degraded:
		a.log.Info("latency degraded; running an extra speed test", "baseline", a.degradation.Baseline())
		a.runSpeedTest(ctx, network, netID, storage.TriggerAdaptive)
	}
}

func (a *Agent) runManualSpeed(ctx context.Context) {
	network, err := a.src.Network()
	if err != nil {
		a.setSpeedNotice("Sem conexão: teste de velocidade não executado.")
		return
	}
	netID, err := a.recordNetwork(ctx, network, a.clock.Now())
	if err != nil {
		a.log.Error("record network failed", "error", err)
	}
	a.runSpeedTest(ctx, network, netID, storage.TriggerManual)
}

func (a *Agent) runSpeedTest(ctx context.Context, network domain.Network, netID storage.NetworkID, trigger storage.SpeedTrigger) {
	// The test takes long enough for the computer to sleep in the middle of it.
	a.logCheckpoint(ctx)
	startedAt := a.clock.Now()
	a.updateStatus(func(s *Status) { s.SpeedRunning = true })
	out, err := a.src.Speed.Measure(ctx, network, nil)
	a.updateStatus(func(s *Status) { s.SpeedRunning = false })
	if a.logCheckpoint(ctx) && err == nil {
		err = errPaused
	}
	if trigger != storage.TriggerManual {
		a.scheduleAfter(startedAt, err)
	}
	switch {
	case errors.Is(err, domain.ErrMobileDataDisabled):
		a.setSpeedNotice("Dados móveis: teste de velocidade desligado para economizar sua franquia.")
		return
	case errors.Is(err, domain.ErrBudgetExhausted):
		a.setSpeedNotice("Orçamento de dados de hoje esgotado; volta à meia-noite.")
		return
	case err != nil:
		if ctx.Err() == nil {
			a.log.Warn("speed test failed", "trigger", trigger, "error", err)
			a.setSpeedNotice("O teste de velocidade falhou; tentaremos de novo mais tarde.")
		}
		return
	}

	if err := a.store.SaveSpeedTest(ctx, netID, trigger, &out.Result); err != nil {
		a.log.Error("save speed test failed", "error", err)
	}
	a.logSpeedTest(trigger, &out.Result)
	result := out.Result
	a.updateStatus(func(s *Status) { s.LastSpeed, s.SpeedNotice = &result, "" })
}

// logSpeedTest records a test. When a transfer was repeated, both measurements
// go along, to tell later which one became the result.
func (a *Agent) logSpeedTest(trigger storage.SpeedTrigger, r *domain.SpeedResult) {
	attrs := []any{
		"trigger", trigger, "down_mbps", r.DownloadMbps, "up_mbps", r.UploadMbps, "bytes", r.BytesUsed(),
		"down_repeated", r.DownloadRepeat != nil, "up_repeated", r.UploadRepeat != nil,
	}
	if r.DownloadRepeat != nil {
		attrs = append(attrs, repeatGroup("down_repeat", *r.DownloadRepeat))
	}
	if r.UploadRepeat != nil {
		attrs = append(attrs, repeatGroup("up_repeat", *r.UploadRepeat))
	}
	a.log.Info("speed test", attrs...)
}

func repeatGroup(name string, r domain.TransferRepeat) slog.Attr {
	return slog.Group(name,
		"first_mbps", r.First.Mbps, "first_bytes", r.First.Bytes,
		"second_mbps", r.Second.Mbps, "second_bytes", r.Second.Bytes)
}

// errPaused discards a speed test during which the computer slept.
var errPaused = errors.New("the computer slept during the test")

// logCheckpoint is checkpoint for the places that cannot return its error.
func (a *Agent) logCheckpoint(ctx context.Context) (paused bool) {
	paused, err := a.checkpoint(ctx)
	if err != nil && ctx.Err() == nil {
		a.log.Error("heartbeat failed", "error", err)
	}
	return paused
}

// scheduleAfter moves the schedule after an automatic test. Even a failed one
// moves it, so a broken server is not hammered every round; the first failure
// in a row earns one early retry.
func (a *Agent) scheduleAfter(startedAt time.Time, err error) {
	wasRetry := !a.retrySpeed.IsZero()
	a.lastSpeed, a.retrySpeed = startedAt, time.Time{}
	if err != nil && !wasRetry {
		a.retrySpeed = startedAt.Add(speedRetryDelay)
	}
}

func (a *Agent) setSpeedNotice(msg string) {
	a.updateStatus(func(s *Status) { s.SpeedNotice = msg })
}

func (a *Agent) updateStatus(change func(*Status)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change(&a.status)
}

// shutdown records the final heartbeat and any outage still in memory. It runs
// after cancellation, so it detaches from ctx with a short deadline of its own.
func (a *Agent) shutdown(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), accountingTimeout)
	defer cancel()
	_, err := a.checkpoint(ctx)
	if err := errors.Join(err, a.outages.flush(ctx)); err != nil {
		a.log.Error("final heartbeat failed", "error", err)
	}
	a.log.Info("monitoring stopped")
}

func toSamples(r probe.Round) []domain.TargetLatency {
	samples := make([]domain.TargetLatency, 0, len(r.Internet)+1)
	if r.Gateway != nil {
		samples = append(samples, domain.TargetLatency{Target: domain.GatewayTarget, Stats: r.Gateway.Stats})
	}
	for _, res := range r.Internet {
		samples = append(samples, domain.TargetLatency{Target: res.Target.Name, Stats: res.Stats})
	}
	return samples
}
