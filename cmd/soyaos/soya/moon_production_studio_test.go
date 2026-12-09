package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestMoonProductionStudioRequiresLoopbackAndAdmin(t *testing.T) {
	studio := &moonStudio{admin: "owner", production: &moonProductionStudio{}}
	for _, tc := range []struct {
		host, peer, token string
		want              int
	}{
		{"localhost:7474", "127.0.0.1:12345", "", http.StatusUnauthorized},
		{"localhost:7474", "192.168.1.1:12345", "owner", http.StatusForbidden},
		{"192.168.1.1:7474", "127.0.0.1:12345", "owner", http.StatusForbidden},
		{"localhost:7474", "127.0.0.1:12345", "owner", http.StatusOK},
	} {
		req := httptest.NewRequest("GET", "http://"+tc.host+"/moon/api/production-source", nil)
		req.RemoteAddr = tc.peer
		req.Header.Set("Authorization", "Bearer "+tc.token)
		response := httptest.NewRecorder()
		studio.api().ServeHTTP(response, req)
		if response.Code != tc.want {
			t.Errorf("%s from %s: got %d, want %d", tc.host, tc.peer, response.Code, tc.want)
		}
	}
}

func TestMoonProductionSchedulePausesOnUnknownWithoutRetry(t *testing.T) {
	schedule := testNativeSchedule(t)
	schedule.spec.startPaused = true
	schedule.spec.Collect = moonNativeJob{Source: &moonNativeSourceJob{Deliver: true}}
	now := time.Now()
	if err := schedule.restore(now); err != nil {
		t.Fatal(err)
	}
	if !schedule.state.Paused {
		t.Fatal("first production deployment must be paused")
	}
	calls := 0
	schedule.run = func(context.Context, moonNativeJob) error {
		calls++
		return moonNativeExitError(75)
	}
	if err := schedule.setPaused(false, now); err != nil {
		t.Fatal(err)
	}
	if err := schedule.trigger(now, time.Time{}); err != nil {
		t.Fatal(err)
	}
	schedule.wg.Wait()
	run := schedule.state.Runs[0]
	if calls != 1 || run.Status != nativeDeliveryUnknown || !schedule.state.Paused {
		t.Fatalf("unexpected delivery state, calls=%d state=%+v", calls, schedule.state)
	}
	if err := schedule.setPaused(false, now); !errors.Is(err, errNativeScheduleUnavailable) {
		t.Fatalf("unresolved delivery permitted resume: %v", err)
	}
	if err := schedule.resolveDelivery(run.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := schedule.setPaused(false, now); err != nil {
		t.Fatal(err)
	}
	if !schedule.state.NextAt.After(now) {
		t.Fatal("resuming must skip the elapsed schedule")
	}
}
