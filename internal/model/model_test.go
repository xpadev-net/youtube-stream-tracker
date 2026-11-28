package model

import (
	"testing"
	"time"
)

func TestScheduledIsActiveAndEndTimeValidation(t *testing.T) {
	if !StatusScheduled.IsActive() {
		t.Error("scheduled must be active")
	}
	cfg := DefaultMonitorConfig()
	s := time.Now()
	e := s.Add(-time.Minute)
	cfg.ScheduledStartTime, cfg.ScheduledEndTime = &s, &e
	if cfg.Validate() == nil {
		t.Error("end before start must fail validation")
	}
	e = s.Add(time.Hour)
	if err := cfg.Validate(); err != nil {
		t.Errorf("valid schedule rejected: %v", err)
	}
}
