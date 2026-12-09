package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/soyaos/soyaos/pkg/control"
	"github.com/soyaos/soyaos/pkg/soyapack"
)

func TestMoonNativeVerifiedRunUsesOnlyGrantedConnections(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the native Moon fixture uses a POSIX shell")
	}
	root := t.TempDir()
	kube := filepath.Join(root, "kube")
	ding := filepath.Join(root, "ding")
	sent := filepath.Join(root, "sent")
	for path, value := range map[string]string{kube: "redacted test report", ding: sent} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OPENAI_API_KEY", "do-not-inherit")
	t.Setenv("DINGTALK_WEBHOOK", "do-not-inherit")
	t.Setenv("SOYA_MOON_DINGTALK_CONFIG", ding)
	t.Setenv("KUBECONFIG", "use-only-the-approved-file")
	binary := []byte(`#!/bin/sh
set -eu
test -z "${OPENAI_API_KEY-}${DINGTALK_WEBHOOK-}"
case "$SOYA_MOON_MODE" in
  dry-run) test -z "${SOYA_MOON_DINGTALK_CONFIG-}" ;;
  check-delivery) test -z "${KUBECONFIG-}"; test -r "$SOYA_MOON_DINGTALK_CONFIG"; exit 0 ;;
  deliver) cat "$KUBECONFIG" > "$(cat "$SOYA_MOON_DINGTALK_CONFIG")" ;;
  *) exit 5 ;;
esac
cat "$KUBECONFIG"
printf 'diagnostic with an example secret\n' >&2
`)
	policy := control.MoonSourcePolicy{Connections: map[string]string{
		soyapack.MoonKubernetesLogs: kube, soyapack.MoonDingTalkSend: ding,
	}}
	release := control.MoonSourceRelease{Capabilities: []string{soyapack.MoonKubernetesLogs, soyapack.MoonDingTalkSend}}
	path := filepath.Join(root, "job.json")
	config, err := json.Marshal(moonNativeJob{Source: &moonNativeSourceJob{
		Config: filepath.Join(root, "policy.json"), Release: "moon-fixture@0.1.0", Report: filepath.Join(root, "report"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, config, 0o600); err != nil {
		t.Fatal(err)
	}
	job, err := readMoonNativeJob(path)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := job.Source.runVerified(ctx, policy, release, binary); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sent); !os.IsNotExist(err) {
		t.Fatalf("dry run unexpectedly delivered: %v", err)
	}
	assertReport := func(path string) {
		t.Helper()
		report, err := os.ReadFile(path)
		if err != nil || string(report) != "redacted test report" {
			t.Fatalf("report = %q, err = %v", report, err)
		}
	}
	assertReport(job.Source.Report)

	check := *job.Source
	check.CheckDelivery, check.Report = true, filepath.Join(root, "delivery-check")
	if err := check.runVerified(ctx, policy, release, binary); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sent); !os.IsNotExist(err) {
		t.Fatalf("authentication check unexpectedly delivered: %v", err)
	}

	job.Source.Deliver = true
	if err := job.Source.runVerified(ctx, policy, control.MoonSourceRelease{Capabilities: release.Capabilities[:1]}, binary); err == nil {
		t.Fatal("delivery without the signed capability was accepted")
	}
	if _, err := os.Stat(sent); !os.IsNotExist(err) {
		t.Fatalf("unapproved run unexpectedly delivered: %v", err)
	}
	if err := job.Source.runVerified(ctx, policy, release, binary); err != nil {
		t.Fatal(err)
	}
	assertReport(sent)

	if err := job.Source.runVerified(ctx, policy, release, []byte("#!/bin/sh\nprintf broken\nexit 9\n")); err == nil ||
		err.Error() != "Moon native job exited with status 9" {
		t.Fatalf("failed native run reported %v", err)
	}
	assertReport(job.Source.Report)
}
