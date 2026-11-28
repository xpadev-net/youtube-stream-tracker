package k8s

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"time"

	"go.uber.org/zap"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/xpadev-net/youtube-stream-tracker/internal/k8s/store"
	"github.com/xpadev-net/youtube-stream-tracker/internal/log"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
	"github.com/xpadev-net/youtube-stream-tracker/internal/webhook"
)

// redactURL returns scheme://host/path, stripping query params, fragments, and userinfo.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid-url>"
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	return u.String()
}

// ReconcileResult contains the result of a reconciliation.
type ReconcileResult struct {
	MissingPods  int
	ZombiePods   int
	OrphanedPods int
	// AbandonedReservations counts reservations stopped because their
	// scheduled end time passed without the stream ever going live.
	AbandonedReservations int
	Errors                []string
	StartTime             time.Time
	EndTime               time.Time
	TimedOut              bool
}

// Reconciler handles reconciliation between the StreamMonitor store and K8s state.
type Reconciler struct {
	k8sClient                *Client
	repo                     *store.Store
	webhookSender            *webhook.Sender
	reconciliationWebhookURL string
	timeout                  time.Duration

	// promoting holds monitor IDs whose Pod is being created by the
	// schedule promoter right now (phase already initializing, Pod not yet
	// created). The missing-Pod pass skips them.
	promoting sync.Map

	// missingPodGrace is how long the missing-Pod pass waits before
	// re-confirming a Pod that looks absent. It covers writers the in-process
	// promoting set cannot see (another gateway replica's promoter, or the
	// synchronous create API), which write the phase first and create the Pod
	// right after.
	missingPodGrace time.Duration

	// missingPodMinAge is the minimum time in the current phase before a
	// missing Pod is reported (see defaultMissingPodMinAge).
	missingPodMinAge time.Duration
}

// defaultMissingPodGrace is the default value of Reconciler.missingPodGrace.
const defaultMissingPodGrace = 3 * time.Second

// missingPodMinAge is how long a monitor must have been in its current phase
// (status.phaseTransitionTime) before a missing Pod counts as an error. The
// phase is written before the Pod is created, and Pod creation can be slower
// than missingPodGrace or run on another gateway replica; this age check,
// unlike the in-process promoting set, holds across replicas. It matches
// promoteAttemptTimeout, the longest a promotion may spend creating a Pod.
const defaultMissingPodMinAge = promoteAttemptTimeout

// MarkPromoting records that a Pod is about to be created for monitorID and
// returns a func that clears the mark. Call it BEFORE moving the monitor out
// of "scheduled" and call the returned func after Pod creation finishes, so
// the missing-Pod pass never observes "initializing without a Pod" for a
// promotion in flight (within this process).
func (r *Reconciler) MarkPromoting(monitorID string) (done func()) {
	r.promoting.Store(monitorID, struct{}{})
	return func() { r.promoting.Delete(monitorID) }
}

// NewReconciler creates a new reconciler.
func NewReconciler(k8sClient *Client, repo *store.Store, webhookSender *webhook.Sender, reconciliationWebhookURL string, timeout time.Duration) *Reconciler {
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	// The grace is spent inside the reconcile deadline, so keep it well
	// below it; otherwise a short timeout would expire on every pass before
	// a missing Pod could be confirmed.
	grace := defaultMissingPodGrace
	if max := timeout / 4; grace > max {
		grace = max
	}
	return &Reconciler{
		k8sClient:                k8sClient,
		repo:                     repo,
		webhookSender:            webhookSender,
		reconciliationWebhookURL: reconciliationWebhookURL,
		timeout:                  timeout,
		missingPodGrace:          grace,
		missingPodMinAge:         defaultMissingPodMinAge,
	}
}

// RunPeriodic runs reconciliation on a periodic interval until the context is cancelled.
func (r *Reconciler) RunPeriodic(ctx context.Context, interval time.Duration) {
	log.Info("starting periodic reconciliation", zap.Duration("interval", interval))
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Info("periodic reconciliation stopped")
			return
		case <-ticker.C:
			result, err := r.ReconcileStartup(context.Background())
			if err != nil {
				log.Error("periodic reconciliation failed", zap.Error(err))
				continue
			}
			if result.MissingPods > 0 || result.ZombiePods > 0 || result.OrphanedPods > 0 || result.AbandonedReservations > 0 || len(result.Errors) > 0 {
				log.Info("periodic reconciliation found issues",
					zap.Int("missing_pods", result.MissingPods),
					zap.Int("zombie_pods", result.ZombiePods),
					zap.Int("orphaned_pods", result.OrphanedPods),
					zap.Int("abandoned_reservations", result.AbandonedReservations),
					zap.Int("errors", len(result.Errors)),
				)
			}
		}
	}
}

// ReconcileStartup performs reconciliation at Gateway startup.
// This is idempotent and safe to run multiple times.
func (r *Reconciler) ReconcileStartup(ctx context.Context) (*ReconcileResult, error) {
	result := &ReconcileResult{
		StartTime: time.Now(),
	}

	// Create context with timeout
	reconcileCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	log.Info("starting reconciliation",
		zap.Duration("timeout", r.timeout),
	)

	// Get snapshot of store state (all active monitors)
	activeMonitors, err := r.repo.GetActiveMonitors(reconcileCtx)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Sprintf("get active monitors: %v", err))
		log.Error("failed to get active monitors", zap.Error(err))
		return result, nil // Don't block startup
	}

	// Get snapshot of K8s state (all worker pods)
	pods, err := r.k8sClient.ListWorkerPods(reconcileCtx)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Sprintf("list worker pods: %v", err))
		log.Error("failed to list worker pods", zap.Error(err))
		return result, nil // Don't block startup
	}

	// Reservations (phase "scheduled") are intentionally not part of
	// GetActiveMonitors: they have no Pod yet, so the missing-pod pass below
	// must not look at them.
	scheduledMonitors, err := r.repo.ListScheduled(reconcileCtx)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Sprintf("list scheduled monitors: %v", err))
		log.Error("failed to list scheduled monitors", zap.Error(err))
		scheduledMonitors = nil // keep reconciling the rest
	}

	// Build maps for quick lookup
	storeMonitors := make(map[string]*model.Monitor)
	for _, m := range activeMonitors {
		storeMonitors[m.ID] = m
	}

	podMonitors := make(map[string]bool)
	for _, p := range pods {
		monitorID := GetPodMonitorID(&p)
		if monitorID != "" {
			podMonitors[monitorID] = true
		}
	}

	// Check for context timeout
	select {
	case <-reconcileCtx.Done():
		result.TimedOut = true
		log.Warn("reconciliation timed out")
		return result, nil
	default:
	}

	// Stop reservations whose scheduled end time has passed without the
	// stream ever going live. Monitors handled here are removed from the
	// maps used by the passes below so they are not also flagged as missing,
	// zombie or orphaned.
	abandoned := r.stopAbandonedReservations(reconcileCtx, append(scheduledMonitors, activeMonitors...), r.repo, r.k8sClient, time.Now(), result)
	for id := range abandoned {
		delete(storeMonitors, id)
	}

	// Find missing pods: monitors in the store but no pod. A monitor can
	// legitimately be "initializing" without a Pod for a moment (the phase is
	// written before the Pod is created, possibly by another gateway replica
	// or the create API), so candidates are re-confirmed after a short grace.
	type missingCandidate struct {
		id      string
		monitor *model.Monitor
	}
	var candidates []missingCandidate
	for monitorID, monitor := range storeMonitors {
		if podMonitors[monitorID] {
			continue
		}
		// Too fresh to judge: its Pod may still be on its way. Monitors
		// without a timestamp (written by an older gateway) are judged as
		// before.
		if monitor.PhaseChangedAt != nil && time.Since(*monitor.PhaseChangedAt) < r.missingPodMinAge {
			continue
		}
		// Checked before the live Pod lookup below: a promotion marks
		// the monitor before changing its phase and unmarks only after
		// the Pod exists, so if the mark is gone the live lookup sees it.
		if _, inFlight := r.promoting.Load(monitorID); inFlight {
			continue
		}
		// The Pod list is a snapshot taken before this loop, so confirm
		// against the live API before treating the Pod as missing.
		livePod, err := r.k8sClient.GetWorkerPod(reconcileCtx, monitorID)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("get pod for %s: %v", monitorID, err))
			continue
		}
		if livePod != nil {
			continue
		}
		candidates = append(candidates, missingCandidate{id: monitorID, monitor: monitor})
	}

	if len(candidates) > 0 && r.missingPodGrace > 0 {
		select {
		case <-reconcileCtx.Done():
			result.TimedOut = true
			log.Warn("reconciliation timed out during missing pod grace")
			return result, nil
		case <-time.After(r.missingPodGrace):
		}
	}

	for _, c := range candidates {
		monitorID, monitor := c.id, c.monitor
		if _, inFlight := r.promoting.Load(monitorID); inFlight {
			continue
		}
		if r.missingPodGrace > 0 {
			livePod, err := r.k8sClient.GetWorkerPod(reconcileCtx, monitorID)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("get pod for %s: %v", monitorID, err))
				continue
			}
			if livePod != nil {
				continue
			}
		}

		result.MissingPods++
		log.Warn("missing pod for active monitor",
			zap.String("monitor_id", monitorID),
			zap.String("status", string(monitor.Status)),
		)

		// Update monitor status to error. The write is conditional on the
		// status observed in the snapshot, so a monitor that has moved on
		// (e.g. to monitoring) is left alone.
		updated, err := r.repo.UpdateStatusIfOlderThan(
			reconcileCtx,
			monitorID,
			monitor.Status,
			model.StatusError,
			r.missingPodMinAge,
		)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("update status for %s: %v", monitorID, err))
			continue
		}

		if updated {
			// Send monitor.error webhook
			r.sendErrorWebhook(monitor, "reconciliation_mismatch", "Pod not found during reconciliation")
		}
	}

	// Find zombie pods: pods for monitors that are stopped/deleted/error
	for _, p := range pods {
		monitorID := GetPodMonitorID(&p)
		if monitorID == "" || abandoned[monitorID] {
			continue
		}

		monitor, exists := storeMonitors[monitorID]
		if !exists {
			// The snapshot may be stale (e.g. the schedule promoter created
			// this Pod after the snapshot was taken), so confirm against the
			// live StreamMonitor before treating the Pod as orphaned.
			active, err := r.repo.IsActiveLive(reconcileCtx, monitorID)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("live check for pod %s: %v", monitorID, err))
				continue
			}
			if active {
				continue
			}

			// Orphaned pod: no corresponding monitor in the store
			result.OrphanedPods++
			log.Warn("orphaned pod found",
				zap.String("pod_name", p.Name),
				zap.String("monitor_id", monitorID),
			)

			// Delete the orphaned pod
			if err := r.k8sClient.DeleteWorkerPod(reconcileCtx, monitorID); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("delete orphaned pod %s: %v", monitorID, err))
			}
			continue
		}

		// Check for zombie pods (status is stopped or error, but pod exists)
		if monitor.Status == model.StatusStopped || monitor.Status == model.StatusError || monitor.Status == model.StatusCompleted {
			result.ZombiePods++
			log.Warn("zombie pod found",
				zap.String("pod_name", p.Name),
				zap.String("monitor_id", monitorID),
				zap.String("status", string(monitor.Status)),
			)

			// Delete the zombie pod
			if err := r.k8sClient.DeleteWorkerPod(reconcileCtx, monitorID); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("delete zombie pod %s: %v", monitorID, err))
			}
		}
	}

	result.EndTime = time.Now()

	log.Info("reconciliation completed",
		zap.Int("missing_pods", result.MissingPods),
		zap.Int("zombie_pods", result.ZombiePods),
		zap.Int("orphaned_pods", result.OrphanedPods),
		zap.Int("errors", len(result.Errors)),
		zap.Duration("duration", result.EndTime.Sub(result.StartTime)),
	)

	return result, nil
}

// sendErrorWebhook sends a monitor.error webhook for a monitor whose Pod
// went missing, to both the operator URL and the monitor's registered
// callback URL. Delivery outcome is only logged locally (via zap) — there is
// no audit-log store anymore.
func (r *Reconciler) sendErrorWebhook(monitor *model.Monitor, reason, message string) {
	r.sendReconcileWebhook(monitor, &webhook.Payload{
		EventType: webhook.EventMonitorError,
		MonitorID: monitor.ID,
		StreamURL: monitor.StreamURL,
		Timestamp: time.Now(),
		Data: map[string]interface{}{
			"reason":                reason,
			"reconciliation_action": "mark_as_error_missing_pod",
			"previous_status":       string(monitor.Status),
			"observed_state": map[string]interface{}{
				"pod_exists": false,
				"db_status":  string(monitor.Status),
			},
			"error_details": message,
		},
		Metadata: monitor.Metadata,
	})
}

// sendReconcileWebhook delivers a reconciliation-originated payload to the
// operator webhook URL and the monitor's callback URL, fire-and-forget.
func (r *Reconciler) sendReconcileWebhook(monitor *model.Monitor, payload *webhook.Payload) {
	// Send to operator webhook (fire-and-forget)
	if r.webhookSender != nil && r.reconciliationWebhookURL != "" {
		go func() {
			sendCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			result := r.webhookSender.Send(sendCtx, r.reconciliationWebhookURL, payload)
			if !result.Success {
				log.Warn("failed to send reconciliation webhook to operator URL",
					zap.String("monitor_id", monitor.ID),
					zap.String("error", result.Error),
				)
			}
		}()
	}

	if r.webhookSender == nil || monitor.CallbackURL == "" {
		return
	}

	// Send webhook to the monitor's callback URL
	go func() {
		sendCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		result := r.webhookSender.Send(sendCtx, monitor.CallbackURL, payload)
		if result.Success {
			log.Info("reconciliation webhook delivered",
				zap.String("monitor_id", monitor.ID),
			)
		} else {
			log.Warn("failed to send reconciliation webhook to callback URL",
				zap.String("monitor_id", monitor.ID),
				zap.String("callback_url", redactURL(monitor.CallbackURL)),
				zap.String("error", result.Error),
			)
		}
	}()
}

// statusTransitioner is the part of store.Store used by the
// abandoned-reservation pass (an interface so tests can fake it).
type statusTransitioner interface {
	StopExpiredReservation(ctx context.Context, id string, current model.MonitorStatus, now time.Time, tolerance time.Duration) (bool, error)
}

// podDeleter is the part of Client used by the abandoned-reservation pass.
type podDeleter interface {
	DeleteWorkerPod(ctx context.Context, monitorID string) error
}

// stopAbandonedReservations marks reservations that never went live as
// stopped once scheduled_end_time + r.timeout has passed. NOTE: r.timeout
// (ReconcileTimeout) is deliberately reused as the tolerance here rather than
// adding a second config value; its name does not suggest this purpose.
//
// Only scheduled, initializing and waiting monitors are considered. A
// monitoring monitor is a live stream, which is allowed to overrun its
// scheduled slot and is never stopped here.
//
// The cached phase may be stale (e.g. cached "waiting" while the worker has
// already reported "monitoring"), so the Pod is deleted and the webhook sent
// only after the conditional transition current→stopped succeeds against the
// live object, which also re-checks the live scheduled end time (a PATCH may
// have extended it since the cache snapshot). It returns the IDs of the monitors it stopped.
func (r *Reconciler) stopAbandonedReservations(ctx context.Context, monitors []*model.Monitor, transitioner statusTransitioner, pods podDeleter, now time.Time, result *ReconcileResult) map[string]bool {
	stopped := make(map[string]bool)
	for _, m := range monitors {
		switch m.Status {
		case model.StatusScheduled, model.StatusInitializing, model.StatusWaiting:
		default:
			continue
		}
		end := m.Config.ScheduledEndTime
		if end == nil || !now.After(end.Add(r.timeout)) {
			continue
		}
		// A promotion in flight (Pod being created by the schedule promoter)
		// must finish first; stopping now could be followed by a new worker.
		// Races with a promotion that starts after this check are resolved
		// by the conditional phase transition below: whichever write lands
		// first wins and the other sees a phase mismatch.
		if _, inFlight := r.promoting.Load(m.ID); inFlight {
			continue
		}

		updated, err := transitioner.StopExpiredReservation(ctx, m.ID, m.Status, now, r.timeout)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("stop abandoned reservation %s: %v", m.ID, err))
			continue
		}
		if !updated {
			// Someone else already moved it on (e.g. it went live).
			continue
		}
		stopped[m.ID] = true
		result.AbandonedReservations++
		log.Warn("stopped abandoned reservation",
			zap.String("monitor_id", m.ID),
			zap.String("previous_status", string(m.Status)),
			zap.Time("scheduled_end_time", *end),
		)

		if err := pods.DeleteWorkerPod(ctx, m.ID); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("delete pod for abandoned reservation %s: %v", m.ID, err))
		}

		r.sendReconcileWebhook(m, &webhook.Payload{
			EventType: webhook.EventMonitorError,
			MonitorID: m.ID,
			StreamURL: m.StreamURL,
			Timestamp: now,
			Data: map[string]interface{}{
				"reason":                "reservation_abandoned",
				"reconciliation_action": "stop_abandoned_reservation",
				"previous_status":       string(m.Status),
				"scheduled_end_time":    end.UTC().Format(time.RFC3339),
				"error_details":         "scheduled end time passed without the stream ever going live",
			},
			Metadata: m.Metadata,
		})
	}
	return stopped
}

// CreateMonitorPod creates a pod for a monitor and updates its podName status.
func (r *Reconciler) CreateMonitorPod(ctx context.Context, monitor *model.Monitor, internalAPIKey, webhookSigningKey, secretsName, internalKey, signingKey string) error {
	gatewayBaseURL, err := r.k8sClient.GetGatewayInternalBaseURL(ctx)
	if err != nil {
		return fmt.Errorf("get gateway internal base URL: %w", err)
	}

	params := CreatePodParams{
		MonitorID:             monitor.ID,
		StreamURL:             monitor.StreamURL,
		CallbackURL:           gatewayBaseURL,
		InternalAPIKey:        internalAPIKey,
		WebhookURL:            monitor.CallbackURL,
		WebhookSigningKey:     webhookSigningKey,
		Config:                &monitor.Config,
		Metadata:              monitor.Metadata,
		SecretsName:           secretsName,
		InternalAPIKeyName:    internalKey,
		WebhookSigningKeyName: signingKey,
		OwnerUID:              monitor.UID,
		OwnerName:             monitor.ID,
	}

	pod, err := r.k8sClient.CreateWorkerPod(ctx, params)
	if err != nil {
		if !k8serrors.IsAlreadyExists(err) {
			return fmt.Errorf("create worker pod: %w", err)
		}
		// The Pod name is deterministic, so AlreadyExists means an earlier
		// attempt created it (e.g. its response was lost). Adopt it instead
		// of failing, so a retry can finish the promotion.
		existing, getErr := r.k8sClient.GetWorkerPod(ctx, monitor.ID)
		if getErr != nil {
			return fmt.Errorf("get existing worker pod: %w", getErr)
		}
		if existing == nil {
			return fmt.Errorf("create worker pod: %w", err)
		}
		pod = existing
	}

	// Update podName status
	if err := r.repo.UpdatePodName(ctx, monitor.ID, pod.Name); err != nil {
		log.Error("failed to update podName status",
			zap.String("monitor_id", monitor.ID),
			zap.Error(err),
		)
	}

	return nil
}

// DeleteMonitorPod deletes the pod for a monitor.
func (r *Reconciler) DeleteMonitorPod(ctx context.Context, monitorID string) error {
	return r.k8sClient.DeleteWorkerPod(ctx, monitorID)
}
