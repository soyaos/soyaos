package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMoonNativeJobUsesLocalConfiguration(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	config := filepath.Join(dir, "local config.json")
	const credential = "sentinel-native-credential"
	if err := os.WriteFile(config, []byte(credential), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOYA_TEST_MOON_NATIVE", "1")
	job := moonNativeJob{
		Executable: executable,
		Args:       []string{"-test.run=^TestMoonNativeJobHelper$", "--", config, "no notify"},
	}
	body, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "job.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), credential) {
		t.Fatal("job included the contents of the local configuration")
	}
	if err := cmdMoon([]string{"run-native", "--job", path}); err != nil {
		t.Fatal(err)
	}
	job.Args[len(job.Args)-1] = "fail"
	err = job.run(context.Background())
	if err == nil || err.Error() != "Moon native job exited with status 9" {
		t.Fatalf("run() = %v, want exit status only", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := job.run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run() = %v, want context.Canceled", err)
	}
}

func TestMoonNativeJobRejectsRelativeExecutable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.json")
	if err := os.WriteFile(path, []byte(`{"executable":"collector"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readMoonNativeJob(path); err == nil {
		t.Fatal("a relative executable must not be resolved through PATH")
	}
}

func TestMoonNativeJobHelper(t *testing.T) {
	if os.Getenv("SOYA_TEST_MOON_NATIVE") != "1" {
		return
	}
	args := os.Args[len(os.Args)-2:]
	value, err := os.ReadFile(args[0])
	if err != nil || string(value) != "sentinel-native-credential" {
		os.Exit(8)
	}
	if args[1] != "no notify" {
		fmt.Fprintln(os.Stderr, string(value))
		os.Exit(9)
	}
}
