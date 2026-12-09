package control

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/soyaos/soyaos/pkg/soyapack"
)

func TestMoonSourcePublication(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("unsupported native Moon target")
	}
	ctx := context.Background()
	policy, private, tree := moonSourceFixture(t)
	archive := func() io.Reader { return archiveMoonSourceFixture(t, tree) }
	builds := 0
	binary := []byte("native artifact")
	build := func(_ context.Context, dir string, input sourceBuildInputs) ([]byte, error) {
		builds++
		if input.Target != runtime.GOOS+"/"+runtime.GOARCH || input.Toolchain != "go1.23.12" ||
			input.Builder != policy.BuilderImage || input.Profile != soyapack.SourceTrustedMoon {
			t.Fatalf("unexpected build inputs: %+v", input)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 4 {
			t.Fatalf("builder staging includes more than the signed archive: %v, %v", entries, err)
		}
		return binary, nil
	}

	allowed := policy.Connections
	policy.Connections = nil
	if _, err := policy.publish(ctx, archive(), build); err == nil || builds != 0 {
		t.Fatalf("publication without a host grant reached the builder: %v", err)
	}
	policy.Connections = allowed
	release, err := policy.publish(ctx, archive(), build)
	if err != nil || release.ArtifactDigest != digestBytes(binary) || release.MoonID != policy.MoonID || builds != 1 {
		t.Fatalf("publish = %+v, builds = %d, err = %v", release, builds, err)
	}
	if _, err := policy.publish(ctx, archive(), build); err != nil || builds != 1 {
		t.Fatalf("verified cached publication was not reused: %v", err)
	}
	if _, got, err := policy.LoadMoonSource(release.Release); err != nil || !bytes.Equal(got, binary) {
		t.Fatalf("load = %q, %v", got, err)
	}
	other := policy
	other.MoonID = "another-moon"
	if _, _, err := other.LoadMoonSource(release.Release); err == nil {
		t.Fatal("another Moon loaded the publication")
	}
	revoked := policy
	revoked.Connections = nil
	if _, _, err := revoked.LoadMoonSource(release.Release); err == nil {
		t.Fatal("revoked grant permitted execution")
	}

	source := tree["main.go"].Data
	tree["main.go"].Data = append(bytes.Clone(source), []byte("// changed\n")...)
	if _, err := policy.publish(ctx, archive(), build); err == nil || builds != 1 {
		t.Fatalf("altered source reached the builder: %v", err)
	}
	signMoonSourceFixture(t, tree, private)
	if _, err := policy.publish(ctx, archive(), build); err == nil || builds != 1 {
		t.Fatalf("immutable version accepted new signed source: %v", err)
	}
	tree["main.go"].Data = source
	signMoonSourceFixture(t, tree, private)
	tree["soyapack.yaml"].Data = bytes.ReplaceAll(tree["soyapack.yaml"].Data, []byte("kubernetes.logs"), []byte("dingtalk.send"))
	if _, err := policy.publish(ctx, archive(), build); err == nil || !strings.Contains(err.Error(), "signature") || builds != 1 {
		t.Fatalf("altered declaration was not rejected by signature verification: %v", err)
	}

	dir := filepath.Join(policy.StateDir, release.Release)
	if err := os.WriteFile(filepath.Join(dir, "agent"), []byte("altered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := policy.LoadMoonSource(release.Release); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("expected digest failure, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "source", "main.go"), []byte("altered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := policy.LoadMoonSource(release.Release); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("expected signature failure, got %v", err)
	}
}

func TestMoonStudioSourcePublicationWithoutSigningKey(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("unsupported native Moon target")
	}
	policy, _, tree := moonSourceFixture(t)
	policy.AllowUnsigned = true
	delete(tree, "source.sig")
	build := func(context.Context, string, sourceBuildInputs) ([]byte, error) {
		return []byte("native artifact"), nil
	}
	ctx := context.Background()
	if _, err := policy.publish(ctx, archiveMoonSourceFixture(t, tree), build); err == nil {
		t.Fatal("a configured public key must still require a signature")
	}
	policy.TrustedKey = ""
	release, err := policy.publish(ctx, archiveMoonSourceFixture(t, tree), build)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := policy.LoadMoonSource(release.Release); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(policy.StateDir, release.Release, "source", "main.go")
	if err := os.WriteFile(source, []byte("package main\n// changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := policy.LoadMoonSource(release.Release); err == nil {
		t.Fatal("Moon accepted modified source")
	}
}

func moonSourceFixture(t *testing.T) (MoonSourcePolicy, ed25519.PrivateKey, fstest.MapFS) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	connection := filepath.Join(root, "kubeconfig")
	if err := os.WriteFile(connection, []byte("local connection fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := MoonSourcePolicy{
		MoonID: "test-moon", StateDir: filepath.Join(root, "releases"),
		TrustedKey:   base64.StdEncoding.EncodeToString(public),
		BuilderImage: "example.test/go@sha256:" + strings.Repeat("a", 64),
		Connections:  map[string]string{soyapack.MoonKubernetesLogs: connection},
	}
	tree := fstest.MapFS{
		"soyapack.yaml": {Data: []byte(`spec_version: soyapack.v0
kind: Agent
name: moon-fixture
version: 0.1.0
description: Trusted Moon fixture
authors: [{name: SoyaOS}]
license: MIT
runtime: {compat: ">=0.1.0"}
determinism: read-only
source:
  toolchain: go1.23.12
  targets: [darwin/arm64, darwin/amd64, linux/arm64, linux/amd64]
  profile: trusted-moon-v1
  capabilities: [kubernetes.logs]
`)},
		"go.mod":  {Data: []byte("module example.test/moon-fixture\n\ngo 1.23.0\n")},
		"main.go": {Data: []byte("package main\nfunc main() {}\n")},
	}
	signMoonSourceFixture(t, tree, private)
	return policy, private, tree
}

func signMoonSourceFixture(t *testing.T, tree fstest.MapFS, private ed25519.PrivateKey) {
	t.Helper()
	payload, err := soyapack.SourceInventory(tree)
	if err != nil {
		t.Fatal(err)
	}
	tree["source.sig"] = &fstest.MapFile{Data: []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(private, payload)))}
}

func archiveMoonSourceFixture(t *testing.T, tree fstest.MapFS) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	compressed := gzip.NewWriter(&buf)
	archive := tar.NewWriter(compressed)
	for path, file := range tree {
		if err := archive.WriteHeader(&tar.Header{Name: path, Mode: 0o600, Size: int64(len(file.Data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write(file.Data); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func TestPublishSignedMoonSourceSample(t *testing.T) {
	image := os.Getenv("SOYA_TEST_SOURCE_IMAGE")
	if image == "" {
		t.Skip("requires the pinned local Go builder")
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("unsupported native Moon target")
	}
	policy, key, tree := moonSourceFixture(t)
	policy.BuilderImage = image
	policy.Connections[soyapack.MoonDingTalkSend] = policy.Connections[soyapack.MoonKubernetesLogs]
	for _, name := range []string{"soyapack.yaml", "go.mod", "main.go"} {
		data, err := os.ReadFile(filepath.Join("../../examples/trusted-moon-source", name))
		if err != nil {
			t.Fatal(err)
		}
		tree[name] = &fstest.MapFile{Data: data}
	}
	signMoonSourceFixture(t, tree, key)
	target := runtime.GOOS + "/" + runtime.GOARCH
	release, err := policy.PublishMoonSource(context.Background(), archiveMoonSourceFixture(t, tree))
	if err != nil {
		t.Fatal(err)
	}
	_, artifact, err := policy.LoadMoonSource(release.Release)
	if err != nil || release.Target != target || release.ArtifactDigest != digestBytes(artifact) {
		t.Fatalf("sample release failed digest verification: %+v, %v", release, err)
	}
	want := []byte{0x7f, 'E', 'L', 'F'}
	if runtime.GOOS == "darwin" {
		want = []byte{0xcf, 0xfa, 0xed, 0xfe}
	}
	if !bytes.HasPrefix(artifact, want) {
		t.Fatalf("builder did not produce a native %s binary", target)
	}
	t.Logf("sample %s on %s: source SHA-256 %s, artifact SHA-256 %s",
		release.Release, target, release.SourceDigest, release.ArtifactDigest)
}
