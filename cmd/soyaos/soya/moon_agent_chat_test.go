package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAgentChatReportRequiresBoundProjectAndFreshArtifact(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	path := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(path, []byte(`{"requests":42}`), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	const project = "4bd35433-e33a-4c9e-a782-c6a75c3c249a"
	schedule := &moonNativeSchedule{
		spec: moonNativeScheduleSpec{Name: "daily-report", ChatProject: project, Artifact: path},
		state: moonNativeScheduleState{Runs: []moonNativeRun{
			{ID: "2026-12-09", Status: nativeCompleted, Artifact: path,
				StartedAt: info.ModTime().Add(-time.Second), CollectedAt: info.ModTime().Add(time.Second)},
		}},
	}
	db, err := openMoonStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	studio := &moonStudio{db: db, nativeSchedule: schedule}
	var output strings.Builder
	emit := func(content string) error {
		output.WriteString(content)
		return nil
	}
	input := moonAgentChatInput{Project: project, Agent: "daily-report", Mode: "report"}
	if failure := studio.runAgentChat(ctx, input, emit); failure != nil || output.String() != `{"requests":42}` {
		t.Fatalf("report = %q, failure = %+v", output.String(), failure)
	}
	unbound := input
	unbound.Project = "4bd35433-e33a-4c9e-a782-c6a75c3c249b"
	if failure := studio.runAgentChat(ctx, unbound, emit); failure == nil || failure.status != 404 {
		t.Fatalf("unbound project obtained a report: %+v", failure)
	}
	input.Mode = "status"
	output.Reset()
	if failure := studio.runAgentChat(ctx, input, emit); failure != nil ||
		strings.Contains(output.String(), path) || !strings.Contains(output.String(), nativeCompleted) {
		t.Fatalf("status = %q, failure = %+v", output.String(), failure)
	}
	input.Mode = "report"
	schedule.state.Runs[0].StartedAt = info.ModTime().Add(time.Nanosecond)
	if failure := studio.runAgentChat(ctx, input, emit); failure == nil || failure.status != 404 {
		t.Fatalf("stale report accepted: %+v", failure)
	}
}

func TestAgentChatRevisionRequiresRepeatedMatchingFailure(t *testing.T) {
	schedule := &moonNativeSchedule{}
	run := moonNativeRun{Status: nativeCollectionFail, FailureCode: "temporary_collection_failure"}
	schedule.state.Runs = append(schedule.state.Runs, run)
	if schedule.repeatedChatFailure() {
		t.Fatal("a single transient failure qualified for revision")
	}
	schedule.state.Runs = append(schedule.state.Runs, moonNativeRun{Status: nativeCollectionFail, FailureCode: "report_missing"})
	if schedule.repeatedChatFailure() {
		t.Fatal("unrelated failures qualified as repeated")
	}
	schedule.state.Runs = append(schedule.state.Runs, moonNativeRun{Status: nativeCollectionFail, FailureCode: "report_missing"})
	if !schedule.repeatedChatFailure() {
		t.Fatal("matching repeated failures did not qualify")
	}
}
