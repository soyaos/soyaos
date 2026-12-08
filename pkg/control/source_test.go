package control

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/soyaos/soyaos/pkg/auth"
	"github.com/soyaos/soyaos/pkg/llmcall"
	"github.com/soyaos/soyaos/pkg/soyapack"
)

func TestSourceBuildAndRestrictedRun(t *testing.T) {
	image := os.Getenv("SOYA_TEST_SOURCE_IMAGE")
	if image == "" {
		t.Skip("SOYA_TEST_SOURCE_IMAGE must identify the approved local Go 1.23.12 image")
	}
	t.Setenv("SOYA_SOURCE_BUILDER_IMAGE", image)
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOYA_SOURCE_TRUSTED_KEY", base64.StdEncoding.EncodeToString(public))
	staging := t.TempDir()
	files := map[string]string{
		"soyapack.yaml": `spec_version: soyapack.v0
kind: Agent
name: signed-fixture
version: 0.1.0
description: Signed source test fixture
authors: [{name: SoyaOS}]
license: MIT
runtime: {compat: ">=0.1.0"}
determinism: pure
expose: {virtual_model_id: "soya:signed-fixture"}
source:
  toolchain: go1.23.12
  targets: [darwin/arm64, darwin/amd64, linux/arm64, linux/amd64]
  profile: offline-v1
`,
		"go.mod": "module example.test/source\n\ngo 1.23.0\n",
		"main.go": `package main
import ("fmt"; "net"; "os"; "os/exec")
func main() {
    if _, err := os.ReadFile("/etc/passwd"); err == nil { panic("host filesystem is accessible") }
    if _, err := os.ReadFile("soyapack.yaml"); err == nil { panic("source filesystem is accessible") }
    if err := exec.Command("/bin/sh", "-c", "true").Run(); err == nil { panic("subprocess executed") }
    if c, err := net.Dial("tcp", "127.0.0.1:80"); err == nil { c.Close(); panic("network accessible") }
    fmt.Print("isolated")
}`,
	}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(staging, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	inventory, err := soyapack.SourceInventory(os.DirFS(staging))
	if err != nil {
		t.Fatal(err)
	}
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(private, inventory))
	if err := os.WriteFile(filepath.Join(staging, "source.sig"), []byte(signature), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := soyapack.LoadFromFile(filepath.Join(staging, "soyapack.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := soyapack.Validate(m); err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	run := func(allowBuild bool) {
		t.Helper()
		handler, closeRuntime, err := prepareSourceAgent(context.Background(), m, staging, cache, allowBuild)
		if err != nil {
			t.Fatal(err)
		}
		defer closeRuntime()
		out := make(chan llmcall.Chunk, 2)
		if err := handler(context.Background(), auth.Identity{}, llmcall.Request{}, out); err != nil {
			t.Fatal(err)
		}
		if chunk := <-out; chunk.Delta != "isolated" {
			t.Fatalf("unexpected output: %q", chunk.Delta)
		}
	}
	run(true)
	run(false)
	matches, err := filepath.Glob(filepath.Join(cache, "source-builds", "*.wasm"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected one cached executable, got %v: %v", matches, err)
	}
	if err := os.Remove(matches[0]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepareSourceAgent(context.Background(), m, staging, cache, false); err == nil {
		t.Fatal("startup accepted a missing artifact")
	}
	run(true)
	if err := os.WriteFile(filepath.Join(staging, "main.go"), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepareSourceAgent(context.Background(), m, staging, cache, true); err == nil {
		t.Fatal("modified signed source was accepted")
	}
}
