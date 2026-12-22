package agent

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Reinaldo-Porfirio/avanet/internal/domain"
	"github.com/Reinaldo-Porfirio/avanet/internal/storage"
)

// outageLog detects outages and keeps each one in memory until the database
// has it whole: a write that fails (full disk, locked file) is tried again
// with the next round instead of losing the outage.
type outageLog struct {
	store    Store
	log      *slog.Logger
	detector *domain.OutageDetector
	unsaved  []outageRecord // oldest first; only the last can be ongoing
}

type outageRecord struct {
	outage  domain.Outage
	network storage.NetworkID
	id      int64 // database row; 0 until it is created
}

func newOutageLog(store Store, log *slog.Logger) (*outageLog, error) {
	detector, err := domain.NewOutageDetector(outageThreshold)
	if err != nil {
		return nil, err
	}
	return &outageLog{store: store, log: log, detector: detector}, nil
}

// ongoing reports whether the internet is out right now.
func (o *outageLog) ongoing() bool {
	return len(o.unsaved) > 0 && o.unsaved[len(o.unsaved)-1].outage.End.IsZero()
}

// observe records in memory whether a round reached the internet.
func (o *outageLog) observe(at time.Time, reachable bool, network storage.NetworkID) error {
	event, err := o.detector.Observe(at, reachable)
	if err != nil {
		return err
	}
	switch event.Kind {
	case domain.OutageStarted:
		o.log.Warn("internet outage started", "since", event.Outage.Start)
		o.unsaved = append(o.unsaved, outageRecord{outage: event.Outage, network: network})
	case domain.OutageEnded:
		o.end(event.Outage.End)
	case domain.OutageNoChange:
	}
	return nil
}

// interrupt ends an ongoing outage at the last moment it was observed and
// forgets the failures seen so far, because the monitoring itself paused.
func (o *outageLog) interrupt(lastSeen time.Time) {
	o.detector.Reset()
	if o.ongoing() {
		o.end(lastSeen)
	}
}

func (o *outageLog) end(at time.Time) {
	last := &o.unsaved[len(o.unsaved)-1].outage
	last.End = at
	o.log.Info("internet outage ended", "duration", last.End.Sub(last.Start).Round(time.Second))
}

// flush writes to the database what is not there yet.
func (o *outageLog) flush(ctx context.Context) error {
	for len(o.unsaved) > 0 {
		record := &o.unsaved[0]
		if record.id == 0 {
			id, err := o.store.StartOutage(ctx, record.network, record.outage.Start)
			if err != nil {
				// The user may have deleted the history, and the network with
				// it: the next attempt goes without the network.
				record.network = 0
				return err
			}
			record.id = id
		}
		if record.outage.End.IsZero() {
			return nil // ongoing: its row stays open
		}
		err := o.store.EndOutage(ctx, record.id, record.outage.End)
		if err != nil && !errors.Is(err, storage.ErrInvalidInput) {
			return err
		}
		if err != nil { // the row is gone or already closed: retrying is useless
			o.log.Warn("outage could not be closed", "error", err)
		}
		o.unsaved = o.unsaved[1:]
	}
	return nil
}
