// Package store provides the informer-backed replacement for the old
// *db.MonitorRepository (Postgres-backed). A Store reads a StreamMonitor
// custom resource's spec/status directly from Kubernetes (writes) and from
// a local in-process cache kept in sync by a Kubernetes "informer" (reads).
//
// An "informer" (from k8s.io/client-go/tools/cache) is a component that
// performs an initial List of every matching object, then opens a Watch to
// receive further changes, and keeps a local, thread-safe copy of every
// object up to date as changes stream in. Reading from the informer's
// local copy (via its "indexer") is fast — no network round trip to the
// Kubernetes API server — at the cost of results being up to one watch
// event behind the true state, typically well under a second. Writes
// (Create/Update/Delete) always go directly to the API server, never
// through the cache.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"

	"github.com/xpadev-net/youtube-stream-tracker/internal/k8s/apis/streamtracker/v1alpha1"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
)

var (
	ErrMonitorNotFound  = errors.New("monitor not found")
	ErrDuplicateMonitor = errors.New("duplicate monitor for stream URL")
	ErrMonitorNotActive = errors.New("monitor is not in an active state")
	// ErrMaxMonitors means creating another monitor would exceed
	// CreateMonitorParams.MaxActive.
	ErrMaxMonitors = errors.New("maximum number of active monitors reached")
	// ErrMonitorNotPatchable means the monitor is active but already has a
	// worker Pod whose env (WEBHOOK_URL/CONFIG_JSON) was fixed at creation, so
	// a spec change would silently not take effect. Only "scheduled"
	// reservations (no Pod yet) can be patched.
	ErrMonitorNotPatchable = errors.New("monitor already has a running worker and cannot be patched")
	// ErrInvalidSchedule means the live spec would end up with
	// scheduledEndTime not after scheduledStartTime.
	ErrInvalidSchedule = errors.New("scheduled_end_time must be after scheduled_start_time")
)

// LabelStreamURLHash is the label key holding StreamURLHash(spec.streamURL),
// set on every StreamMonitor object at creation time so that the informer
// can index and look up monitors by their stream URL without scanning every
// object (mirrors the role the old Postgres unique index played).
const LabelStreamURLHash = "streamtracker.xpadev.net/stream-url-hash"

// indexStreamURLHash and indexPhase are the names of the two indexes
// registered on the informer (see NewStore).
const (
	indexStreamURLHash = "streamURLHash"
	indexPhase         = "phase"
)

// Store is the informer-backed replacement for the old
// *db.MonitorRepository. All reads other than Delete's implicit read go
// through the informer's local cache; all writes go directly to the
// Kubernetes API server via the dynamic client.
type Store struct {
	dyn       dynamic.Interface
	namespace string
	informer  cache.SharedIndexInformer
	// createMu serializes Create's limit/duplicate check + write + cache
	// catch-up so concurrent POSTs in this process cannot both pass the
	// check against the same (stale) cache snapshot. It does not protect
	// against multiple gateway replicas; see docs.
	createMu sync.Mutex
	// pending holds monitors Create has written (id -> stream identity) but
	// the cache has not yet shown with a phase. Guarded by createMu. They
	// still count toward MaxActive and duplicate checks, so a delayed or
	// timed-out cache catch-up cannot let the next Create slip through.
	pending map[string]pendingCreate
}

type pendingCreate struct {
	identity string
	at       time.Time
}

// pendingTTL drops pending entries the cache never showed (e.g. deleted
// before the watch delivered them) so they cannot block creates forever.
const pendingTTL = time.Minute

// NewStore creates a Store backed by dyn for StreamMonitor objects in the
// given namespace. The returned Store is not usable for reads until Run has
// been started in a goroutine and WaitForCacheSync has returned true.
func NewStore(dyn dynamic.Interface, namespace string) *Store {
	resource := dyn.Resource(v1alpha1.GVR).Namespace(namespace)

	lw := &cache.ListWatch{
		ListFunc: func(options metav1.ListOptions) (runtime.Object, error) {
			return resource.List(context.Background(), options)
		},
		WatchFunc: func(options metav1.ListOptions) (watch.Interface, error) {
			return resource.Watch(context.Background(), options)
		},
	}

	informer := cache.NewSharedIndexInformer(lw, &unstructured.Unstructured{}, 0, cache.Indexers{
		indexStreamURLHash: streamURLHashIndexFunc,
		indexPhase:         phaseIndexFunc,
	})

	return &Store{
		dyn:       dyn,
		namespace: namespace,
		informer:  informer,
	}
}

func streamURLHashIndexFunc(obj interface{}) ([]string, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, nil
	}
	hash := u.GetLabels()[LabelStreamURLHash]
	if hash == "" {
		return nil, nil
	}
	return []string{hash}, nil
}

func phaseIndexFunc(obj interface{}) ([]string, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, nil
	}
	phase, found, err := unstructured.NestedString(u.Object, "status", "phase")
	if err != nil || !found || phase == "" {
		return nil, nil
	}
	return []string{phase}, nil
}

// Run starts the informer's list-then-watch loop; blocks until ctx is done.
// Must be started (in a goroutine) before the Store is used for reads.
func (s *Store) Run(ctx context.Context) {
	s.informer.Run(ctx.Done())
}

// WaitForCacheSync blocks until the informer's initial List has completed,
// or ctx is cancelled (returns false in that case).
func (s *Store) WaitForCacheSync(ctx context.Context) bool {
	return cache.WaitForCacheSync(ctx.Done(), s.informer.HasSynced)
}

// StreamURLHash returns a short, stable, non-reversible identifier for a
// stream URL, used as a label value (Kubernetes label values cannot contain
// arbitrary characters like a raw URL can) to index monitors by stream URL.
func StreamURLHash(streamURL string) string {
	sum := sha256.Sum256([]byte(streamURL))
	return hex.EncodeToString(sum[:])[:16]
}

// streamIdentity returns a key that is equal for every spelling of the same
// YouTube watch URL (scheme, www/m/non-www host, extra query parameters), so
// that monitors stored before the gateway normalized stream URLs still
// count as duplicates. Anything that is not a YouTube watch URL is compared
// verbatim.
func streamIdentity(streamURL string) string {
	u, err := url.Parse(streamURL)
	if err != nil {
		return streamURL
	}
	switch strings.ToLower(u.Hostname()) {
	case "youtube.com", "www.youtube.com", "m.youtube.com":
		if u.Path == "/watch" {
			if v := u.Query().Get("v"); v != "" {
				return "youtube:" + v
			}
		}
	}
	return streamURL
}

// cacheCatchUpTimeout bounds how long Create waits for its own write to show
// up in the informer cache.
const cacheCatchUpTimeout = 5 * time.Second

// CreateMonitorParams contains parameters for creating a monitor.
type CreateMonitorParams struct {
	ID           string
	StreamURL    string
	CallbackURL  string
	Config       model.MonitorConfig
	Metadata     json.RawMessage
	InitialPhase model.MonitorStatus
	// MaxActive, if > 0, is the maximum number of active monitors
	// (including scheduled reservations); Create returns ErrMaxMonitors
	// instead of exceeding it.
	MaxActive int
}

// Create creates a new StreamMonitor object for the given parameters,
// rejecting the request with ErrDuplicateMonitor if an active monitor for
// the same stream URL already exists (per the informer's — possibly
// slightly stale — view of the world).
func (s *Store) Create(ctx context.Context, p CreateMonitorParams) (*model.Monitor, error) {
	hash := StreamURLHash(p.StreamURL)

	// Serialize check-then-create within this process, and do not release
	// the lock until the cache has observed the new object (see below), so
	// the next Create's check sees it.
	s.createMu.Lock()
	defer s.createMu.Unlock()

	// One cache snapshot (not per-phase lookups, which could miss a monitor
	// moving between phases mid-check), merged with not-yet-visible creations.
	active := s.activeIdentitiesLocked()
	if p.MaxActive > 0 && len(active) >= p.MaxActive {
		return nil, ErrMaxMonitors
	}
	// Compare by identity rather than hash: monitors created before URL
	// normalization may be stored with a different scheme/host or extra query
	// parameters.
	wantIdentity := streamIdentity(p.StreamURL)
	for _, ident := range active {
		if ident == wantIdentity {
			return nil, ErrDuplicateMonitor
		}
	}

	sm := &v1alpha1.StreamMonitor{
		TypeMeta: metav1.TypeMeta{
			APIVersion: v1alpha1.SchemeGroupVersion.String(),
			Kind:       v1alpha1.Kind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      p.ID,
			Namespace: s.namespace,
			Labels: map[string]string{
				LabelStreamURLHash: hash,
			},
		},
		Spec: StreamMonitorSpecFromConfig(p.StreamURL, p.CallbackURL, p.Config),
	}
	if len(p.Metadata) > 0 {
		sm.Spec.Metadata = &runtime.RawExtension{Raw: p.Metadata}
	}

	obj, err := toUnstructured(sm)
	if err != nil {
		return nil, fmt.Errorf("convert to unstructured: %w", err)
	}

	created, err := s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).Create(ctx, obj, metav1.CreateOptions{})
	if err != nil {
		if k8serrors.IsAlreadyExists(err) {
			return nil, ErrDuplicateMonitor
		}
		return nil, fmt.Errorf("create StreamMonitor: %w", err)
	}

	// The status subresource means the API server always creates new
	// objects with an empty status, silently discarding any status fields
	// present in the Create payload above — status can only be set
	// afterward, through the status subresource. This second call is
	// required, not optional.
	if err := setPhase(created.Object, p.InitialPhase, time.Now()); err != nil {
		return nil, fmt.Errorf("set initial phase: %w", err)
	}
	updated, err := s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).UpdateStatus(ctx, created, metav1.UpdateOptions{})
	if err != nil {
		// Roll back the orphaned object: with an empty status.phase it is
		// invisible to the phase index, so it would never show up in
		// GetActiveMonitors/CountActiveMonitors, and the duplicate check
		// above (which requires an active phase) would not block a retry
		// for the same stream URL either — nothing else would ever clean
		// this object up otherwise.
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if delErr := s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).Delete(delCtx, p.ID, metav1.DeleteOptions{}); delErr != nil && !k8serrors.IsNotFound(delErr) {
			return nil, fmt.Errorf("set initial status: %w (rollback delete failed: %v)", err, delErr)
		}
		return nil, fmt.Errorf("set initial status: %w", err)
	}

	// Wait until the informer cache reflects the new object (with its
	// phase) before releasing createMu, so a following Create cannot miss it.
	if s.pending == nil {
		s.pending = map[string]pendingCreate{}
	}
	s.pending[p.ID] = pendingCreate{identity: streamIdentity(p.StreamURL), at: time.Now()}
	s.waitForCache(ctx, p.ID)

	result, err := fromUnstructured(updated)
	if err != nil {
		return nil, fmt.Errorf("convert from unstructured: %w", err)
	}
	return toMonitor(result), nil
}

// activeIdentitiesLocked returns id -> stream identity for every active
// monitor in one cache snapshot plus pending creations the cache has not
// shown yet, dropping pending entries the cache now reflects. Callers hold
// createMu.
func (s *Store) activeIdentitiesLocked() map[string]string {
	out := map[string]string{}
	seen := map[string]bool{}
	for _, obj := range s.informer.GetIndexer().List() {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		phase, _, _ := unstructured.NestedString(u.Object, "status", "phase")
		if phase == "" {
			continue
		}
		seen[u.GetName()] = true
		if model.MonitorStatus(phase).IsActive() {
			su, _, _ := unstructured.NestedString(u.Object, "spec", "streamURL")
			out[u.GetName()] = streamIdentity(su)
		}
	}
	for id, pc := range s.pending {
		if seen[id] || time.Since(pc.at) > pendingTTL {
			delete(s.pending, id)
			continue
		}
		out[id] = pc.identity
	}
	return out
}

// waitForCache (called with createMu held) blocks (bounded) until the cache holds id with a non-empty
// phase. Timing out is not an error: the object exists, we merely could not
// confirm the cache caught up.
func (s *Store) waitForCache(ctx context.Context, id string) {
	deadline := time.NewTimer(cacheCatchUpTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		if obj, ok, _ := s.informer.GetIndexer().GetByKey(s.namespace + "/" + id); ok {
			if u, isU := obj.(*unstructured.Unstructured); isU {
				if ph, _, _ := unstructured.NestedString(u.Object, "status", "phase"); ph != "" {
					delete(s.pending, id) // caller holds createMu
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-tick.C:
		}
	}
}

// StreamMonitorSpecFromConfig builds a StreamMonitorSpec from the given
// stream/callback URLs and monitor config. Exported for use by callers that
// need to build a spec directly (e.g. plan 2's scheduled-reservation path).
func StreamMonitorSpecFromConfig(streamURL, callbackURL string, cfg model.MonitorConfig) v1alpha1.StreamMonitorSpec {
	spec := v1alpha1.StreamMonitorSpec{
		StreamURL:              streamURL,
		CallbackURL:            callbackURL,
		CheckIntervalSec:       cfg.CheckIntervalSec,
		BlackoutThresholdSec:   cfg.BlackoutThresholdSec,
		SilenceThresholdSec:    cfg.SilenceThresholdSec,
		SilenceDBThreshold:     cfg.SilenceDBThreshold,
		StartDelayToleranceSec: cfg.StartDelayToleranceSec,
	}
	spec.ScheduledStartTime = metav1TimePtr(cfg.ScheduledStartTime)
	spec.ScheduledEndTime = metav1TimePtr(cfg.ScheduledEndTime)
	return spec
}

// getFromCache reads a single StreamMonitor from the informer's local cache
// by ID (object name), returning ErrMonitorNotFound if absent.
func (s *Store) getFromCache(id string) (*v1alpha1.StreamMonitor, error) {
	key := s.namespace + "/" + id
	obj, exists, err := s.informer.GetIndexer().GetByKey(key)
	if err != nil {
		return nil, fmt.Errorf("get from cache: %w", err)
	}
	if !exists {
		return nil, ErrMonitorNotFound
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, fmt.Errorf("unexpected cache object type %T", obj)
	}
	return fromUnstructured(u)
}

// getLive reads a single StreamMonitor directly from the Kubernetes API
// server (not the cache), returning ErrMonitorNotFound if absent. Used by
// writes that need a fresh resourceVersion.
func (s *Store) getLive(ctx context.Context, id string) (*unstructured.Unstructured, error) {
	u, err := s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).Get(ctx, id, metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, ErrMonitorNotFound
		}
		return nil, fmt.Errorf("get StreamMonitor: %w", err)
	}
	return u, nil
}

// GetByID retrieves a monitor by ID from the informer's local cache.
func (s *Store) GetByID(ctx context.Context, id string) (*model.Monitor, error) {
	sm, err := s.getFromCache(id)
	if err != nil {
		return nil, err
	}
	return toMonitor(sm), nil
}

// GetWithStats retrieves a monitor with its statistics from the informer's
// local cache.
func (s *Store) GetWithStats(ctx context.Context, id string) (*model.MonitorWithStats, error) {
	sm, err := s.getFromCache(id)
	if err != nil {
		return nil, err
	}
	return &model.MonitorWithStats{
		Monitor: *toMonitor(sm),
		Stats:   toStats(sm),
	}, nil
}

// ListParams contains parameters for listing monitors.
type ListParams struct {
	Status *model.MonitorStatus
	Limit  int
	Offset int
}

// List retrieves monitors with optional filtering from the informer's
// local cache, newest first (matching the old Postgres query's
// ORDER BY created_at DESC).
func (s *Store) List(ctx context.Context, p ListParams) ([]*model.Monitor, int, error) {
	if p.Limit <= 0 {
		p.Limit = 50
	}
	if p.Limit > 100 {
		p.Limit = 100
	}

	var objs []interface{}
	if p.Status != nil {
		matched, err := s.informer.GetIndexer().ByIndex(indexPhase, string(*p.Status))
		if err != nil {
			return nil, 0, fmt.Errorf("list by phase: %w", err)
		}
		objs = matched
	} else {
		objs = s.informer.GetIndexer().List()
	}

	monitors := make([]*model.Monitor, 0, len(objs))
	for _, obj := range objs {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		sm, err := fromUnstructured(u)
		if err != nil {
			continue
		}
		monitors = append(monitors, toMonitor(sm))
	}

	sort.Slice(monitors, func(i, j int) bool {
		return monitors[i].CreatedAt.After(monitors[j].CreatedAt)
	})

	total := len(monitors)

	start := p.Offset
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	end := start + p.Limit
	if end > total {
		end = total
	}

	return monitors[start:end], total, nil
}

// setPhase sets status.phase on obj and, when the phase actually changes,
// stamps status.phaseTransitionTime with now. Writing the same phase again
// leaves the timestamp alone so it always means "when the monitor entered
// this phase". Monitors written by an older gateway have no timestamp until
// their next phase change; readers treat a missing value as "unknown".
func setPhase(obj map[string]interface{}, next model.MonitorStatus, now time.Time) error {
	prev, _, _ := unstructured.NestedString(obj, "status", "phase")
	if err := unstructured.SetNestedField(obj, string(next), "status", "phase"); err != nil {
		return fmt.Errorf("set phase: %w", err)
	}
	if prev == string(next) {
		return nil
	}
	ts := now.UTC().Format(time.RFC3339)
	if err := unstructured.SetNestedField(obj, ts, "status", "phaseTransitionTime"); err != nil {
		return fmt.Errorf("set phaseTransitionTime: %w", err)
	}
	return nil
}

// ErrPhaseRejected is returned by ReportPhase when a worker-reported phase
// would move the monitor out of a terminal phase or backwards.
var ErrPhaseRejected = errors.New("phase report rejected")

// phaseRank orders the non-terminal phases a worker moves through.
func phaseRank(p model.MonitorStatus) int {
	switch p {
	case model.StatusScheduled:
		return 0
	case model.StatusInitializing:
		return 1
	case model.StatusWaiting:
		return 2
	case model.StatusMonitoring:
		return 3
	}
	return -1
}

func isTerminalPhase(p model.MonitorStatus) bool {
	return p == model.StatusCompleted || p == model.StatusStopped || p == model.StatusError
}

// PhaseReportAllowed reports whether a worker may report next while the
// monitor is in current. Terminal phases are final (re-reporting the same
// terminal phase is an idempotent no-op), a worker never reports "scheduled",
// and the non-terminal phases only move forward.
func PhaseReportAllowed(current, next model.MonitorStatus) bool {
	if current == next {
		return true
	}
	if isTerminalPhase(current) {
		return false
	}
	if next == model.StatusScheduled {
		return false
	}
	if isTerminalPhase(next) {
		return true
	}
	return phaseRank(next) > phaseRank(current)
}

// ReportPhase applies a phase reported by a worker. Unlike UpdateStatus it is
// conditional on the live phase (see PhaseReportAllowed), evaluated on the
// same object version as the write, so a worker report can never overwrite a
// "stopped" written by the gateway or regress the phase. It returns the live
// phase that blocked the write together with ErrPhaseRejected when rejected.
func (s *Store) ReportPhase(ctx context.Context, id string, next model.MonitorStatus) (model.MonitorStatus, error) {
	var blocking model.MonitorStatus
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live, err := s.getLive(ctx, id)
		if err != nil {
			return err
		}
		phase, _, err := unstructured.NestedString(live.Object, "status", "phase")
		if err != nil {
			return fmt.Errorf("read current phase: %w", err)
		}
		cur := model.MonitorStatus(phase)
		if !PhaseReportAllowed(cur, next) {
			blocking = cur
			return ErrPhaseRejected
		}
		if cur == next {
			return nil
		}
		if err := setPhase(live.Object, next, time.Now()); err != nil {
			return err
		}
		_, err = s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).UpdateStatus(ctx, live, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		if errors.Is(err, ErrPhaseRejected) {
			return blocking, ErrPhaseRejected
		}
		if errors.Is(err, ErrMonitorNotFound) || k8serrors.IsNotFound(err) {
			return "", ErrMonitorNotFound
		}
		return "", fmt.Errorf("report phase: %w", err)
	}
	return next, nil
}

// StatsReport carries the status fields a worker report may set. Nil/empty
// fields are left unchanged on the live object.
type StatsReport struct {
	StreamStatus   model.StreamStatus
	VideoHealth    model.HealthStatus
	AudioHealth    model.HealthStatus
	TotalSegments  *int
	BlackoutEvents *int
	SilenceEvents  *int
	// LastCheckAt, if non-nil, is written to status.lastCheckAt.
	LastCheckAt *time.Time
}

// ReportStatus applies a worker status report in one live read and one
// conditional write: the phase check (see PhaseReportAllowed) and the
// overwrite of only the provided stats fields happen against the same object
// version, so counters can neither be rolled back from a stale cache nor
// diverge from the phase write. On rejection nothing is written.
func (s *Store) ReportStatus(ctx context.Context, id string, next model.MonitorStatus, r StatsReport) (model.MonitorStatus, error) {
	var blocking model.MonitorStatus
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live, err := s.getLive(ctx, id)
		if err != nil {
			return err
		}
		phase, _, err := unstructured.NestedString(live.Object, "status", "phase")
		if err != nil {
			return fmt.Errorf("read current phase: %w", err)
		}
		cur := model.MonitorStatus(phase)
		if !PhaseReportAllowed(cur, next) {
			blocking = cur
			return ErrPhaseRejected
		}
		if cur != next {
			if err := setPhase(live.Object, next, time.Now()); err != nil {
				return err
			}
		}
		if err := applyStatsReport(live.Object, r); err != nil {
			return err
		}
		_, err = s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).UpdateStatus(ctx, live, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		if errors.Is(err, ErrPhaseRejected) {
			return blocking, ErrPhaseRejected
		}
		if errors.Is(err, ErrMonitorNotFound) || k8serrors.IsNotFound(err) {
			return "", ErrMonitorNotFound
		}
		return "", fmt.Errorf("report status: %w", err)
	}
	return next, nil
}

func applyStatsReport(obj map[string]interface{}, r StatsReport) error {
	set := func(v interface{}, field string) error {
		if err := unstructured.SetNestedField(obj, v, "status", field); err != nil {
			return fmt.Errorf("set %s: %w", field, err)
		}
		return nil
	}
	if r.TotalSegments != nil {
		if err := set(int64(*r.TotalSegments), "totalSegments"); err != nil {
			return err
		}
	}
	if r.BlackoutEvents != nil {
		if err := set(int64(*r.BlackoutEvents), "blackoutEvents"); err != nil {
			return err
		}
	}
	if r.SilenceEvents != nil {
		if err := set(int64(*r.SilenceEvents), "silenceEvents"); err != nil {
			return err
		}
	}
	if r.VideoHealth != "" {
		if err := set(string(r.VideoHealth), "videoHealth"); err != nil {
			return err
		}
	}
	if r.AudioHealth != "" {
		if err := set(string(r.AudioHealth), "audioHealth"); err != nil {
			return err
		}
	}
	if r.StreamStatus != "" {
		if err := set(string(r.StreamStatus), "streamStatus"); err != nil {
			return err
		}
	}
	if r.LastCheckAt != nil {
		if err := set(r.LastCheckAt.UTC().Format(time.RFC3339), "lastCheckAt"); err != nil {
			return err
		}
	}
	return nil
}

// UpdateStatus unconditionally sets status.phase for the given monitor.
// The live object is re-read on every attempt so that a concurrent writer
// (the worker's status callback, the reconciler, the pod watcher can all
// touch the same object) only causes a retry with a fresh resourceVersion,
// not an HTTP 409 Conflict surfacing to the caller — unlike
// UpdateStatusWithCondition, a 409 here is not a "someone else already
// handled it" signal, since this method has no condition to have raced on.
func (s *Store) UpdateStatus(ctx context.Context, id string, status model.MonitorStatus) error {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live, err := s.getLive(ctx, id)
		if err != nil {
			return err
		}
		if err := setPhase(live.Object, status, time.Now()); err != nil {
			return err
		}
		_, err = s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).UpdateStatus(ctx, live, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		if errors.Is(err, ErrMonitorNotFound) || k8serrors.IsNotFound(err) {
			return ErrMonitorNotFound
		}
		return fmt.Errorf("update status: %w", err)
	}
	return nil
}

// UpdateStatusWithCondition updates status.phase to next only if the
// object's current status.phase equals current, using a fresh live read
// (not the cache) so the comparison and the resourceVersion used for the
// write are consistent. Returns (false, nil) — not an error — both when the
// live phase didn't match current, and when the write itself lost a
// concurrent-update race (HTTP 409 Conflict): in both cases, something else
// already handled this transition and the caller should simply skip it,
// matching the semantics the old `UPDATE ... WHERE status = $x` SQL gave
// internal/k8s/reconcile.go and internal/k8s/watcher.go.
func (s *Store) UpdateStatusWithCondition(ctx context.Context, id string, current, next model.MonitorStatus) (bool, error) {
	_, ok, err := s.TransitionStatus(ctx, id, current, next)
	return ok, err
}

// TransitionStatus is UpdateStatusWithCondition, but on success it also
// returns the monitor as written by that same live update. Callers that act
// on the monitor's spec right after winning the transition (e.g. creating a
// Pod when promoting a reservation) must use this instead of a cached copy:
// the object's resourceVersion was checked by the write, so the returned
// spec cannot be stale. Returns (nil, false, nil) when the transition did
// not happen.
func (s *Store) TransitionStatus(ctx context.Context, id string, current, next model.MonitorStatus) (*model.Monitor, bool, error) {
	return s.transitionStatus(ctx, id, current, next, 0)
}

// UpdateStatusIfOlderThan is UpdateStatusWithCondition with an extra
// condition on the live object: status.phaseTransitionTime must be at least
// minAge old. A monitor without the timestamp (written by an older gateway)
// passes. Because the age is read from the same object version that is
// written, a phase re-entered since the caller's snapshot (e.g. a promotion
// retried after a revert) is never matched by a stale candidate.
func (s *Store) UpdateStatusIfOlderThan(ctx context.Context, id string, current, next model.MonitorStatus, minAge time.Duration) (bool, error) {
	_, ok, err := s.transitionStatus(ctx, id, current, next, minAge)
	return ok, err
}

func (s *Store) transitionStatus(ctx context.Context, id string, current, next model.MonitorStatus, minAge time.Duration) (*model.Monitor, bool, error) {
	live, err := s.getLive(ctx, id)
	if err != nil {
		if errors.Is(err, ErrMonitorNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}

	phase, found, err := unstructured.NestedString(live.Object, "status", "phase")
	if err != nil {
		return nil, false, fmt.Errorf("read current phase: %w", err)
	}
	if !found || model.MonitorStatus(phase) != current {
		return nil, false, nil
	}

	if minAge > 0 {
		if ts, found, _ := unstructured.NestedString(live.Object, "status", "phaseTransitionTime"); found {
			if t, perr := time.Parse(time.RFC3339, ts); perr == nil && time.Since(t) < minAge {
				return nil, false, nil
			}
		}
	}

	if err := setPhase(live.Object, next, time.Now()); err != nil {
		return nil, false, err
	}

	updated, err := s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).UpdateStatus(ctx, live, metav1.UpdateOptions{})
	if err != nil {
		if k8serrors.IsConflict(err) || k8serrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("update status: %w", err)
	}

	sm, err := fromUnstructured(updated)
	if err != nil {
		return nil, false, fmt.Errorf("convert from unstructured: %w", err)
	}
	return toMonitor(sm), true, nil
}

// IsActiveLive reports, from a fresh live read (not the informer cache),
// whether a StreamMonitor with the given id exists and is in an active
// phase. Callers use it to re-check a stale snapshot before a destructive
// action such as deleting a Pod that appears to have no owning monitor.
func (s *Store) IsActiveLive(ctx context.Context, id string) (bool, error) {
	live, err := s.getLive(ctx, id)
	if err != nil {
		if errors.Is(err, ErrMonitorNotFound) {
			return false, nil
		}
		return false, err
	}
	phase, _, err := unstructured.NestedString(live.Object, "status", "phase")
	if err != nil {
		return false, fmt.Errorf("read current phase: %w", err)
	}
	return model.MonitorStatus(phase).IsActive(), nil
}

// StopExpiredReservation moves a monitor from current to stopped only if,
// on the live object, both the phase still equals current AND
// spec.scheduledEndTime + tolerance is before now. The deadline is re-checked
// on the same live object (and resourceVersion) used for the write, so a
// concurrent PATCH that extended the deadline is never overridden by a
// reconcile pass working from a stale cached deadline. Returns (false, nil)
// when the conditions don't hold or the write lost a conflict race.
func (s *Store) StopExpiredReservation(ctx context.Context, id string, current model.MonitorStatus, now time.Time, tolerance time.Duration) (bool, error) {
	live, err := s.getLive(ctx, id)
	if err != nil {
		if errors.Is(err, ErrMonitorNotFound) {
			return false, nil
		}
		return false, err
	}

	phase, found, err := unstructured.NestedString(live.Object, "status", "phase")
	if err != nil {
		return false, fmt.Errorf("read current phase: %w", err)
	}
	if !found || model.MonitorStatus(phase) != current {
		return false, nil
	}

	endStr, found, err := unstructured.NestedString(live.Object, "spec", "scheduledEndTime")
	if err != nil {
		return false, fmt.Errorf("read scheduledEndTime: %w", err)
	}
	if !found {
		return false, nil
	}
	end, err := time.Parse(time.RFC3339, endStr)
	if err != nil {
		return false, fmt.Errorf("parse scheduledEndTime: %w", err)
	}
	if !now.After(end.Add(tolerance)) {
		return false, nil
	}

	// A worker that has already observed the stream live is evidence the
	// reservation was not abandoned, even if its "monitoring" claim never
	// reached us (e.g. every retry failed).
	if ss, _, _ := unstructured.NestedString(live.Object, "status", "streamStatus"); model.StreamStatus(ss) == model.StreamStatusLive {
		return false, nil
	}

	if err := setPhase(live.Object, model.StatusStopped, now); err != nil {
		return false, err
	}
	if _, err := s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).UpdateStatus(ctx, live, metav1.UpdateOptions{}); err != nil {
		if k8serrors.IsConflict(err) || k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("update status: %w", err)
	}
	return true, nil
}

// UpdatePodName sets status.podName for the given monitor, retrying on a
// conflicting concurrent write (see UpdateStatus's comment).
func (s *Store) UpdatePodName(ctx context.Context, id string, podName string) error {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live, err := s.getLive(ctx, id)
		if err != nil {
			return err
		}
		if err := unstructured.SetNestedField(live.Object, podName, "status", "podName"); err != nil {
			return fmt.Errorf("set pod name: %w", err)
		}
		_, err = s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).UpdateStatus(ctx, live, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		if errors.Is(err, ErrMonitorNotFound) || k8serrors.IsNotFound(err) {
			return ErrMonitorNotFound
		}
		return fmt.Errorf("update pod name: %w", err)
	}
	return nil
}

// UpdateStats sets the status fields tracked by model.MonitorStats for
// stats.MonitorID, retrying on a conflicting concurrent write (see
// UpdateStatus's comment). The three enum-typed fields (videoHealth,
// audioHealth, streamStatus) are only written when non-empty: a caller
// (e.g. the internal status-update handler on a partial request body) may
// pass a MonitorStats with some of these left as the zero value to mean
// "leave unchanged," and the CRD schema rejects an empty string for these
// enum fields outright — writing "" would fail the whole update.
func (s *Store) UpdateStats(ctx context.Context, stats *model.MonitorStats) error {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live, err := s.getLive(ctx, stats.MonitorID)
		if err != nil {
			return err
		}

		if err := unstructured.SetNestedField(live.Object, int64(stats.TotalSegments), "status", "totalSegments"); err != nil {
			return fmt.Errorf("set totalSegments: %w", err)
		}
		if err := unstructured.SetNestedField(live.Object, int64(stats.BlackoutEvents), "status", "blackoutEvents"); err != nil {
			return fmt.Errorf("set blackoutEvents: %w", err)
		}
		if err := unstructured.SetNestedField(live.Object, int64(stats.SilenceEvents), "status", "silenceEvents"); err != nil {
			return fmt.Errorf("set silenceEvents: %w", err)
		}
		if stats.VideoHealth != "" {
			if err := unstructured.SetNestedField(live.Object, string(stats.VideoHealth), "status", "videoHealth"); err != nil {
				return fmt.Errorf("set videoHealth: %w", err)
			}
		}
		if stats.AudioHealth != "" {
			if err := unstructured.SetNestedField(live.Object, string(stats.AudioHealth), "status", "audioHealth"); err != nil {
				return fmt.Errorf("set audioHealth: %w", err)
			}
		}
		if stats.StreamStatus != "" {
			if err := unstructured.SetNestedField(live.Object, string(stats.StreamStatus), "status", "streamStatus"); err != nil {
				return fmt.Errorf("set streamStatus: %w", err)
			}
		}
		if stats.LastCheckAt != nil {
			ts := metav1.NewTime(*stats.LastCheckAt)
			b, err := json.Marshal(ts)
			if err != nil {
				return fmt.Errorf("marshal lastCheckAt: %w", err)
			}
			var raw string
			if err := json.Unmarshal(b, &raw); err != nil {
				return fmt.Errorf("unmarshal lastCheckAt: %w", err)
			}
			if err := unstructured.SetNestedField(live.Object, raw, "status", "lastCheckAt"); err != nil {
				return fmt.Errorf("set lastCheckAt: %w", err)
			}
		}

		_, err = s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).UpdateStatus(ctx, live, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		if errors.Is(err, ErrMonitorNotFound) || k8serrors.IsNotFound(err) {
			return ErrMonitorNotFound
		}
		return fmt.Errorf("update stats: %w", err)
	}
	return nil
}

// Delete removes the StreamMonitor object with the given ID. This is a
// write and always goes live, never through the cache.
func (s *Store) Delete(ctx context.Context, id string) error {
	err := s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).Delete(ctx, id, metav1.DeleteOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return ErrMonitorNotFound
		}
		return fmt.Errorf("delete StreamMonitor: %w", err)
	}
	return nil
}

// terminalPhases are the phases a monitor never leaves.
var terminalPhases = []model.MonitorStatus{model.StatusCompleted, model.StatusStopped, model.StatusError}

// ListTerminalOlderThan returns monitors in a terminal phase whose
// status.phaseTransitionTime is before cutoff, from the informer cache.
// Monitors without a phaseTransitionTime (written by an older gateway) are
// never returned until StampMissingTerminalTransitionTimes gives them one.
func (s *Store) ListTerminalOlderThan(ctx context.Context, cutoff time.Time) ([]*model.Monitor, error) {
	var monitors []*model.Monitor
	for _, phase := range terminalPhases {
		objs, err := s.informer.GetIndexer().ByIndex(indexPhase, string(phase))
		if err != nil {
			return nil, fmt.Errorf("list by phase %s: %w", phase, err)
		}
		for _, obj := range objs {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			sm, err := fromUnstructured(u)
			if err != nil {
				continue
			}
			m := toMonitor(sm)
			if m.PhaseChangedAt == nil || !m.PhaseChangedAt.Before(cutoff) {
				continue
			}
			monitors = append(monitors, m)
		}
	}
	sort.Slice(monitors, func(i, j int) bool {
		return monitors[i].PhaseChangedAt.Before(*monitors[j].PhaseChangedAt)
	})
	return monitors, nil
}

// StampMissingTerminalTransitionTimes sets status.phaseTransitionTime to now
// on terminal monitors that lack it (written by an older gateway), so the
// retention period starts counting from first sighting instead of the
// monitor never being collected. The live object is re-read and the update
// carries its resourceVersion, so a concurrent change is never overwritten.
// It returns the number of monitors stamped.
func (s *Store) StampMissingTerminalTransitionTimes(ctx context.Context, now time.Time) (int, error) {
	var ids []string
	for _, phase := range terminalPhases {
		objs, err := s.informer.GetIndexer().ByIndex(indexPhase, string(phase))
		if err != nil {
			return 0, fmt.Errorf("list by phase %s: %w", phase, err)
		}
		for _, obj := range objs {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			if _, found, _ := unstructured.NestedString(u.Object, "status", "phaseTransitionTime"); !found {
				ids = append(ids, u.GetName())
			}
		}
	}
	stamped := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		n, err := s.stampOne(ctx, id, now)
		if err != nil {
			return stamped, err
		}
		stamped += n
	}
	return stamped, nil
}

// stampTimeout bounds the Kubernetes calls made to stamp one monitor.
const stampTimeout = 30 * time.Second

func (s *Store) stampOne(parent context.Context, id string, now time.Time) (int, error) {
	ctx, cancel := context.WithTimeout(parent, stampTimeout)
	defer cancel()
	live, err := s.getLive(ctx, id)
	if err != nil {
		if errors.Is(err, ErrMonitorNotFound) {
			return 0, nil
		}
		return 0, err
	}
	phase, _, _ := unstructured.NestedString(live.Object, "status", "phase")
	if !isTerminalPhase(model.MonitorStatus(phase)) {
		return 0, nil
	}
	if _, found, _ := unstructured.NestedString(live.Object, "status", "phaseTransitionTime"); found {
		return 0, nil
	}
	ts := now.UTC().Format(time.RFC3339)
	if err := unstructured.SetNestedField(live.Object, ts, "status", "phaseTransitionTime"); err != nil {
		return 0, fmt.Errorf("set phaseTransitionTime: %w", err)
	}
	if _, err := s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).UpdateStatus(ctx, live, metav1.UpdateOptions{}); err != nil {
		if k8serrors.IsConflict(err) || k8serrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("update status: %w", err)
	}
	return 1, nil
}

// DeleteTerminalIfOlderThan deletes a monitor only if, on a fresh live read,
// it is still in a terminal phase and its phaseTransitionTime is before
// cutoff. The delete carries UID and resourceVersion preconditions, so a
// monitor that was replaced or modified after the live read is left alone.
// Returns (false, nil) when the conditions do not hold or the precondition
// failed.
func (s *Store) DeleteTerminalIfOlderThan(ctx context.Context, id string, cutoff time.Time) (bool, error) {
	live, err := s.getLive(ctx, id)
	if err != nil {
		if errors.Is(err, ErrMonitorNotFound) {
			return false, nil
		}
		return false, err
	}
	phase, _, err := unstructured.NestedString(live.Object, "status", "phase")
	if err != nil {
		return false, fmt.Errorf("read current phase: %w", err)
	}
	if !isTerminalPhase(model.MonitorStatus(phase)) {
		return false, nil
	}
	ts, found, _ := unstructured.NestedString(live.Object, "status", "phaseTransitionTime")
	if !found {
		return false, nil
	}
	t, perr := time.Parse(time.RFC3339, ts)
	if perr != nil || !t.Before(cutoff) {
		return false, nil
	}

	uid, rv := live.GetUID(), live.GetResourceVersion()
	err = s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).Delete(ctx, id, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv},
	})
	if err != nil {
		if k8serrors.IsNotFound(err) || k8serrors.IsConflict(err) {
			return false, nil
		}
		return false, fmt.Errorf("delete StreamMonitor: %w", err)
	}
	return true, nil
}

// GetActiveMonitors returns all monitors with active status
// (initializing, waiting, monitoring) from the informer's local cache.
func (s *Store) GetActiveMonitors(ctx context.Context) ([]*model.Monitor, error) {
	var monitors []*model.Monitor
	for _, status := range []model.MonitorStatus{model.StatusInitializing, model.StatusWaiting, model.StatusMonitoring} {
		objs, err := s.informer.GetIndexer().ByIndex(indexPhase, string(status))
		if err != nil {
			return nil, fmt.Errorf("list by phase %s: %w", status, err)
		}
		for _, obj := range objs {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			sm, err := fromUnstructured(u)
			if err != nil {
				continue
			}
			monitors = append(monitors, toMonitor(sm))
		}
	}
	sort.Slice(monitors, func(i, j int) bool {
		return monitors[i].CreatedAt.Before(monitors[j].CreatedAt)
	})
	return monitors, nil
}

// ListScheduled returns all monitors in the "scheduled" phase (reservations
// that have no worker Pod yet) from the informer's local cache, oldest first.
// It is deliberately separate from GetActiveMonitors: the reconciler's
// missing-Pod pass iterates GetActiveMonitors and must not try to create or
// flag Pods for reservations.
func (s *Store) ListScheduled(ctx context.Context) ([]*model.Monitor, error) {
	objs, err := s.informer.GetIndexer().ByIndex(indexPhase, string(model.StatusScheduled))
	if err != nil {
		return nil, fmt.Errorf("list scheduled: %w", err)
	}
	monitors := make([]*model.Monitor, 0, len(objs))
	for _, obj := range objs {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		sm, err := fromUnstructured(u)
		if err != nil {
			continue
		}
		monitors = append(monitors, toMonitor(sm))
	}
	sort.Slice(monitors, func(i, j int) bool {
		return monitors[i].CreatedAt.Before(monitors[j].CreatedAt)
	})
	return monitors, nil
}

// CountActiveMonitors returns the count of active monitors, including
// "scheduled" reservations (see model.MonitorStatus.IsActive) even though
// GetActiveMonitors deliberately excludes them.
func (s *Store) CountActiveMonitors(ctx context.Context) (int, error) {
	count := 0
	for _, status := range []model.MonitorStatus{model.StatusInitializing, model.StatusWaiting, model.StatusMonitoring, model.StatusScheduled} {
		objs, err := s.informer.GetIndexer().ByIndex(indexPhase, string(status))
		if err != nil {
			return 0, fmt.Errorf("list by phase %s: %w", status, err)
		}
		count += len(objs)
	}
	return count, nil
}

// UpdateMonitorParams contains parameters for updating a monitor.
type UpdateMonitorParams struct {
	CallbackURL *string
	Config      *model.MonitorConfig
}

// UpdateMonitor updates a scheduled reservation's spec.callbackURL and/or spec
// config fields. Returns ErrMonitorNotFound if the monitor doesn't exist,
// ErrMonitorNotActive if it isn't in an active state, or ErrMonitorNotPatchable
// if it is active but past "scheduled" (its worker Pod's env is fixed, so the
// change would never reach the worker). Retries
// on a conflicting concurrent write (see UpdateStatus's comment), re-reading
// the live object — and re-checking it is still active — on every attempt.
func (s *Store) UpdateMonitor(ctx context.Context, id string, p UpdateMonitorParams) (*model.Monitor, error) {
	var result *model.Monitor
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live, err := s.getLive(ctx, id)
		if err != nil {
			return err
		}

		phase, found, err := unstructured.NestedString(live.Object, "status", "phase")
		if err != nil {
			return fmt.Errorf("read phase: %w", err)
		}
		if !found || !model.MonitorStatus(phase).IsActive() {
			return ErrMonitorNotActive
		}
		if model.MonitorStatus(phase) != model.StatusScheduled {
			return ErrMonitorNotPatchable
		}

		if p.CallbackURL != nil {
			if err := unstructured.SetNestedField(live.Object, *p.CallbackURL, "spec", "callbackURL"); err != nil {
				return fmt.Errorf("set callbackURL: %w", err)
			}
		}
		if p.Config != nil {
			if err := unstructured.SetNestedField(live.Object, int64(p.Config.CheckIntervalSec), "spec", "checkIntervalSec"); err != nil {
				return fmt.Errorf("set checkIntervalSec: %w", err)
			}
			if err := unstructured.SetNestedField(live.Object, int64(p.Config.BlackoutThresholdSec), "spec", "blackoutThresholdSec"); err != nil {
				return fmt.Errorf("set blackoutThresholdSec: %w", err)
			}
			if err := unstructured.SetNestedField(live.Object, int64(p.Config.SilenceThresholdSec), "spec", "silenceThresholdSec"); err != nil {
				return fmt.Errorf("set silenceThresholdSec: %w", err)
			}
			if err := unstructured.SetNestedField(live.Object, p.Config.SilenceDBThreshold, "spec", "silenceDBThreshold"); err != nil {
				return fmt.Errorf("set silenceDBThreshold: %w", err)
			}
			if err := unstructured.SetNestedField(live.Object, int64(p.Config.StartDelayToleranceSec), "spec", "startDelayToleranceSec"); err != nil {
				return fmt.Errorf("set startDelayToleranceSec: %w", err)
			}
			for field, t := range map[string]*time.Time{
				"scheduledStartTime": p.Config.ScheduledStartTime,
				"scheduledEndTime":   p.Config.ScheduledEndTime,
			} {
				if t == nil {
					continue
				}
				raw := t.UTC().Format(time.RFC3339)
				if err := unstructured.SetNestedField(live.Object, raw, "spec", field); err != nil {
					return fmt.Errorf("set %s: %w", field, err)
				}
			}
		}

		// Validate against the live spec (not the possibly stale cache the
		// handler merged from): the CRD schema does not enforce ordering.
		startStr, _, _ := unstructured.NestedString(live.Object, "spec", "scheduledStartTime")
		endStr, _, _ := unstructured.NestedString(live.Object, "spec", "scheduledEndTime")
		if startStr != "" && endStr != "" {
			st, e1 := time.Parse(time.RFC3339, startStr)
			et, e2 := time.Parse(time.RFC3339, endStr)
			if e1 == nil && e2 == nil && !et.After(st) {
				return ErrInvalidSchedule
			}
		}

		updated, err := s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).Update(ctx, live, metav1.UpdateOptions{})
		if err != nil {
			return err
		}

		sm, err := fromUnstructured(updated)
		if err != nil {
			return fmt.Errorf("convert from unstructured: %w", err)
		}
		result = toMonitor(sm)
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrMonitorNotActive) || errors.Is(err, ErrMonitorNotPatchable) {
			return nil, err
		}
		if errors.Is(err, ErrInvalidSchedule) {
			return nil, ErrInvalidSchedule
		}
		if errors.Is(err, ErrMonitorNotFound) || k8serrors.IsNotFound(err) {
			return nil, ErrMonitorNotFound
		}
		return nil, fmt.Errorf("update StreamMonitor: %w", err)
	}
	return result, nil
}
