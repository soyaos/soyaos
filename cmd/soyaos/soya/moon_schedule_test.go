package main

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/soyaos/soyaos/pkg/scheduler"
	"github.com/soyaos/soyaos/pkg/store"
)

type nativeTestWheel struct {
	next scheduler.Job
}

func (w *nativeTestWheel) Add(job scheduler.Job) error {
	w.next = job
	return nil
}
func (w *nativeTestWheel) Cancel(string) error {
	w.next = scheduler.Job{}
	return nil
}
func (w *nativeTestWheel) Stop(context.Context) error { return nil }

func testNativeSchedule(t *testing.T) *moonNativeSchedule {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &moonNativeSchedule{
		ctx: ctx, cancel: cancel, db: db, wheel: &nativeTestWheel{}, zone: zone, hour: 7,
		spec: moonNativeScheduleSpec{Name: "daily", Time: "07:00", TimeZone: zone.String()},
	}
}

func TestNativeScheduleMissedTriggerAndNoDuplicate(t *testing.T) {
	s := testNativeSchedule(t)
	first := time.Date(2026, 12, 8, 23, 0, 0, 0, time.UTC)
	if err := s.restore(first.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !s.state.NextAt.Equal(first) {
		t.Fatalf("Asia/Shanghai 07:00 = %s, want %s", s.state.NextAt, first)
	}
	wheel := s.wheel.(*nativeTestWheel)
	var calls []string
	s.spec.Collect.Args = []string{"collect"}
	s.spec.Deliver = &moonNativeJob{Args: []string{"deliver"}}
	s.run = func(_ context.Context, job moonNativeJob) error {
		calls = append(calls, job.Args[0])
		if len(calls) == 1 {
			return moonNativeExitError(75)
		}
		return nil
	}
	now := first.Add(49 * time.Hour)
	if err := s.trigger(now, first); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	if !reflect.DeepEqual(calls, []string{"collect", "collect", "deliver"}) ||
		len(s.state.Runs) != 1 || s.state.Runs[0].ID != "2026-12-11" ||
		s.state.Runs[0].Status != nativeCompleted || !wheel.next.RunAt.Equal(first.Add(72*time.Hour)) {
		t.Fatalf("calls=%v state=%+v next=%s", calls, s.state, wheel.next.RunAt)
	}
	if err := s.trigger(now, time.Time{}); !errors.Is(err, errNativeScheduleUnavailable) {
		t.Fatalf("the second trigger on the same day returned %v", err)
	}
	if err := s.setPaused(true, now); err != nil || !wheel.next.RunAt.IsZero() {
		t.Fatalf("pause did not cancel the scheduled trigger: %v", err)
	}
	if err := s.trigger(now.Add(24*time.Hour), time.Time{}); !errors.Is(err, errNativeScheduleUnavailable) {
		t.Fatalf("manual trigger while paused returned %v", err)
	}
	if err := s.setPaused(false, now.Add(48*time.Hour)); err != nil || !wheel.next.RunAt.Equal(first.Add(120*time.Hour)) {
		t.Fatalf("resume did not select the next future trigger: %v, %s", err, wheel.next.RunAt)
	}
}

func TestNativeScheduleRecovery(t *testing.T) {
	s := testNativeSchedule(t)
	now := time.Now()
	if err := s.restore(now); err != nil {
		t.Fatal(err)
	}
	state := s.state
	state.Runs = []moonNativeRun{
		{ID: "previous", Status: nativeCollecting},
		{ID: "latest", Status: nativeDelivering},
	}
	if err := s.save(state); err != nil {
		t.Fatal(err)
	}
	if err := s.restore(now); err != nil {
		t.Fatal(err)
	}
	if s.state.Runs[0].Status != nativeCollectionFail || s.state.Runs[1].Status != nativeDeliveryUnknown {
		t.Fatal(s.state.Runs)
	}
	if err := s.resolveDelivery("latest", true); err != nil || s.state.Runs[1].Status != nativeCompleted {
		t.Fatalf("cannot resolve unknown delivery: %v", err)
	}
}

func TestNativeScheduleNeverDeliversAfterCollectionFailure(t *testing.T) {
	s := testNativeSchedule(t)
	now := time.Now()
	if err := s.restore(now); err != nil {
		t.Fatal(err)
	}
	s.spec.Collect.Args = []string{"collect"}
	s.spec.Deliver = &moonNativeJob{Executable: filepath.Join(t.TempDir(), "deliver"), Args: []string{"deliver"}}
	calls := make(chan string, 2)
	s.run = func(_ context.Context, job moonNativeJob) error {
		calls <- job.Args[0]
		return moonNativeExitError(1)
	}
	if err := s.trigger(now, time.Time{}); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	close(calls)
	if len(calls) != 1 || <-calls != "collect" || s.state.Runs[0].Status != nativeCollectionFail {
		t.Fatal(s.state.Runs)
	}
}

func TestNativeScheduleUnknownDeliveryIsNotRetried(t *testing.T) {
	s := testNativeSchedule(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, s.zone)
	if err := s.restore(now); err != nil {
		t.Fatal(err)
	}
	s.spec.Deliver = &moonNativeJob{Args: []string{"deliver"}}
	delivering := make(chan struct{})
	finish := make(chan struct{})
	s.run = func(_ context.Context, job moonNativeJob) error {
		if len(job.Args) == 0 {
			return nil
		}
		close(delivering)
		<-finish
		return context.DeadlineExceeded
	}
	if err := s.trigger(now, time.Time{}); err != nil {
		t.Fatal(err)
	}
	<-delivering
	err := s.trigger(now.Add(24*time.Hour), time.Time{})
	close(finish)
	s.wg.Wait()
	if !errors.Is(err, errNativeScheduleUnavailable) {
		t.Fatalf("second run while delivering returned %v", err)
	}
	if err := s.restore(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if s.state.Runs[0].Status != nativeDeliveryUnknown {
		t.Fatal(s.state.Runs)
	}
	if err := s.trigger(now.Add(time.Minute), time.Time{}); !errors.Is(err, errNativeScheduleUnavailable) {
		t.Fatalf("second delivery for the same day returned %v", err)
	}
}
