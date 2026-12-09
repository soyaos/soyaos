package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func moveTestPair(t *testing.T) (*moonNativeSchedule, *moonNativeSchedule, time.Time) {
	t.Helper()
	source, target := testNativeSchedule(t), testNativeSchedule(t)
	target.spec.Standby = true
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, node := range []*moonNativeSchedule{source, target} {
		node.spec.Collect.Executable = executable
		node.run = func(context.Context, moonNativeJob) error { return nil }
		if err := node.restore(now); err != nil {
			t.Fatal(err)
		}
	}
	return source, target, now
}

func TestNativeMovePersistsOwnershipAndRollsBack(t *testing.T) {
	source, target, now := moveTestPair(t)
	run := moonNativeRun{ID: now.In(source.zone).Format(time.DateOnly), Status: nativeCompleted, Artifact: "/reports/stats.json"}
	owner := source.state
	owner.Runs = []moonNativeRun{run}
	if err := source.save(owner); err != nil {
		t.Fatal(err)
	}
	targetAPI := (&moonStudio{nativeSchedule: target, admin: "target-key"}).api()
	var lostReceipt atomic.Bool
	targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moon/api/native-schedule/receive" && !lostReceipt.Swap(true) {
			// Simulate a proxy failure after the target has committed the handoff.
			receipt := httptest.NewRecorder()
			targetAPI.ServeHTTP(receipt, r)
			if receipt.Code == http.StatusNoContent {
				receipt.Code = http.StatusBadGateway
			}
			w.WriteHeader(receipt.Code)
			return
		}
		targetAPI.ServeHTTP(w, r)
	}))
	defer targetServer.Close()
	targetInput := moonNativeDestination{URL: targetServer.URL, Key: "target-key"}
	if _, err := source.moveTo(context.Background(), targetInput, true); err != nil {
		t.Fatal(err)
	}
	if !source.state.ownsSchedule() || target.state.ownsSchedule() {
		t.Fatal("preflight changed ownership")
	}
	if _, err := source.moveTo(context.Background(), targetInput, false); err == nil {
		t.Fatal("the source should see an error when the target receipt is lost")
	}
	if source.state.ownsSchedule() || !target.state.ownsSchedule() || target.state.Generation != 1 {
		t.Fatal("the lost receipt changed execution ownership")
	}
	if err := source.restore(now); err != nil {
		t.Fatal(err)
	}
	if err := source.trigger(now.Add(24*time.Hour), time.Time{}); !errors.Is(err, errNativeScheduleUnavailable) {
		t.Fatalf("old Moon accepted an execution after restart: %v", err)
	}
	if _, err := source.moveTo(context.Background(), targetInput, false); err != nil {
		t.Fatalf("retrying a completed handoff failed: %v", err)
	}
	if !target.state.ownsSchedule() || target.state.Generation != 1 ||
		len(target.state.Runs) != 1 || target.state.Runs[0] != run {
		t.Fatalf("target lost ownership or history: %+v", target.state)
	}
	if err := target.trigger(now, time.Time{}); !errors.Is(err, errNativeScheduleUnavailable) {
		t.Fatalf("target accepted a completed run for the same day: %v", err)
	}
	sourceServer := httptest.NewServer((&moonStudio{nativeSchedule: source, admin: "source-key"}).api())
	defer sourceServer.Close()
	sourceInput := moonNativeDestination{URL: sourceServer.URL, Key: "source-key"}
	if _, err := target.moveTo(context.Background(), sourceInput, false); err != nil {
		t.Fatalf("reverse handoff failed: %v", err)
	}
	if !source.state.ownsSchedule() || source.state.Generation != 2 || target.state.ownsSchedule() {
		t.Fatalf("rollback did not transfer a single execution authority: %#v %#v", source.state, target.state)
	}
	if err := source.trigger(now, time.Time{}); !errors.Is(err, errNativeScheduleUnavailable) {
		t.Fatalf("rollback accepted a completed run for the same day: %v", err)
	}
}

func TestNativeMoveDrainsAndBlocksUnknownDelivery(t *testing.T) {
	source, target, now := moveTestPair(t)
	state := source.state
	state.Runs = []moonNativeRun{{ID: "today", Status: nativeDelivering}}
	if err := source.save(state); err != nil {
		t.Fatal(err)
	}
	move, err := source.proposeMove(target.state.Node)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.prepare(context.Background(), move); err != nil {
		t.Fatal(err)
	}
	if _, err := source.freeze(move); !errors.Is(err, errMoveDraining) {
		t.Fatalf("handoff while delivery is running returned %v", err)
	}
	if source.state.ownsSchedule() || target.state.ownsSchedule() {
		t.Fatal("a Moon can accept a new run before the existing delivery drains")
	}
	if err := source.restore(now); err != nil {
		t.Fatal(err)
	}
	if _, err := source.freeze(move); !errors.Is(err, errMoveUnknown) {
		t.Fatalf("handoff of an uncertain delivery returned %v", err)
	}
	if err := source.resolveDelivery("today", true); err != nil {
		t.Fatal(err)
	}
	handoff, err := source.freeze(move)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.receive(handoff); err != nil {
		t.Fatal(err)
	}
	if !target.state.ownsSchedule() || target.state.Runs[0].Status != nativeCompleted {
		t.Fatal("target did not receive the reconciled ledger")
	}
}

func TestNativeMoveFailedPreflightKeepsSourceActive(t *testing.T) {
	source, target, _ := moveTestPair(t)
	target.run = func(context.Context, moonNativeJob) error { return errMoonNativeStart }
	targetServer := httptest.NewServer((&moonStudio{nativeSchedule: target, admin: "target-key"}).api())
	defer targetServer.Close()
	dest := moonNativeDestination{URL: targetServer.URL, Key: "target-key"}
	if _, err := source.moveTo(context.Background(), dest, false); err == nil {
		t.Fatal("move succeeded without a valid target")
	}
	if !source.state.ownsSchedule() || target.state.ownsSchedule() || target.state.Prepared != nil {
		t.Fatal("a failed preflight changed ownership")
	}
}
