package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/soyaos/soyaos/pkg/auth"
	"github.com/soyaos/soyaos/pkg/llmcall"
)

func TestStudioTrialAndPublishReuseVerifiedOfflineBuild(t *testing.T) {
	image := os.Getenv("SOYA_TEST_SOURCE_IMAGE")
	if image == "" {
		t.Skip("set SOYA_TEST_SOURCE_IMAGE to the approved local Go image")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db, err := openMoonStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "signer.pem")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOYA_SOURCE_TRUSTED_KEY", base64.StdEncoding.EncodeToString(public))
	t.Setenv("SOYA_SOURCE_BUILDER_IMAGE", image)
	pack := studioSourceFixture(t, keyPath, "0.1.0", "offline report")
	const project = "4bd35433-e33a-4c9e-a782-c6a75c3c249a"
	const agent = "daily"
	keyID := project + "/" + agent
	digest := fmt.Sprintf("%x", sha256.Sum256(pack))
	root := t.TempDir()
	sources := openStudioSources(ctx, root, db)
	defer sources.close()
	studio := &moonStudio{db: db, sources: sources}
	command := func(input studioSourceCommand) (int, any) {
		t.Helper()
		input.Project, input.Agent = project, agent
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		return studio.runStudioSourceCommand(ctx, body)
	}
	if status, _ := command(studioSourceCommand{Mode: "publish", Digest: digest}); status != 409 {
		t.Fatalf("untested package publish returned %d", status)
	}
	status, result := command(studioSourceCommand{Mode: "trial", Pack: pack, Sample: "sample", Expected: "offline report"})
	if candidate, ok := result.(studioSourceCandidate); status != 200 || !ok || !candidate.Passed || candidate.Digest != digest {
		t.Fatalf("trial returned %d: %+v", status, result)
	}
	if active := sources.current(keyID); active.kernel != nil {
		t.Fatal("trial activated a release")
	}
	if status, result := command(studioSourceCommand{Mode: "publish", Digest: digest}); status != 200 {
		t.Fatalf("publish returned %d: %+v", status, result)
	}
	revised := studioSourceFixture(t, keyPath, "0.1.1", "revision report")
	revisedDigest := fmt.Sprintf("%x", sha256.Sum256(revised))
	if status, result := command(studioSourceCommand{Mode: "trial", Pack: revised, Expected: "revision report"}); status != 200 {
		t.Fatalf("revision trial returned %d: %+v", status, result)
	}
	if current := sources.current(keyID).release.Digest; current != digest {
		t.Fatal("candidate trial replaced the running version")
	}
	if status, _ := command(studioSourceCommand{Mode: "publish", Digest: revisedDigest}); status != 409 {
		t.Fatalf("publication accepted a stale base: %d", status)
	}
	if status, result := command(studioSourceCommand{Mode: "publish", Digest: revisedDigest, Base: digest}); status != 200 {
		t.Fatalf("revision publish returned %d: %+v", status, result)
	}
	if status, _ := command(studioSourceCommand{Mode: "rollback", Digest: digest, Base: digest}); status != 409 {
		t.Fatalf("rollback accepted a stale base: %d", status)
	}
	if status, result := command(studioSourceCommand{Mode: "rollback", Digest: digest, Base: revisedDigest}); status != 200 {
		t.Fatalf("rollback returned %d: %+v", status, result)
	}

	// Repeating or downloading the exact package never rebuilds or requires a model.
	if status, _ := command(studioSourceCommand{Mode: "publish", Digest: digest}); status != 200 {
		t.Fatalf("idempotent publish returned %d", status)
	}
	if status, _ := command(studioSourceCommand{Mode: "trial", Pack: pack, Expected: "wrong"}); status != 409 {
		t.Fatalf("active build could be modified through a test retry: %d", status)
	}
	restored := openStudioSources(ctx, root, db)
	defer restored.close()
	active := restored.current(keyID)
	if active.kernel == nil || active.release.Digest != digest {
		t.Fatal("the approved release was not restored")
	}
	response, err := active.kernel.ChatCompletion(ctx, auth.Identity{}, llmcall.Request{Model: "soya:" + agent})
	if err != nil || response.Content != "offline report" {
		t.Fatalf("restored release output = %q, err = %v", response.Content, err)
	}
}

func studioSourceFixture(t *testing.T, keyPath, version, output string) []byte {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"soyapack.yaml": fmt.Sprintf(`spec_version: soyapack.v0
kind: Agent
name: daily
version: %s
description: Example source Agent
authors: [{name: SoyaOS}]
license: UNLICENSED
runtime: {compat: ">=0.1.0"}
determinism: pure
expose: {virtual_model_id: "soya:daily"}
source:
  toolchain: go1.23.12
  targets: [darwin/arm64, darwin/amd64, linux/arm64, linux/amd64]
  profile: offline-v1
`, version),
		"go.mod":  "module example.org/source\n\ngo 1.23.0\n",
		"main.go": fmt.Sprintf("package main\nimport \"fmt\"\nfunc main() { fmt.Print(%q) }\n", output),
	}
	for path, data := range files {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := signStudioSource(dir, keyPath); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "source.spk")
	if _, _, err := buildSPK(dir, dest); err != nil {
		t.Fatal(err)
	}
	pack, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	return pack
}
