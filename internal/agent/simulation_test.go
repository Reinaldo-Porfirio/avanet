package agent

import (
	"context"
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/Reinaldo-Porfirio/avanet/internal/domain"
	"github.com/Reinaldo-Porfirio/avanet/internal/netinfo"
	"github.com/Reinaldo-Porfirio/avanet/internal/storage"
)

// This file simulates what goes wrong around the agent on a real computer:
// the clock changing, the lid closing at a bad moment, the disk filling up.

// Queries shared by the simulations. Timestamps are Unix milliseconds.
const (
	countRounds    = "SELECT COUNT(DISTINCT at_ms) FROM latency_samples"
	countSessions  = "SELECT COUNT(*) FROM agent_sessions"
	coveredMinutes = "SELECT SUM(last_ms - started_ms) / 60000 FROM agent_sessions"
	countOutages   = "SELECT COUNT(*) FROM outages"
	openOutages    = "SELECT COUNT(*) FROM outages WHERE ended_ms IS NULL"
	outageMinutes  = "SELECT SUM(ended_ms - started_ms) / 60000 FROM outages"
	countSpeed     = "SELECT COUNT(*) FROM speed_tests"
)

var errDiskFull = errors.New("database or disk is full")

// flakyStore fails the writes that broken selects by name.
type flakyStore struct {
	Store
	broken func(operation string) bool
}

func (s *flakyStore) fail(operation string) error {
	if s.broken(operation) {
		return errDiskFull
	}
	return nil
}

func (s *flakyStore) EnsureNetwork(ctx context.Context, n domain.Network, ssid string, at time.Time) (storage.NetworkID, error) {
	if err := s.fail("network"); err != nil {
		return 0, err
	}
	return s.Store.EnsureNetwork(ctx, n, ssid, at)
}

func (s *flakyStore) SaveLatency(ctx context.Context, at time.Time, id storage.NetworkID, samples []domain.TargetLatency) error {
	if err := s.fail("latency"); err != nil {
		return err
	}
	return s.Store.SaveLatency(ctx, at, id, samples)
}

func (s *flakyStore) StartOutage(ctx context.Context, id storage.NetworkID, start time.Time) (int64, error) {
	if err := s.fail("start outage"); err != nil {
		return 0, err
	}
	return s.Store.StartOutage(ctx, id, start)
}

func (s *flakyStore) EndOutage(ctx context.Context, id int64, end time.Time) error {
	if err := s.fail("end outage"); err != nil {
		return err
	}
	return s.Store.EndOutage(ctx, id, end)
}

func (s *flakyStore) StartSession(ctx context.Context, at time.Time) (int64, error) {
	if err := s.fail("start session"); err != nil {
		return 0, err
	}
	return s.Store.StartSession(ctx, at)
}

func (s *flakyStore) Beat(ctx context.Context, session int64, at time.Time) error {
	if err := s.fail("beat"); err != nil {
		return err
	}
	return s.Store.Beat(ctx, session, at)
}

func between(from, to int) func(int) bool {
	return func(i int) bool { return i < from || i >= to }
}

func want(t *testing.T, res *runResult, what, query string, expected int64) {
	t.Helper()
	if got := res.db.count(query); got != expected {
		t.Errorf("%s = %d, want %d", what, got, expected)
	}
}

func wantAtMost(t *testing.T, res *runResult, what, query string, limit int64) {
	t.Helper()
	if got := res.db.count(query); got > limit {
		t.Errorf("%s = %d, want at most %d", what, got, limit)
	}
}

// Windows corrects the clock (time server, wrong time zone fixed by hand).
func TestClockMovedBackKeepsMonitoring(t *testing.T) {
	res := run(t, &scenario{rounds: 40, sleepBefore: map[int]time.Duration{20: -time.Hour}})

	want(t, res, "rounds", countRounds, 40)
	want(t, res, "sessions", countSessions, 2)
	wantAtMost(t, res, "covered minutes", coveredMinutes, 41)
}

func TestClockMovedBackDuringOutage(t *testing.T) {
	res := run(t, &scenario{rounds: 40, reachable: between(10, 25), sleepBefore: map[int]time.Duration{20: -time.Hour}})

	want(t, res, "open outages", openOutages, 0)
	wantAtMost(t, res, "minutes of outage", outageMinutes, 16)
	if res.status.Outage {
		t.Error("the status still shows an outage after the internet came back")
	}
}

// A dead motherboard battery starts the computer years off until the time
// server answers.
func TestClockYearsAheadThenCorrected(t *testing.T) {
	const years = 4 * 365 * 24 * time.Hour
	res := run(t, &scenario{rounds: 200, sleepBefore: map[int]time.Duration{5: years, 10: -years}})

	want(t, res, "rounds", countRounds, 200)
	wantAtMost(t, res, "covered minutes", coveredMinutes, 201)
	if res.speedCalls < 3 {
		t.Errorf("%d speed tests in 200 minutes: the test from the future blocked the schedule", res.speedCalls)
	}
}

func TestSpeedTestFromTheFutureDoesNotBlockSchedule(t *testing.T) {
	res := run(t, &scenario{rounds: 10, prepare: func(db *storage.DB) {
		future := domain.SpeedResult{Start: time.Date(2030, 1, 1, 0, 0, 0, 0, time.Local), Server: "x"}
		if err := db.SaveSpeedTest(t.Context(), 0, storage.TriggerScheduled, &future); err != nil {
			t.Fatal(err)
		}
	}})
	if res.speedCalls == 0 {
		t.Error("no speed test ran: a test stored with a future date blocks the schedule")
	}
}

// The previous run crashed in an outage, and an older one had a wrong clock.
func TestRecoveryIgnoresSessionsFromTheFuture(t *testing.T) {
	start := time.Date(2026, 11, 5, 7, 0, 0, 0, time.Local)
	res := run(t, &scenario{rounds: 3, prepare: func(db *storage.DB) {
		ctx := t.Context()
		_, err1 := db.StartSession(ctx, start.AddDate(4, 0, 0))
		id, err2 := db.StartSession(ctx, start)
		err3 := db.Beat(ctx, id, start.Add(10*time.Minute))
		_, err4 := db.StartOutage(ctx, 0, start.Add(5*time.Minute))
		if err := errors.Join(err1, err2, err3, err4); err != nil {
			t.Fatal(err)
		}
	}})
	want(t, res, "minutes of outage", outageMinutes, 5)
}

// The lid closes in the middle of a round, not between two.
func TestSleepDuringRound(t *testing.T) {
	res := run(t, &scenario{
		rounds:    20,
		reachable: func(i int) bool { return i != 10 }, // cut short by the sleep
		onProbe: func(clock *fakeClock, round int) {
			if round == 10 {
				clock.advance(8 * time.Hour)
			}
		},
	})
	wantAtMost(t, res, "covered minutes", coveredMinutes, 25)
	want(t, res, "sessions", countSessions, 2)
	want(t, res, "rounds (the interrupted one says nothing)", countRounds, 19)
}

func TestSleepDuringSpeedTest(t *testing.T) {
	res := run(t, &scenario{rounds: 20, onSpeed: func(clock *fakeClock, test int) error {
		if test == 1 {
			clock.advance(8 * time.Hour)
		}
		return nil
	}})
	wantAtMost(t, res, "covered minutes", coveredMinutes, 25)
	// Only the retry, 15 minutes later, counts.
	want(t, res, "speed tests recorded", countSpeed, 1)
	if res.speedCalls != 2 {
		t.Errorf("%d speed tests ran, want the interrupted one and its retry", res.speedCalls)
	}
}

// A slow connection makes the test last longer than the pause between rounds.
func TestLongSpeedTestIsNotMistakenForSleep(t *testing.T) {
	res := run(t, &scenario{rounds: 20, onSpeed: func(clock *fakeClock, _ int) error {
		clock.advance(2 * time.Minute)
		return nil
	}, onProbe: func(clock *fakeClock, _ int) { clock.advance(3 * time.Second) },
		sleepBefore: map[int]time.Duration{1: 70 * time.Second}})
	want(t, res, "sessions", countSessions, 1)
}

func TestOutageIsRecordedDespiteFailedWrites(t *testing.T) {
	for _, operation := range []string{"start outage", "end outage", "latency", "network"} {
		t.Run(operation, func(t *testing.T) {
			failures, round := 3, 0
			res := run(t, &scenario{
				rounds: 40, reachable: between(10, 20),
				onProbe: func(_ *fakeClock, i int) { round = i },
				store: func(db Store) Store {
					return &flakyStore{Store: db, broken: func(op string) bool {
						if op != operation || failures == 0 || round < 10 {
							return false
						}
						failures--
						return true
					}}
				},
			})
			want(t, res, "outages", countOutages, 1)
			want(t, res, "open outages", openOutages, 0)
			want(t, res, "minutes of outage", outageMinutes, 10)
			if res.status.Outage {
				t.Error("the status still shows an outage after the internet came back")
			}
		})
	}
}

// The disk is full for half an hour, with an outage inside it.
func TestFullDiskDelaysButDoesNotLoseTheOutage(t *testing.T) {
	round := 0
	res := run(t, &scenario{
		rounds: 80, reachable: between(30, 40),
		onProbe: func(_ *fakeClock, i int) { round = i },
		store: func(db Store) Store {
			return &flakyStore{Store: db, broken: func(string) bool { return round >= 20 && round < 50 }}
		},
	})
	want(t, res, "outages", countOutages, 1)
	want(t, res, "minutes of outage", outageMinutes, 10)
	want(t, res, "rounds", countRounds, 50)
	want(t, res, "sessions", countSessions, 2)
	wantAtMost(t, res, "covered minutes (nothing was recorded while full)", coveredMinutes, 52)
}

// One bad moment must not leave hours without a speed test.
func TestFailedSpeedTestIsRetriedOnceSoon(t *testing.T) {
	timeout := errors.New("timeout")
	res := run(t, &scenario{rounds: 45, onSpeed: func(_ *fakeClock, test int) error {
		if test == 1 {
			return timeout
		}
		return nil
	}})
	want(t, res, "speed tests recorded in 45 minutes", countSpeed, 1)

	res = run(t, &scenario{rounds: 60, onSpeed: func(*fakeClock, int) error { return timeout }})
	if res.speedCalls > 2 {
		t.Errorf("%d attempts in an hour: a broken server must not be hammered", res.speedCalls)
	}
}

// Wi-Fi off or cable unplugged: there is no interface at all.
func TestNoNetworkAtAll(t *testing.T) {
	res := run(t, &scenario{
		rounds: 30, reachable: between(10, 20),
		network: func(round int) (domain.Network, error) {
			if !between(10, 20)(round) {
				return domain.Network{}, netinfo.ErrNoConnection
			}
			return homeWiFi, nil
		},
	})
	want(t, res, "outages", countOutages, 1)
	want(t, res, "minutes of outage", outageMinutes, 10)
	want(t, res, "rounds", countRounds, 30)
}

func TestHistoryDeletedDuringOutage(t *testing.T) {
	var db *storage.DB
	res := run(t, &scenario{
		rounds: 40, reachable: between(10, 25),
		prepare: func(opened *storage.DB) { db = opened },
		onWait: func(_ *Agent, n int) {
			if n == 15 {
				if err := db.DeleteHistory(t.Context(), "2026-11-05"); err != nil {
					t.Error(err)
				}
			}
		},
	})
	want(t, res, "outages", countOutages, 1)
	want(t, res, "open outages", openOutages, 0)
	want(t, res, "rounds after deleting", countRounds, 25)
}

// A company, school or VPN network that blocks pings but carries everything
// else.
func TestBlockedPingsAreNotAnOutage(t *testing.T) {
	res := run(t, &scenario{
		rounds: 30, reachable: func(int) bool { return false }, web: func(int) bool { return true },
	})
	want(t, res, "outages", countOutages, 0)
	want(t, res, "rounds taken as total loss", "SELECT COUNT(DISTINCT at_ms) FROM latency_samples WHERE target <> 'gateway' AND received = 0", 1)
	if res.speedCalls == 0 {
		t.Error("no speed test ran on a network that works")
	}
	if res.status.Quality != domain.QualityGood || res.status.Outage {
		t.Errorf("status = %+v, want a good connection", res.status)
	}
}

// A real outage on a network that blocks pings must still be noticed.
func TestOutageOnNetworkThatBlocksPings(t *testing.T) {
	res := run(t, &scenario{
		rounds: 40, reachable: func(int) bool { return false }, web: between(10, 20),
	})
	want(t, res, "outages", countOutages, 1)
	want(t, res, "minutes of outage", outageMinutes, 10)
}

// Days of everything going wrong at once: outages, sleep, a disk that refuses
// writes and failing speed tests, in random order. What the database says at
// the end must match what the script made happen.
func TestRandomTroubleForDays(t *testing.T) {
	const rounds = 3 * 24 * 12 // three days of the basic profile
	for seed := range uint64(6) {
		rng := rand.New(rand.NewPCG(seed, 2026))
		down := make([]bool, rounds+1)
		for i := 0; i < rounds; i++ {
			if rng.IntN(40) == 0 {
				for end := min(i+1+rng.IntN(12), rounds); i < end; i++ {
					down[i] = true
				}
			}
		}
		sleeps := map[int]time.Duration{}
		for range 10 {
			sleeps[1+rng.IntN(rounds-1)] = time.Duration(20+rng.IntN(600)) * time.Minute
		}

		// The last rounds are calm, so what was pending has time to be written.
		calm := rounds - 20
		for i := calm; i <= rounds; i++ {
			down[i] = false
		}
		round := 0
		res := run(t, &scenario{
			rounds: rounds, profile: domain.ProfileBasic, sleepBefore: sleeps,
			reachable: func(i int) bool { return !down[i] },
			onProbe:   func(_ *fakeClock, i int) { round = i },
			onSpeed: func(*fakeClock, int) error {
				if rng.IntN(4) == 0 {
					return errors.New("timeout")
				}
				return nil
			},
			store: func(db Store) Store {
				return &flakyStore{Store: db, broken: func(string) bool { return round > 0 && round < calm && rng.IntN(15) == 0 }}
			},
		})

		// Two failed rounds in a row, with no sleep between them, are an outage.
		outages, failures := int64(0), 0
		for i := range rounds {
			if _, slept := sleeps[i]; slept {
				failures = 0
			}
			if !down[i] {
				failures = 0
				continue
			}
			failures++
			if failures == outageThreshold {
				outages++
			}
		}
		t.Logf("seed %d: %d outages, %d speed tests", seed, outages, res.speedCalls)
		want(t, res, "outages", countOutages, outages)
		want(t, res, "open outages", openOutages, 0)
		wantAtMost(t, res, "covered minutes", coveredMinutes, rounds*5+5)
		wantAtMost(t, res, "MB used in the worst day", "SELECT MAX(bytes) / 1000000 FROM data_usage", 2000)
		if res.status.Outage {
			t.Errorf("seed %d: the status is stuck in an outage", seed)
		}
	}
}
