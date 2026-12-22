// Package report produces the daily reports: at 8h it builds what is missing,
// stores it and tells the user; on demand it loads any day's report.
package report

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Reinaldo-Porfirio/avanet/internal/analysis"
	"github.com/Reinaldo-Porfirio/avanet/internal/domain"
	"github.com/Reinaldo-Porfirio/avanet/internal/ptbr"
	"github.com/Reinaldo-Porfirio/avanet/internal/storage"
)

const (
	// readyHour is when yesterday's report becomes due, local time.
	readyHour = 8
	// lookbackDays limits how far back missing reports are built after the
	// computer was off for a while.
	lookbackDays = 7
	// retentionDays is how long raw samples are kept. Older days live on in
	// their stored reports.
	retentionDays = 90
	// minRecentDays is how many days of the retention period must have
	// measurements before older ones are deleted. A computer whose clock is
	// years ahead would otherwise see its whole history as expired.
	minRecentDays = 7
	// retryAfter spaces out new attempts when building or notifying fails.
	retryAfter = time.Hour
	// maxListedReports is about two years of daily reports.
	maxListedReports = 730
	// recentListedDays are checked for measurements, because a day that was
	// never turned into a report can still be opened.
	recentListedDays = 35
)

// DayEntry is one line of the list of reports. Grade and Headline are empty
// for a day whose report was not built yet.
type DayEntry struct {
	Day      domain.Day `json:"day"`
	Grade    string     `json:"grade,omitempty"`
	Headline string     `json:"headline,omitempty"`
}

// Store is the persistence reports need (implemented by *storage.DB).
type Store interface {
	LoadDay(ctx context.Context, day domain.Day, from, to time.Time) (domain.DayData, error)
	HasMeasurements(ctx context.Context, from, to time.Time) (bool, error)
	DailyReport(ctx context.Context, day domain.Day) (storage.StoredReport, bool, error)
	SaveDailyReport(ctx context.Context, r *storage.StoredReport) error
	MarkReportNotified(ctx context.Context, day domain.Day, at time.Time) error
	PruneRawData(ctx context.Context, before time.Time) error
	ReportSummaries(ctx context.Context, limit int) ([]storage.ReportSummary, error)
}

// Notifier tells the user a report is ready.
type Notifier interface {
	Notify(title, body string) error
}

// Service builds, stores and announces daily reports. Load and Days can be
// called concurrently with Tick; Tick itself belongs to the agent's goroutine.
type Service struct {
	Store    Store
	Notifier Notifier // may be nil for read-only use
	Logger   *slog.Logger
	// Profile returns the profile currently chosen by the user.
	Profile func(ctx context.Context) (domain.Profile, error)

	doneDay domain.Day // the day whose 8h work finished
	retryAt time.Time
}

// Tick does the day's report work once it is due. It is cheap to call on
// every measurement round, and it also covers a computer that was off at 8h:
// the first round after turning it on finds the report still missing.
func (s *Service) Tick(ctx context.Context, now time.Time) error {
	today := domain.DayOf(now)
	// A retry more than retryAfter away was set before the clock was corrected.
	waiting := now.Before(s.retryAt) && s.retryAt.Sub(now) <= retryAfter
	if now.Hour() < readyHour || s.doneDay == today || waiting {
		return nil
	}
	// Independent jobs: notifications that never work must not keep old data
	// from being removed.
	err := errors.Join(
		s.catchUp(ctx, now),
		s.prune(ctx, now))
	if err != nil {
		s.retryAt = now.Add(retryAfter)
		return err
	}
	s.doneDay = today
	return nil
}

// prune deletes raw samples past the retention period.
func (s *Service) prune(ctx context.Context, now time.Time) error {
	recent := 0
	for offset := 0; offset < retentionDays && recent < minRecentDays; offset++ {
		has, err := s.Store.HasMeasurements(ctx, domain.LocalDayStart(now, -offset), domain.LocalDayStart(now, -offset+1))
		if err != nil {
			return err
		}
		if has {
			recent++
		}
	}
	if recent < minRecentDays {
		return nil
	}
	return s.Store.PruneRawData(ctx, domain.LocalDayStart(now, -retentionDays))
}

// catchUp builds the reports missing from the last days and announces only
// the most recent, so a computer off for a week does not get seven toasts.
func (s *Service) catchUp(ctx context.Context, now time.Time) error {
	var pending []*analysis.Daily
	for offset := lookbackDays; offset >= 1; offset-- {
		from, to := domain.LocalDayStart(now, -offset), domain.LocalDayStart(now, -offset+1)
		report, err := s.pendingReport(ctx, from, to, now)
		if err != nil {
			return err
		}
		if report != nil {
			pending = append(pending, report)
		}
	}
	if len(pending) == 0 {
		return nil
	}

	latest := pending[len(pending)-1]
	if s.Notifier != nil {
		title, body := NotificationText(latest, now)
		if err := s.Notifier.Notify(title, body); err != nil {
			return err
		}
		s.Logger.Info("daily report announced", "day", latest.Day)
	}
	for _, r := range pending {
		if err := s.Store.MarkReportNotified(ctx, domain.Day(r.Day), now); err != nil {
			return err
		}
	}
	return nil
}

// pendingReport returns the report of a day the user has not been told
// about, building it if needed; nil when there is nothing to announce.
func (s *Service) pendingReport(ctx context.Context, from, to, now time.Time) (*analysis.Daily, error) {
	day := domain.DayOf(from)
	has, err := s.Store.HasMeasurements(ctx, from, to)
	if err != nil || !has {
		return nil, err
	}
	stored, found, err := s.Store.DailyReport(ctx, day)
	if err != nil {
		return nil, err
	}
	if found && !stored.NotifiedAt.IsZero() {
		return nil, nil
	}
	report, err := s.buildAndSave(ctx, day, from, to, now)
	if errors.Is(err, analysis.ErrNoData) {
		return nil, nil
	}
	return report, err
}

// Load returns the report of any day. Stored reports are reused while they
// match the current profile and format; otherwise they are rebuilt from the
// raw data, which is why changing the profile updates old reports. A day
// still in progress is built but never stored.
func (s *Service) Load(ctx context.Context, day domain.Day, now time.Time) (*analysis.Daily, error) {
	from, err := day.Start(now.Location())
	if err != nil {
		return nil, err
	}
	to := domain.EndOfLocalDay(from)
	if !now.Before(to) {
		return s.loadFinished(ctx, day, from, to, now)
	}
	if now.Before(from) {
		return nil, analysis.ErrNoData
	}
	return s.build(ctx, day, from, to, now)
}

// Days lists the days that have something to show, newest first.
func (s *Service) Days(ctx context.Context, now time.Time) ([]DayEntry, error) {
	stored, err := s.Store.ReportSummaries(ctx, maxListedReports)
	if err != nil {
		return nil, err
	}
	known := make(map[domain.Day]bool, len(stored))
	entries := make([]DayEntry, 0, len(stored)+recentListedDays)
	for _, r := range stored {
		known[r.Day] = true
		entries = append(entries, DayEntry{Day: r.Day, Grade: r.Grade, Headline: r.Headline})
	}

	for offset := range recentListedDays {
		from := domain.LocalDayStart(now, -offset)
		day := domain.DayOf(from)
		if known[day] {
			continue
		}
		has, err := s.Store.HasMeasurements(ctx, from, domain.EndOfLocalDay(from))
		if err != nil {
			return nil, err
		}
		if has {
			entries = append(entries, DayEntry{Day: day})
		}
	}
	// Days are YYYY-MM-DD, so sorting the text sorts them by date.
	slices.SortFunc(entries, func(a, b DayEntry) int { return strings.Compare(string(b.Day), string(a.Day)) })
	return entries, nil
}

// Insights looks at the finished days up to until (yesterday at the latest):
// the patterns of the last week and, when a plan speed is given, how the last
// 30 days compare with it.
func (s *Service) Insights(ctx context.Context, until domain.Day, now time.Time, planDownload, planUpload float64) (*analysis.Insights, error) {
	last, err := until.Start(now.Location())
	if err != nil {
		return nil, err
	}
	if yesterday := domain.LocalDayStart(now, -1); last.After(yesterday) {
		last = yesterday
	}

	var month, week []*analysis.Daily
	for offset := range analysis.PlanWindowDays {
		day := domain.DayOf(domain.LocalDayStart(last, -offset))
		daily, err := s.Load(ctx, day, now)
		if errors.Is(err, analysis.ErrNoData) {
			continue
		}
		if errors.Is(err, errDamaged) {
			s.Logger.Warn("damaged report left out of the insights", "error", err)
			continue
		}
		if err != nil {
			return nil, err
		}
		month = append(month, daily)
		if offset < analysis.PatternWindowDays {
			week = append(week, daily)
		}
	}
	return &analysis.Insights{
		Until:    domain.DayOf(last),
		Patterns: analysis.FindPatterns(week),
		Plan:     analysis.ComparePlan(month, planDownload, planUpload),
	}, nil
}

func (s *Service) loadFinished(ctx context.Context, day domain.Day, from, to, now time.Time) (*analysis.Daily, error) {
	stored, found, err := s.Store.DailyReport(ctx, day)
	if err != nil {
		return nil, err
	}
	if found {
		profile, err := s.Profile(ctx)
		if err != nil {
			return nil, err
		}
		rawGone := from.Before(domain.LocalDayStart(now, -retentionDays))
		current := stored.Version == analysis.Version && stored.Profile == profile.ID
		if current || rawGone {
			report, err := decode(&stored)
			if err == nil || rawGone {
				return report, err
			}
			s.Logger.Warn("rebuilding a damaged report", "error", err)
		}
	}
	return s.buildAndSave(ctx, day, from, to, now)
}

// errDamaged means a stored report cannot be read back.
var errDamaged = errors.New("damaged report")

func decode(stored *storage.StoredReport) (*analysis.Daily, error) {
	var d analysis.Daily
	if err := json.Unmarshal([]byte(stored.JSON), &d); err != nil {
		return nil, fmt.Errorf("%w of %s: %w", errDamaged, stored.Day, err)
	}
	return &d, nil
}

func (s *Service) buildAndSave(ctx context.Context, day domain.Day, from, to, now time.Time) (*analysis.Daily, error) {
	report, err := s.build(ctx, day, from, to, now)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		return nil, fmt.Errorf("encode report of %s: %w", day, err)
	}
	err = s.Store.SaveDailyReport(ctx, &storage.StoredReport{
		Day: day, Profile: domain.ProfileID(report.ProfileID), Version: analysis.Version,
		JSON: string(encoded), GeneratedAt: now,
	})
	if err != nil {
		return nil, err
	}
	return report, nil
}

func (s *Service) build(ctx context.Context, day domain.Day, from, to, now time.Time) (*analysis.Daily, error) {
	profile, err := s.Profile(ctx)
	if err != nil {
		return nil, err
	}
	data, err := s.Store.LoadDay(ctx, day, from, to)
	if err != nil {
		return nil, err
	}
	return analysis.Build(&analysis.Input{Day: day, Start: from, End: to, Now: now, Profile: profile, Data: &data})
}

// NotificationText writes the notification that announces a report.
func NotificationText(r *analysis.Daily, now time.Time) (title, body string) {
	when := "de ontem"
	if day := domain.DayOf(domain.LocalDayStart(now, -1)); string(day) != r.Day {
		if parsed, err := domain.Day(r.Day).Start(now.Location()); err == nil {
			when = "de " + ptbr.DateShort(parsed)
		}
	}
	return "Seu boletim " + when + " está pronto", r.Headline + " Nota do dia: " + ptbr.QualityWord(r.Grade) + "."
}
