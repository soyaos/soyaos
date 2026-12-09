package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/soyaos/soyaos/pkg/scheduler"
	"github.com/soyaos/soyaos/pkg/store"
)

const moonNativeScheduleNamespace = "moon.native-schedule"

const (
	nativeCollecting      = "collecting"
	nativeCollectionFail  = "collection_failed"
	nativeDelivering      = "delivering"
	nativeDeliveryFail    = "delivery_failed"
	nativeDeliveryUnknown = "delivery_unknown"
	nativeCompleted       = "completed"
)

var errNativeScheduleUnavailable = errors.New("schedule is paused, already active, or already claimed for that day")

type moonNativeScheduleSpec struct {
	Name        string         `json:"name"`
	ChatProject string         `json:"chat_project,omitempty"`
	Time        string         `json:"time"`
	TimeZone    string         `json:"time_zone"`
	Collect     moonNativeJob  `json:"collect"`
	Deliver     *moonNativeJob `json:"deliver,omitempty"`
	Preflight   *moonNativeJob `json:"preflight,omitempty"`
	Artifact    string         `json:"artifact,omitempty"`
	Standby     bool           `json:"standby,omitempty"`
	startPaused bool
}

type moonNativeRun struct {
	ID          string    `json:"id"`
	TriggeredAt time.Time `json:"triggered_at"`
	StartedAt   time.Time `json:"started_at,omitempty"`
	CollectedAt time.Time `json:"collected_at,omitempty"`
	FinishedAt  time.Time `json:"finished_at,omitempty"`
	Status      string    `json:"status"`
	FailureCode string    `json:"failure_code,omitempty"`
	Artifact    string    `json:"artifact,omitempty"`
}

type moonNativeScheduleState struct {
	Time           string          `json:"time"`
	TimeZone       string          `json:"time_zone"`
	NextAt         time.Time       `json:"next_at"`
	Paused         bool            `json:"paused"`
	Runs           []moonNativeRun `json:"runs"`
	Node           string          `json:"node"`
	Generation     uint64          `json:"generation"`
	Standby        bool            `json:"standby"`
	Outgoing       *moonNativeMove `json:"outgoing,omitempty"`
	OutgoingPaused bool            `json:"outgoing_paused,omitempty"`
	Prepared       *moonNativeMove `json:"prepared,omitempty"`
	Build          string          `json:"build,omitempty"`
	Receipt        *moonNativeMove `json:"receipt,omitempty"`
}

func (state moonNativeScheduleState) ownsSchedule() bool {
	return !state.Standby && state.Outgoing == nil
}

type moonNativeSchedule struct {
	ctx          context.Context
	cancel       context.CancelFunc
	db           store.Store
	wheel        scheduler.Scheduler
	spec         moonNativeScheduleSpec
	hour, minute int
	zone         *time.Location
	run          func(context.Context, moonNativeJob) error

	mu           sync.Mutex
	moveMu       sync.Mutex
	preflighting bool
	wg           sync.WaitGroup
	closed       bool
	state        moonNativeScheduleState
}

func openMoonNativeSchedule(ctx context.Context, db store.Store, path string) (*moonNativeSchedule, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open Moon native schedule file")
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var spec moonNativeScheduleSpec
	if decoder.Decode(&spec) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid Moon native schedule JSON")
	}
	at, formatErr := time.Parse("15:04", spec.Time)
	zone, zoneErr := time.LoadLocation(spec.TimeZone)
	if !isValidSlug(spec.Name) || (spec.ChatProject != "" && !moonProjectID.MatchString(spec.ChatProject)) || formatErr != nil || at.Format("15:04") != spec.Time ||
		zoneErr != nil || spec.TimeZone == "" || spec.TimeZone == "Local" ||
		!filepath.IsAbs(spec.Collect.Executable) || (spec.Deliver != nil && !filepath.IsAbs(spec.Deliver.Executable)) ||
		(spec.Preflight != nil && !filepath.IsAbs(spec.Preflight.Executable)) ||
		(spec.Artifact != "" && !filepath.IsAbs(spec.Artifact)) {
		return nil, errors.New("Moon native schedule requires a name, HH:MM, IANA time zone and absolute executable paths")
	}
	return armMoonNativeSchedule(ctx, db, spec, at.Hour(), at.Minute(), zone,
		func(ctx context.Context, job moonNativeJob) error { return job.run(ctx) })
}

func armMoonNativeSchedule(ctx context.Context, db store.Store, spec moonNativeScheduleSpec, hour, minute int,
	zone *time.Location, run func(context.Context, moonNativeJob) error,
) (*moonNativeSchedule, error) {
	ctx, cancel := context.WithCancel(ctx)
	s := &moonNativeSchedule{ctx: ctx, cancel: cancel, db: db, spec: spec, hour: hour, minute: minute, zone: zone, run: run}
	now := time.Now()
	if err := s.restore(now); err != nil {
		cancel()
		return nil, err
	}
	s.wheel = scheduler.NewTimeWheel()
	if err := s.arm(); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *moonNativeSchedule) occurrence(day time.Time) time.Time {
	day = day.In(s.zone)
	return time.Date(day.Year(), day.Month(), day.Day(), s.hour, s.minute, 0, 0, s.zone)
}

func (s *moonNativeSchedule) nextAfter(now time.Time) time.Time {
	for day := now.In(s.zone); ; day = day.AddDate(0, 0, 1) {
		next := s.occurrence(day)
		if next.After(now) && next.Hour() == s.hour && next.Minute() == s.minute {
			return next
		}
	}
}

func (s *moonNativeSchedule) latestAt(now time.Time) time.Time {
	for day := now.In(s.zone); ; day = day.AddDate(0, 0, -1) {
		at := s.occurrence(day)
		if !at.After(now) && at.Hour() == s.hour && at.Minute() == s.minute {
			return at
		}
	}
}

func (s *moonNativeSchedule) restore(now time.Time) error {
	var state moonNativeScheduleState
	body, err := s.db.Get(s.ctx, moonNativeScheduleNamespace, []byte(s.spec.Name))
	if err == nil {
		if json.Unmarshal(body, &state) != nil {
			return errors.New("invalid persisted Moon native schedule")
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if state.Node == "" {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return err
		}
		state.Node = hex.EncodeToString(id[:])
		state.Standby = s.spec.Standby
		state.Paused = s.spec.startPaused
	}
	// A target reload may change its local paths or credentials.
	state.Prepared = nil
	if state.NextAt.IsZero() || state.Time != s.spec.Time || state.TimeZone != s.spec.TimeZone {
		if state.Outgoing != nil {
			return errors.New("cannot change schedule time while its ownership is transferred")
		}
		state.Time, state.TimeZone, state.NextAt = s.spec.Time, s.spec.TimeZone, s.nextAfter(now)
	}
	for i := range state.Runs {
		record := &state.Runs[i]
		switch record.Status {
		case nativeCollecting:
			record.Status, record.FinishedAt, record.FailureCode = nativeCollectionFail, now, "collection_interrupted"
		case nativeDelivering:
			record.Status, record.FinishedAt, record.FailureCode = nativeDeliveryUnknown, now, "delivery_outcome_unknown"
			if s.spec.startPaused {
				state.Paused = true
			}
		}
	}
	return s.save(state)
}

// save commits the next trigger and its run receipt together.
func (s *moonNativeSchedule) save(state moonNativeScheduleState) error {
	body, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := s.db.Put(context.WithoutCancel(s.ctx), moonNativeScheduleNamespace, []byte(s.spec.Name), body); err != nil {
		return err
	}
	s.state = state
	return nil
}

func (s *moonNativeSchedule) arm() error {
	if s.state.Paused || s.closed || !s.state.ownsSchedule() {
		return s.wheel.Cancel(s.spec.Name)
	}
	at := s.state.NextAt
	return s.wheel.Add(scheduler.Job{ID: s.spec.Name, RunAt: at, Fire: func(context.Context) {
		if err := s.trigger(time.Now(), at); err != nil && !errors.Is(err, errNativeScheduleUnavailable) {
			fmt.Fprintln(os.Stderr, "Moon native schedule could not record a trigger")
		}
	}})
}

func (s *moonNativeSchedule) trigger(now, scheduled time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state
	if s.closed || s.ctx.Err() != nil || state.Paused || !state.ownsSchedule() ||
		(!scheduled.IsZero() && !scheduled.Equal(state.NextAt)) {
		return errNativeScheduleUnavailable
	}
	date := now
	if !scheduled.IsZero() {
		date = s.latestAt(now)
		state.NextAt = s.nextAfter(now)
	}
	id := date.In(s.zone).Format(time.DateOnly)
	for _, record := range state.Runs {
		if record.ID == id || record.Status == nativeCollecting || record.Status == nativeDelivering {
			if !scheduled.IsZero() {
				if err := s.save(state); err != nil {
					return err
				}
				return s.arm()
			}
			return errNativeScheduleUnavailable
		}
	}
	state.Runs = append(slices.Clone(state.Runs), moonNativeRun{ID: id, TriggeredAt: now, Status: nativeCollecting})
	if err := s.save(state); err != nil {
		return err
	}
	s.wg.Add(1)
	go s.execute()
	return s.arm()
}

func (s *moonNativeSchedule) execute() {
	defer s.wg.Done()
	if !s.record(nativeCollecting, false, "") {
		return
	}
	if s.spec.startPaused {
		// The signed entry point collects and delivers in one invocation.
		// Persist the delivery boundary before calling it, and never retry it.
		if s.record(nativeDelivering, false, "") {
			err := s.run(s.ctx, s.spec.Collect)
			switch {
			case err == nil && hasMoonRunReport(s.spec.Artifact):
				s.record(nativeCompleted, true, "")
			case errors.Is(err, errMoonNativeStart), errors.Is(err, moonNativeExitError(65)):
				s.record(nativeDeliveryFail, false, "delivery_not_sent")
			default:
				s.record(nativeDeliveryUnknown, false, "delivery_outcome_unknown")
			}
		}
		return
	}
	err := s.run(s.ctx, s.spec.Collect)
	if errors.Is(err, moonNativeExitError(75)) && s.ctx.Err() == nil {
		err = s.run(s.ctx, s.spec.Collect)
	}
	if err != nil {
		code := "collection_execution_failed"
		switch {
		case errors.Is(err, moonNativeExitError(75)):
			code = "temporary_collection_failure"
		case errors.Is(err, errMoonNativeStart):
			code = "collector_unavailable"
		case s.ctx.Err() != nil:
			code = "collection_interrupted"
		}
		s.record(nativeCollectionFail, false, code)
		return
	}
	if s.spec.Artifact != "" {
		if info, err := os.Stat(s.spec.Artifact); err != nil || !info.Mode().IsRegular() {
			s.record(nativeCollectionFail, false, "report_missing")
			return
		}
	}
	if s.spec.Deliver == nil {
		s.record(nativeCompleted, true, "")
		return
	}
	if s.ctx.Err() != nil {
		s.record(nativeDeliveryFail, true, "delivery_interrupted_before_start")
		return
	}
	if !s.record(nativeDelivering, true, "") {
		return
	}
	switch err := s.run(s.ctx, *s.spec.Deliver); {
	case err == nil:
		s.record(nativeCompleted, false, "")
	case errors.Is(err, errMoonNativeStart), errors.Is(err, moonNativeExitError(65)):
		s.record(nativeDeliveryFail, false, "delivery_not_sent")
	default:
		s.record(nativeDeliveryUnknown, false, "delivery_outcome_unknown")
	}
}

func hasMoonRunReport(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func (s *moonNativeSchedule) record(status string, collected bool, failure string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state
	state.Runs = slices.Clone(state.Runs)
	record := &state.Runs[len(state.Runs)-1]
	record.Status, record.FailureCode = status, failure
	now := time.Now()
	if collected {
		record.CollectedAt = now
		record.Artifact = s.spec.Artifact
	}
	switch status {
	case nativeCollecting:
		record.StartedAt = now
	case nativeDelivering:
	default:
		record.FinishedAt = now
	}
	if status == nativeDeliveryUnknown && s.spec.startPaused {
		state.Paused = true
	}
	if err := s.save(state); err != nil {
		fmt.Fprintln(os.Stderr, "Moon native schedule could not record a run result")
		return false
	}
	if status == nativeDeliveryUnknown && s.spec.startPaused {
		_ = s.arm()
	}
	return true
}

func (s *moonNativeSchedule) close() {
	s.mu.Lock()
	s.closed = true
	s.cancel()
	_ = s.wheel.Stop(context.Background())
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *moonNativeSchedule) setPaused(paused bool, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil || !s.state.ownsSchedule() {
		return errNativeScheduleUnavailable
	}
	state := s.state
	if state.Paused == paused {
		return nil
	}
	if !paused && s.spec.startPaused {
		for _, run := range state.Runs {
			if run.Status == nativeDeliveryUnknown || run.Status == nativeDelivering {
				return errNativeScheduleUnavailable
			}
		}
	}
	state.Paused = paused
	if !paused {
		state.NextAt = s.nextAfter(now)
	}
	if err := s.save(state); err != nil {
		return err
	}
	return s.arm()
}

func (s *moonNativeSchedule) readStatus(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	moonJSON(w, http.StatusOK, s.state)
}

func (s *moonNativeSchedule) handleAction(w http.ResponseWriter, r *http.Request) {
	var err error
	switch r.PathValue("action") {
	case "check-target", "move", "prepare", "receive":
		s.handleMove(w, r)
		return
	case "run":
		err = s.trigger(time.Now(), time.Time{})
	case "pause", "resume":
		err = s.setPaused(r.PathValue("action") == "pause", time.Now())
	case "resolve":
		var input struct {
			ID        string `json:"id"`
			Delivered *bool  `json:"delivered"`
		}
		if !moonDecode(w, r, &input) {
			return
		}
		if input.Delivered == nil {
			moonError(w, http.StatusBadRequest, "Specify whether delivery took place.")
			return
		}
		err = s.resolveDelivery(input.ID, *input.Delivered)
	default:
		moonError(w, http.StatusNotFound, "Unknown schedule action.")
		return
	}
	if errors.Is(err, errNativeScheduleUnavailable) {
		moonError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		moonError(w, http.StatusInternalServerError, "Cannot update the Moon native schedule.")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *moonNativeSchedule) resolveDelivery(id string, delivered bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state
	for index, record := range state.Runs {
		if record.ID != id || record.Status != nativeDeliveryUnknown {
			continue
		}
		if delivered {
			record.Status, record.FailureCode = nativeCompleted, ""
		} else {
			record.Status, record.FailureCode = nativeDeliveryFail, "delivery_not_sent"
		}
		state.Runs = slices.Clone(state.Runs)
		state.Runs[index] = record
		return s.save(state)
	}
	return errNativeScheduleUnavailable
}
