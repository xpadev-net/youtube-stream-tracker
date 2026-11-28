package k8s

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/xpadev-net/youtube-stream-tracker/internal/log"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
)

// scheduleStore is the subset of *store.Store the SchedulePromoter needs.
type scheduleStore interface {
	ListScheduled(ctx context.Context) ([]*model.Monitor, error)
	// TransitionStatus conditionally changes the phase and returns the
	// monitor as written by that same live update (never a cached copy).
	TransitionStatus(ctx context.Context, id string, current, next model.MonitorStatus) (*model.Monitor, bool, error)
	UpdateStatusWithCondition(ctx context.Context, id string, current, next model.MonitorStatus) (bool, error)
}

// podCreator creates the worker Pod for a monitor. *Reconciler satisfies it,
// so the immediate (API) and deferred (promotion) paths share one
// implementation.
type podCreator interface {
	// MarkPromoting flags monitorID as mid-promotion so reconciliation does
	// not treat "initializing without a Pod" as a missing Pod.
	MarkPromoting(monitorID string) (done func())
	CreateMonitorPod(ctx context.Context, monitor *model.Monitor, internalAPIKey, webhookSigningKey, secretsName, internalKey, signingKey string) error
}

// SchedulePromoter promotes reservations (monitors in the "scheduled" phase,
// which have no worker Pod yet) to "initializing" and creates their Pod once
// the scheduled start time is within leadTime.
type SchedulePromoter struct {
	store      scheduleStore
	reconciler podCreator
	leadTime   time.Duration
	now        func() time.Time

	internalAPIKey    string
	webhookSigningKey string
	secretsName       string
	internalKeyName   string
	signingKeyName    string
}

// NewSchedulePromoter creates a SchedulePromoter.
func NewSchedulePromoter(s scheduleStore, r podCreator, leadTime time.Duration, internalAPIKey, webhookSigningKey, secretsName, internalKeyName, signingKeyName string) *SchedulePromoter {
	return &SchedulePromoter{
		store:             s,
		reconciler:        r,
		leadTime:          leadTime,
		now:               time.Now,
		internalAPIKey:    internalAPIKey,
		webhookSigningKey: webhookSigningKey,
		secretsName:       secretsName,
		internalKeyName:   internalKeyName,
		signingKeyName:    signingKeyName,
	}
}

// RunPeriodic runs tick on a ticker until ctx is cancelled.
func (p *SchedulePromoter) RunPeriodic(ctx context.Context, interval time.Duration) {
	log.Info("starting schedule promoter",
		zap.Duration("interval", interval),
		zap.Duration("lead_time", p.leadTime),
	)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Info("schedule promoter stopped")
			return
		case <-ticker.C:
			p.tick(ctx)
		}
	}
}

// tick promotes every reservation whose scheduled start time is within
// leadTime. The scheduled -> initializing transition is conditional, so only
// the caller that wins it creates the Pod; this keeps promotion exactly-once
// even if ticks overlap or another gateway replica races us.
func (p *SchedulePromoter) tick(ctx context.Context) {
	for _, m := range p.dueMonitors(ctx) {
		if ctx.Err() != nil {
			return
		}
		// Bound each attempt so one stalled Kubernetes request cannot block
		// the remaining reservations or later ticks.
		attemptCtx, cancel := context.WithTimeout(ctx, promoteAttemptTimeout)
		p.promote(attemptCtx, m)
		cancel()
	}
}

// promoteAttemptTimeout bounds the Kubernetes calls made for one reservation.
const promoteAttemptTimeout = 30 * time.Second

// revertTimeout bounds the cleanup write that returns a monitor to
// "scheduled". It is deliberately detached from the attempt's context so a
// cancelled or expired context (e.g. during shutdown) cannot prevent it.
const revertTimeout = 10 * time.Second

func (p *SchedulePromoter) dueMonitors(ctx context.Context) []*model.Monitor {
	monitors, err := p.store.ListScheduled(ctx)
	if err != nil {
		log.Error("schedule promoter: failed to list scheduled monitors", zap.Error(err))
		return nil
	}

	deadline := p.now().Add(p.leadTime)
	var due []*model.Monitor
	for _, m := range monitors {
		if m.Config.ScheduledStartTime == nil || m.Config.ScheduledStartTime.After(deadline) {
			continue
		}
		due = append(due, m)
	}
	return due
}

// promote moves one due reservation to initializing and creates its Pod.
func (p *SchedulePromoter) promote(ctx context.Context, m *model.Monitor) {
	// Mark before the phase changes and clear only once Pod creation is over.
	defer p.reconciler.MarkPromoting(m.ID)()

	live, won, err := p.store.TransitionStatus(ctx, m.ID, model.StatusScheduled, model.StatusInitializing)
	if err != nil {
		log.Error("schedule promoter: failed to promote reservation",
			zap.String("monitor_id", m.ID), zap.Error(err))
		return
	}
	if !won {
		return
	}
	m = live

	// The cached copy may predate a PATCH (e.g. the start time was
	// postponed); re-check eligibility against the live spec.
	if m.Config.ScheduledStartTime == nil || m.Config.ScheduledStartTime.After(p.now().Add(p.leadTime)) {
		p.revert(ctx, m.ID)
		return
	}

	if err := p.reconciler.CreateMonitorPod(ctx, m, p.internalAPIKey, p.webhookSigningKey, p.secretsName, p.internalKeyName, p.signingKeyName); err != nil {
		log.Error("schedule promoter: failed to create pod for promoted reservation",
			zap.String("monitor_id", m.ID), zap.Error(err))
		// Return the reservation to "scheduled" so the next tick retries.
		// Otherwise it would sit in "initializing" with no Pod and the
		// reconciler's missing-Pod pass would mark it "error".
		p.revert(ctx, m.ID)
		return
	}
	log.Info("promoted reservation", zap.String("monitor_id", m.ID))
}

// revert returns a just-promoted monitor to "scheduled" so a later tick
// reconsiders it. It uses its own bounded context, detached from ctx's
// cancellation, so shutdown or an expired attempt deadline cannot strand the
// monitor in "initializing" without a Pod.
func (p *SchedulePromoter) revert(ctx context.Context, id string) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revertTimeout)
	defer cancel()
	if _, err := p.store.UpdateStatusWithCondition(rctx, id, model.StatusInitializing, model.StatusScheduled); err != nil {
		log.Error("schedule promoter: failed to revert promotion",
			zap.String("monitor_id", id), zap.Error(err))
	}
}
