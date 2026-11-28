package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"go.uber.org/zap"

	"github.com/xpadev-net/youtube-stream-tracker/internal/httpapi"
	"github.com/xpadev-net/youtube-stream-tracker/internal/ids"
	"github.com/xpadev-net/youtube-stream-tracker/internal/k8s"
	"github.com/xpadev-net/youtube-stream-tracker/internal/k8s/store"
	"github.com/xpadev-net/youtube-stream-tracker/internal/log"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
	"github.com/xpadev-net/youtube-stream-tracker/internal/validation"
)

// youtubeWatchURLRegex matches a watch URL whose first query parameter is a
// well-formed 11-char video ID. It is anchored: the ID must be followed by the
// end, another query parameter (&...) or a fragment (#...), never more ID
// characters. The captured ID is what the URL is normalized to.
var youtubeWatchURLRegex = regexp.MustCompile(`^https?://(?:www\.)?youtube\.com/watch\?v=([a-zA-Z0-9_-]{11})(?:[&#].*)?$`)

const (
	// maxRequestBodyBytes caps JSON request bodies on every endpoint.
	maxRequestBodyBytes = 64 << 10
	// maxMetadataBytes caps the marshaled size of `metadata`, which is copied
	// into the StreamMonitor CR (etcd object limit) and the worker Pod env.
	maxMetadataBytes = 8 << 10
	// maxListLimit is the largest accepted `limit` for GET /monitors.
	maxListLimit = 100
)

// bindJSON reads the request body (capped at maxRequestBodyBytes) into obj. On
// failure it writes the error response and returns false.
func bindJSON(c *gin.Context, obj interface{}) bool {
	// Read the whole (capped) body first: decoding straight from the stream
	// would stop after the first JSON value and let trailing padding through.
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxRequestBodyBytes))
	if err == nil {
		err = binding.JSON.BindBody(body, obj)
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpapi.RespondError(c, http.StatusRequestEntityTooLarge, httpapi.ErrCodePayloadTooLarge,
				fmt.Sprintf("Request body must not exceed %d bytes", maxRequestBodyBytes))
			return false
		}
		httpapi.RespondValidationError(c, "Invalid request body: "+err.Error())
		return false
	}
	return true
}

var validMonitorStatuses = map[model.MonitorStatus]bool{
	model.StatusInitializing: true,
	model.StatusWaiting:      true,
	model.StatusMonitoring:   true,
	model.StatusCompleted:    true,
	model.StatusStopped:      true,
	model.StatusError:        true,
}

// listableMonitorStatuses is validMonitorStatuses plus "scheduled": clients
// may filter the list by reservation, but workers must not be able to report
// that phase through UpdateMonitorStatus.
var listableMonitorStatuses = func() map[model.MonitorStatus]bool {
	m := map[model.MonitorStatus]bool{model.StatusScheduled: true}
	for k, v := range validMonitorStatuses {
		m[k] = v
	}
	return m
}()

var validStreamStatuses = map[model.StreamStatus]bool{
	model.StreamStatusUnknown:   true,
	model.StreamStatusScheduled: true,
	model.StreamStatusLive:      true,
	model.StreamStatusEnded:     true,
}

var validHealthStatuses = map[model.HealthStatus]bool{
	model.HealthOK:      true,
	model.HealthWarning: true,
	model.HealthError:   true,
	model.HealthUnknown: true,
}

// Handler holds dependencies for API handlers.
type Handler struct {
	repo                       *store.Store
	maxMonitors                int
	reconciler                 *k8s.Reconciler
	internalAPIKey             string
	webhookSigningKey          string
	secretsName                string
	internalAPIKeySecretKey    string
	webhookSigningKeySecretKey string
	// scheduleLeadTime: reservations whose scheduled_start_time is further
	// away than this get no Pod until the SchedulePromoter promotes them.
	scheduleLeadTime time.Duration
}

// NewHandler creates a new API handler.
func NewHandler(repo *store.Store, maxMonitors int, reconciler *k8s.Reconciler, internalAPIKey, webhookSigningKey, secretsName, internalAPIKeySecretKey, webhookSigningKeySecretKey string, scheduleLeadTime time.Duration) *Handler {
	return &Handler{
		repo:                       repo,
		maxMonitors:                maxMonitors,
		reconciler:                 reconciler,
		internalAPIKey:             internalAPIKey,
		webhookSigningKey:          webhookSigningKey,
		secretsName:                secretsName,
		internalAPIKeySecretKey:    internalAPIKeySecretKey,
		webhookSigningKeySecretKey: webhookSigningKeySecretKey,
		scheduleLeadTime:           scheduleLeadTime,
	}
}

// CreateMonitorRequest represents the request body for creating a monitor.
type CreateMonitorRequest struct {
	StreamURL   string                 `json:"stream_url" binding:"required"`
	CallbackURL string                 `json:"callback_url" binding:"required"`
	Config      *MonitorConfigRequest  `json:"config,omitempty"`
	Metadata    map[string]interface{} `json:"metadata,omitempty"`
}

// MonitorConfigRequest represents the config part of the create request.
type MonitorConfigRequest struct {
	CheckIntervalSec       *int       `json:"check_interval_sec,omitempty"`
	BlackoutThresholdSec   *int       `json:"blackout_threshold_sec,omitempty"`
	SilenceThresholdSec    *int       `json:"silence_threshold_sec,omitempty"`
	SilenceDBThreshold     *float64   `json:"silence_db_threshold,omitempty"`
	ScheduledStartTime     *time.Time `json:"scheduled_start_time,omitempty"`
	ScheduledEndTime       *time.Time `json:"scheduled_end_time,omitempty"`
	StartDelayToleranceSec *int       `json:"start_delay_tolerance_sec,omitempty"`
}

// CreateMonitorResponse represents the response for creating a monitor.
type CreateMonitorResponse struct {
	MonitorID string `json:"monitor_id"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
}

// CreateMonitor handles POST /api/v1/monitors
func (h *Handler) CreateMonitor(c *gin.Context) {
	var req CreateMonitorRequest
	if !bindJSON(c, &req) {
		return
	}

	// Validate stream URL
	streamURL, ok := normalizeYouTubeWatchURL(req.StreamURL)
	if !ok {
		httpapi.RespondError(c, http.StatusBadRequest, httpapi.ErrCodeInvalidURL,
			"The provided stream URL is not a valid YouTube watch URL")
		return
	}
	req.StreamURL = streamURL

	// Build metadata
	var metadata json.RawMessage
	if req.Metadata != nil {
		var err error
		metadata, err = json.Marshal(req.Metadata)
		if err != nil {
			httpapi.RespondValidationError(c, "Invalid metadata")
			return
		}
		if len(metadata) > maxMetadataBytes {
			httpapi.RespondValidationError(c,
				fmt.Sprintf("metadata must not exceed %d bytes when serialized", maxMetadataBytes))
			return
		}
	}

	// Validate callback URL
	if _, err := url.ParseRequestURI(req.CallbackURL); err != nil {
		httpapi.RespondValidationError(c, "Invalid callback URL")
		return
	}
	if err := validation.ValidateOutboundURL(c.Request.Context(), req.CallbackURL, false); err != nil {
		httpapi.RespondValidationError(c, fmt.Sprintf("Invalid callback URL: %s", err.Error()))
		return
	}

	// Check max monitors limit
	count, err := h.repo.CountActiveMonitors(c.Request.Context())
	if err != nil {
		log.Error("failed to count active monitors", zap.Error(err))
		httpapi.RespondInternalError(c, "Failed to check monitor limit")
		return
	}
	if count >= h.maxMonitors {
		httpapi.RespondError(c, http.StatusTooManyRequests, httpapi.ErrCodeMaxMonitors,
			"Maximum number of active monitors reached")
		return
	}

	// Build config
	config := applyConfigOverrides(model.DefaultMonitorConfig(), req.Config)
	if err := config.Validate(); err != nil {
		httpapi.RespondError(c, http.StatusBadRequest, httpapi.ErrCodeInvalidConfig, err.Error())
		return
	}

	// A far-future scheduled_start_time makes this a reservation: no Pod is
	// created now; the SchedulePromoter promotes it once the start time is
	// within scheduleLeadTime. Otherwise behavior is unchanged.
	initialPhase := model.StatusInitializing
	deferPodCreation := shouldDeferPodCreation(config, time.Now(), h.scheduleLeadTime)
	if deferPodCreation {
		initialPhase = model.StatusScheduled
	}

	// Create monitor
	monitorID := ids.NewMonitorID()
	monitor, err := h.repo.Create(c.Request.Context(), store.CreateMonitorParams{
		ID:           monitorID,
		StreamURL:    req.StreamURL,
		CallbackURL:  req.CallbackURL,
		Config:       config,
		Metadata:     metadata,
		InitialPhase: initialPhase,
	})
	if err != nil {
		if errors.Is(err, store.ErrDuplicateMonitor) {
			httpapi.RespondConflict(c, httpapi.ErrCodeDuplicateMonitor,
				"A monitor for this stream URL already exists")
			return
		}
		log.Error("failed to create monitor", zap.Error(err))
		httpapi.RespondInternalError(c, "Failed to create monitor")
		return
	}

	log.Info("monitor created",
		zap.String("monitor_id", monitor.ID),
		zap.String("stream_url", monitor.StreamURL),
	)

	if deferPodCreation {
		httpapi.RespondCreated(c, CreateMonitorResponse{
			MonitorID: monitor.ID,
			Status:    string(monitor.Status),
			CreatedAt: monitor.CreatedAt.Format(time.RFC3339),
		})
		return
	}

	if h.reconciler == nil {
		log.Error("k8s reconciler not configured")
		_ = h.repo.UpdateStatus(c.Request.Context(), monitor.ID, model.StatusError)
		httpapi.RespondInternalError(c, "Failed to start worker pod")
		return
	}

	if err := h.reconciler.CreateMonitorPod(c.Request.Context(), monitor, h.internalAPIKey, h.webhookSigningKey, h.secretsName, h.internalAPIKeySecretKey, h.webhookSigningKeySecretKey); err != nil {
		log.Error("failed to create worker pod", zap.Error(err))
		_ = h.repo.UpdateStatus(c.Request.Context(), monitor.ID, model.StatusError)
		httpapi.RespondInternalError(c, "Failed to start worker pod")
		return
	}

	httpapi.RespondCreated(c, CreateMonitorResponse{
		MonitorID: monitor.ID,
		Status:    string(monitor.Status),
		CreatedAt: monitor.CreatedAt.Format(time.RFC3339),
	})
}

// GetMonitorResponse represents the response for getting a monitor.
type GetMonitorResponse struct {
	MonitorID    string          `json:"monitor_id"`
	StreamURL    string          `json:"stream_url"`
	Status       string          `json:"status"`
	StreamStatus string          `json:"stream_status,omitempty"`
	Health       *HealthResponse `json:"health,omitempty"`
	Statistics   *StatsResponse  `json:"statistics,omitempty"`
	CreatedAt    string          `json:"created_at"`
}

// HealthResponse represents health status in the response.
type HealthResponse struct {
	Video       string `json:"video"`
	Audio       string `json:"audio"`
	LastCheckAt string `json:"last_check_at,omitempty"`
}

// StatsResponse represents statistics in the response.
type StatsResponse struct {
	TotalSegmentsAnalyzed int `json:"total_segments_analyzed"`
	BlackoutEvents        int `json:"blackout_events"`
	SilenceEvents         int `json:"silence_events"`
}

// GetMonitor handles GET /api/v1/monitors/:monitor_id
func (h *Handler) GetMonitor(c *gin.Context) {
	monitorID := c.Param("monitor_id")
	if !ids.IsValidMonitorID(monitorID) {
		httpapi.RespondNotFound(c, "Monitor not found")
		return
	}

	monitorWithStats, err := h.repo.GetWithStats(c.Request.Context(), monitorID)
	if err != nil {
		if errors.Is(err, store.ErrMonitorNotFound) {
			httpapi.RespondNotFound(c, "Monitor not found")
			return
		}
		log.Error("failed to get monitor", zap.Error(err))
		httpapi.RespondInternalError(c, "Failed to get monitor")
		return
	}

	resp := GetMonitorResponse{
		MonitorID: monitorWithStats.ID,
		StreamURL: monitorWithStats.StreamURL,
		Status:    string(monitorWithStats.Status),
		CreatedAt: monitorWithStats.CreatedAt.Format(time.RFC3339),
	}

	if monitorWithStats.Stats != nil {
		resp.StreamStatus = string(monitorWithStats.Stats.StreamStatus)
		resp.Health = &HealthResponse{
			Video: string(monitorWithStats.Stats.VideoHealth),
			Audio: string(monitorWithStats.Stats.AudioHealth),
		}
		if monitorWithStats.Stats.LastCheckAt != nil {
			resp.Health.LastCheckAt = monitorWithStats.Stats.LastCheckAt.Format(time.RFC3339)
		}
		resp.Statistics = &StatsResponse{
			TotalSegmentsAnalyzed: monitorWithStats.Stats.TotalSegments,
			BlackoutEvents:        monitorWithStats.Stats.BlackoutEvents,
			SilenceEvents:         monitorWithStats.Stats.SilenceEvents,
		}
	}

	httpapi.RespondOK(c, resp)
}

// DeleteMonitorResponse represents the response for deleting a monitor.
type DeleteMonitorResponse struct {
	MonitorID string `json:"monitor_id"`
	Deleted   bool   `json:"deleted"`
	DeletedAt string `json:"deleted_at"`
}

// DeleteMonitor handles DELETE /api/v1/monitors/:monitor_id
func (h *Handler) DeleteMonitor(c *gin.Context) {
	monitorID := c.Param("monitor_id")
	if !ids.IsValidMonitorID(monitorID) {
		httpapi.RespondNotFound(c, "Monitor not found")
		return
	}

	// Delete the StreamMonitor object first.
	// Pod cleanup is best-effort afterward — the periodic reconciler
	// handles orphaned pods (pods with no StreamMonitor), so this ordering
	// is consistent with TerminateMonitor and avoids ghost records.
	// Kubernetes' own garbage collector also deletes the Pod automatically
	// via its ownerReferences, as a backstop.
	if err := h.repo.Delete(c.Request.Context(), monitorID); err != nil {
		if errors.Is(err, store.ErrMonitorNotFound) {
			httpapi.RespondNotFound(c, "Monitor not found")
			return
		}
		log.Error("failed to delete monitor", zap.Error(err))
		httpapi.RespondInternalError(c, "Failed to delete monitor")
		return
	}

	log.Info("monitor deleted", zap.String("monitor_id", monitorID))
	deletedAt := time.Now() // capture timestamp right after deletion

	// Best-effort pod cleanup; periodic reconciler will catch any stragglers.
	if h.reconciler != nil {
		if err := h.reconciler.DeleteMonitorPod(c.Request.Context(), monitorID); err != nil {
			log.Error("failed to delete worker pod after deletion; periodic reconciler will clean up",
				zap.String("monitor_id", monitorID),
				zap.Error(err),
			)
		} else {
			log.Info("worker pod deleted", zap.String("monitor_id", monitorID))
		}
	}

	httpapi.RespondOK(c, DeleteMonitorResponse{
		MonitorID: monitorID,
		Deleted:   true,
		DeletedAt: deletedAt.Format(time.RFC3339),
	})
}

// ListMonitorsResponse represents the response for listing monitors.
type ListMonitorsResponse struct {
	Monitors   []MonitorSummary `json:"monitors"`
	Pagination PaginationInfo   `json:"pagination"`
}

// MonitorSummary represents a monitor in the list response.
type MonitorSummary struct {
	MonitorID string `json:"monitor_id"`
	StreamURL string `json:"stream_url"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
}

// PaginationInfo represents pagination information.
type PaginationInfo struct {
	Total  int `json:"total"`
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

// ListMonitors handles GET /api/v1/monitors
func (h *Handler) ListMonitors(c *gin.Context) {
	// Parse query parameters
	var params store.ListParams

	if status := c.Query("status"); status != "" {
		s := model.MonitorStatus(status)
		if !listableMonitorStatuses[s] {
			httpapi.RespondValidationError(c, "Invalid status value")
			return
		}
		params.Status = &s
	}

	if limitStr := c.Query("limit"); limitStr != "" {
		limit, err := strconv.Atoi(limitStr)
		if err != nil || limit < 1 || limit > maxListLimit {
			httpapi.RespondValidationError(c,
				fmt.Sprintf("Invalid limit value (must be an integer between 1 and %d)", maxListLimit))
			return
		}
		params.Limit = limit
	}

	if offsetStr := c.Query("offset"); offsetStr != "" {
		offset, err := strconv.Atoi(offsetStr)
		if err != nil || offset < 0 {
			httpapi.RespondValidationError(c, "Invalid offset value")
			return
		}
		params.Offset = offset
	}

	monitors, total, err := h.repo.List(c.Request.Context(), params)
	if err != nil {
		log.Error("failed to list monitors", zap.Error(err))
		httpapi.RespondInternalError(c, "Failed to list monitors")
		return
	}

	summaries := make([]MonitorSummary, len(monitors))
	for i, m := range monitors {
		summaries[i] = MonitorSummary{
			MonitorID: m.ID,
			StreamURL: m.StreamURL,
			Status:    string(m.Status),
			CreatedAt: m.CreatedAt.Format(time.RFC3339),
		}
	}

	limit := params.Limit
	if limit == 0 {
		limit = 50
	}

	httpapi.RespondOK(c, ListMonitorsResponse{
		Monitors: summaries,
		Pagination: PaginationInfo{
			Total:  total,
			Limit:  limit,
			Offset: params.Offset,
		},
	})
}

// UpdateStatusRequest represents the request body for updating monitor status (internal API).
type UpdateStatusRequest struct {
	Status       string `json:"status" binding:"required"`
	StreamStatus string `json:"stream_status,omitempty"`
	Health       *struct {
		Video string `json:"video"`
		Audio string `json:"audio"`
	} `json:"health,omitempty"`
	Statistics *struct {
		TotalSegmentsAnalyzed *int `json:"total_segments_analyzed,omitempty"`
		BlackoutEvents        *int `json:"blackout_events,omitempty"`
		SilenceEvents         *int `json:"silence_events,omitempty"`
	} `json:"statistics,omitempty"`
}

// TerminateMonitorRequest represents the request body for terminating a monitor (internal API).
type TerminateMonitorRequest struct {
	Reason string `json:"reason"`
}

// UpdateMonitorStatus handles PUT /internal/v1/monitors/:monitor_id/status
func (h *Handler) UpdateMonitorStatus(c *gin.Context) {
	monitorID := c.Param("monitor_id")
	if !ids.IsValidMonitorID(monitorID) {
		httpapi.RespondNotFound(c, "Monitor not found")
		return
	}

	var req UpdateStatusRequest
	if !bindJSON(c, &req) {
		return
	}

	// Validate status
	status := model.MonitorStatus(req.Status)
	if !validMonitorStatuses[status] {
		httpapi.RespondValidationError(c, "Invalid status value")
		return
	}

	// Pre-validate incoming enum-like fields before any writes to avoid partial updates
	if req.StreamStatus != "" {
		ss := model.StreamStatus(req.StreamStatus)
		if !validStreamStatuses[ss] {
			httpapi.RespondValidationError(c, "invalid stream_status: "+req.StreamStatus)
			return
		}
	}
	if req.Health != nil {
		if req.Health.Video != "" {
			vh := model.HealthStatus(req.Health.Video)
			if !validHealthStatuses[vh] {
				httpapi.RespondValidationError(c, "invalid health.video: "+req.Health.Video)
				return
			}
		}
		if req.Health.Audio != "" {
			ah := model.HealthStatus(req.Health.Audio)
			if !validHealthStatuses[ah] {
				httpapi.RespondValidationError(c, "invalid health.audio: "+req.Health.Audio)
				return
			}
		}
	}

	// Update monitor status
	// The write is conditional on the live phase: terminal phases (notably
	// "stopped", which the gateway itself writes when a reservation expires)
	// are final and phases never move backwards, so a late worker report
	// cannot overwrite the gateway's decision. Stats are not written either
	// for a rejected report.
	if _, err := h.repo.ReportPhase(c.Request.Context(), monitorID, status); err != nil {
		if errors.Is(err, store.ErrMonitorNotFound) {
			httpapi.RespondNotFound(c, "Monitor not found")
			return
		}
		if errors.Is(err, store.ErrPhaseRejected) {
			httpapi.RespondConflict(c, httpapi.ErrCodePhaseRejected, "Status report rejected: monitor is already in a later or terminal phase")
			return
		}
		log.Error("failed to update monitor status", zap.Error(err))
		httpapi.RespondInternalError(c, "Failed to update monitor status")
		return
	}

	// Update stats if provided
	if req.Health != nil || req.Statistics != nil || req.StreamStatus != "" {
		withStats, err := h.repo.GetWithStats(c.Request.Context(), monitorID)
		if err != nil {
			log.Error("failed to get monitor stats", zap.Error(err))
		} else if withStats.Stats != nil {
			stats := withStats.Stats
			now := time.Now()
			stats.LastCheckAt = &now

			if req.StreamStatus != "" {
				stats.StreamStatus = model.StreamStatus(req.StreamStatus)
			}
			if req.Health != nil {
				if req.Health.Video != "" {
					stats.VideoHealth = model.HealthStatus(req.Health.Video)
				}
				if req.Health.Audio != "" {
					stats.AudioHealth = model.HealthStatus(req.Health.Audio)
				}
			}
			if req.Statistics != nil {
				if req.Statistics.TotalSegmentsAnalyzed != nil {
					stats.TotalSegments = *req.Statistics.TotalSegmentsAnalyzed
				}
				if req.Statistics.BlackoutEvents != nil {
					stats.BlackoutEvents = *req.Statistics.BlackoutEvents
				}
				if req.Statistics.SilenceEvents != nil {
					stats.SilenceEvents = *req.Statistics.SilenceEvents
				}
			}

			if err := h.repo.UpdateStats(c.Request.Context(), stats); err != nil {
				log.Error("failed to update monitor stats", zap.Error(err))
			}
		}
	}

	log.Info("monitor status updated",
		zap.String("monitor_id", monitorID),
		zap.String("status", req.Status),
	)

	httpapi.RespondOK(c, gin.H{
		"monitor_id": monitorID,
		"status":     req.Status,
	})
}

// TerminateMonitor handles POST /internal/v1/monitors/:monitor_id/terminate
func (h *Handler) TerminateMonitor(c *gin.Context) {
	monitorID := c.Param("monitor_id")
	if !ids.IsValidMonitorID(monitorID) {
		httpapi.RespondNotFound(c, "Monitor not found")
		return
	}

	var req TerminateMonitorRequest
	if !bindJSON(c, &req) {
		return
	}

	if err := h.repo.Delete(c.Request.Context(), monitorID); err != nil {
		if errors.Is(err, store.ErrMonitorNotFound) {
			log.Info("monitor already deleted",
				zap.String("monitor_id", monitorID),
				zap.String("reason", req.Reason),
			)
			if h.reconciler != nil {
				if err := h.reconciler.DeleteMonitorPod(c.Request.Context(), monitorID); err != nil {
					log.Error("failed to delete worker pod",
						zap.String("monitor_id", monitorID),
						zap.Error(err),
					)
				}
			}
			httpapi.RespondOK(c, gin.H{
				"monitor_id": monitorID,
				"deleted":    false,
			})
			return
		}
		log.Error("failed to delete monitor", zap.Error(err))
		httpapi.RespondInternalError(c, "Failed to delete monitor")
		return
	}

	if h.reconciler != nil {
		if err := h.reconciler.DeleteMonitorPod(c.Request.Context(), monitorID); err != nil {
			log.Error("failed to delete worker pod",
				zap.String("monitor_id", monitorID),
				zap.Error(err),
			)
		}
	}

	log.Info("monitor terminated",
		zap.String("monitor_id", monitorID),
		zap.String("reason", req.Reason),
	)

	httpapi.RespondOK(c, gin.H{
		"monitor_id": monitorID,
		"deleted":    true,
	})
}

// PatchMonitorRequest represents the request body for updating a monitor.
type PatchMonitorRequest struct {
	CallbackURL *string               `json:"callback_url,omitempty"`
	Config      *MonitorConfigRequest `json:"config,omitempty"`
}

// PatchMonitor handles PATCH /api/v1/monitors/:monitor_id
func (h *Handler) PatchMonitor(c *gin.Context) {
	monitorID := c.Param("monitor_id")
	if !ids.IsValidMonitorID(monitorID) {
		httpapi.RespondNotFound(c, "Monitor not found")
		return
	}

	var req PatchMonitorRequest
	if !bindJSON(c, &req) {
		return
	}

	// Ensure at least one field is being updated
	if req.CallbackURL == nil && req.Config == nil {
		httpapi.RespondValidationError(c, "At least one of callback_url or config must be provided")
		return
	}

	// Validate callback URL if provided
	if req.CallbackURL != nil {
		if _, err := url.ParseRequestURI(*req.CallbackURL); err != nil {
			httpapi.RespondValidationError(c, "Invalid callback URL")
			return
		}
		if err := validation.ValidateOutboundURL(c.Request.Context(), *req.CallbackURL, false); err != nil {
			httpapi.RespondValidationError(c, fmt.Sprintf("Invalid callback URL: %s", err.Error()))
			return
		}
	}

	// Build update params
	params := store.UpdateMonitorParams{
		CallbackURL: req.CallbackURL,
	}

	// Merge config if provided — only fetch existing monitor when needed
	if req.Config != nil {
		existing, err := h.repo.GetByID(c.Request.Context(), monitorID)
		if err != nil {
			if errors.Is(err, store.ErrMonitorNotFound) {
				httpapi.RespondNotFound(c, "Monitor not found")
				return
			}
			log.Error("failed to get monitor", zap.Error(err))
			httpapi.RespondInternalError(c, "Failed to get monitor")
			return
		}
		mergedConfig := applyConfigOverrides(existing.Config, req.Config)
		if err := mergedConfig.Validate(); err != nil {
			httpapi.RespondError(c, http.StatusBadRequest, httpapi.ErrCodeInvalidConfig, err.Error())
			return
		}
		params.Config = &mergedConfig
	}

	updated, err := h.repo.UpdateMonitor(c.Request.Context(), monitorID, params)
	if err != nil {
		if errors.Is(err, store.ErrMonitorNotFound) {
			httpapi.RespondNotFound(c, "Monitor not found")
			return
		}
		if errors.Is(err, store.ErrMonitorNotActive) {
			httpapi.RespondConflict(c, httpapi.ErrCodeMonitorNotActive,
				"Monitor is not in an active state and cannot be updated")
			return
		}
		if errors.Is(err, store.ErrMonitorNotPatchable) {
			httpapi.RespondConflict(c, httpapi.ErrCodeMonitorNotPatchable,
				"Only scheduled monitors can be patched; this monitor already has a running worker")
			return
		}
		if errors.Is(err, store.ErrInvalidSchedule) {
			httpapi.RespondError(c, http.StatusBadRequest, httpapi.ErrCodeInvalidConfig, err.Error())
			return
		}
		log.Error("failed to update monitor", zap.Error(err))
		httpapi.RespondInternalError(c, "Failed to update monitor")
		return
	}

	log.Info("monitor updated",
		zap.String("monitor_id", monitorID),
	)

	httpapi.RespondOK(c, GetMonitorResponse{
		MonitorID: updated.ID,
		StreamURL: updated.StreamURL,
		Status:    string(updated.Status),
		CreatedAt: updated.CreatedAt.Format(time.RFC3339),
	})
}

// shouldDeferPodCreation reports whether a new monitor is a reservation: it
// has a scheduled_start_time further than leadTime from now, so no worker
// Pod is created until the SchedulePromoter promotes it.
func shouldDeferPodCreation(cfg model.MonitorConfig, now time.Time, leadTime time.Duration) bool {
	return cfg.ScheduledStartTime != nil && cfg.ScheduledStartTime.Sub(now) > leadTime
}

func applyConfigOverrides(base model.MonitorConfig, overrides *MonitorConfigRequest) model.MonitorConfig {
	if overrides == nil {
		return base
	}
	if overrides.CheckIntervalSec != nil {
		base.CheckIntervalSec = *overrides.CheckIntervalSec
	}
	if overrides.BlackoutThresholdSec != nil {
		base.BlackoutThresholdSec = *overrides.BlackoutThresholdSec
	}
	if overrides.SilenceThresholdSec != nil {
		base.SilenceThresholdSec = *overrides.SilenceThresholdSec
	}
	if overrides.SilenceDBThreshold != nil {
		base.SilenceDBThreshold = *overrides.SilenceDBThreshold
	}
	if overrides.ScheduledStartTime != nil {
		t := overrides.ScheduledStartTime.UTC().Truncate(time.Second)
		base.ScheduledStartTime = &t
	}
	if overrides.ScheduledEndTime != nil {
		t := overrides.ScheduledEndTime.UTC().Truncate(time.Second)
		base.ScheduledEndTime = &t
	}
	if overrides.StartDelayToleranceSec != nil {
		base.StartDelayToleranceSec = *overrides.StartDelayToleranceSec
	}
	return base
}

// normalizeYouTubeWatchURL validates urlStr and returns the canonical
// `https://www.youtube.com/watch?v=<ID>` form, so that the same video always
// yields the same stored URL (and thus the same duplicate-detection hash)
// regardless of scheme, www prefix or extra query parameters.
func normalizeYouTubeWatchURL(urlStr string) (string, bool) {
	m := youtubeWatchURLRegex.FindStringSubmatch(urlStr)
	if m == nil {
		return "", false
	}
	return "https://www.youtube.com/watch?v=" + m[1], true
}

func isValidYouTubeWatchURL(urlStr string) bool {
	_, ok := normalizeYouTubeWatchURL(urlStr)
	return ok
}
