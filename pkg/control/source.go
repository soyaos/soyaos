package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/soyaos/soyaos/pkg/auth"
	"github.com/soyaos/soyaos/pkg/kernel"
	"github.com/soyaos/soyaos/pkg/llmcall"
	"github.com/soyaos/soyaos/pkg/soyapack"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

var sourceImageDigest = regexp.MustCompile(`^[a-z0-9][a-z0-9./:_-]*@sha256:[0-9a-f]{64}$`)
var sourcePublishMu sync.Mutex

type sourceBuildInputs struct {
	Source, Toolchain, Target, Profile, Builder, BuilderPlatform string
}

type sourceBuild struct {
	Inputs         sourceBuildInputs
	ArtifactDigest string
}

func prepareSourceAgent(ctx context.Context, m *soyapack.Manifest, staging, dataDir string, allowBuild bool) (kernel.Handler, func(), error) {
	if m.Source.Profile != soyapack.SourceOffline {
		return nil, nil, errors.New("trusted Moon source packs require local Moon publication")
	}
	key, err := base64.StdEncoding.DecodeString(os.Getenv("SOYA_SOURCE_TRUSTED_KEY"))
	image := os.Getenv("SOYA_SOURCE_BUILDER_IMAGE")
	if err != nil || len(key) != ed25519.PublicKeySize || !sourceImageDigest.MatchString(image) {
		return nil, nil, errors.New("source builds require an approved image digest and Ed25519 trust key")
	}
	target := runtime.GOOS + "/" + runtime.GOARCH
	if !slices.Contains(m.Source.Targets, target) {
		return nil, nil, fmt.Errorf("source Agent does not support runner target %s", target)
	}
	sourceDigest, err := soyapack.VerifySource(os.DirFS(staging), key)
	if err != nil {
		return nil, nil, err
	}
	inputs := sourceBuildInputs{
		Source: sourceDigest, Toolchain: m.Source.Toolchain, Target: target,
		Profile: m.Source.Profile, Builder: image, BuilderPlatform: "linux/" + runtime.GOARCH,
	}
	identity, _ := json.Marshal(inputs)
	root := filepath.Join(dataDir, "source-builds")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, nil, err
	}

	cache := filepath.Join(root, digestBytes(identity)+".wasm")
	recordPath := filepath.Join(root, m.Name+"@"+m.Version+"@"+strings.ReplaceAll(target, "/", "-")+".json")
	record := sourceBuild{Inputs: inputs}
	recordBytes, err := os.ReadFile(recordPath)
	switch {
	case err == nil:
		if err := json.Unmarshal(recordBytes, &record); err != nil || record.Inputs != inputs {
			return nil, nil, errors.New("source Agent version is already bound to different build inputs")
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return nil, nil, err
	}
	wasm, err := os.ReadFile(cache)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	if len(wasm) == 0 || record.ArtifactDigest == "" || digestBytes(wasm) != record.ArtifactDigest {
		if !allowBuild {
			return nil, nil, errors.New("published source artifact is unavailable; redeploy to revalidate")
		}
		wasm, err = buildSource(ctx, staging, inputs)
		if err != nil {
			return nil, nil, err
		}
	}
	artifactDigest := digestBytes(wasm)
	if record.ArtifactDigest != "" && artifactDigest != record.ArtifactDigest {
		return nil, nil, errors.New("rebuilt source artifact differs from the published digest")
	}
	handler, closeRuntime, err := sourceHandler(ctx, wasm, cache, artifactDigest)
	if err != nil {
		return nil, nil, err
	}
	record.ArtifactDigest = artifactDigest
	encoded, _ := json.Marshal(record)
	if err := writeSourceFile(recordPath, encoded, true); err != nil {
		closeRuntime()
		return nil, nil, err
	}
	if err := writeSourceFile(cache, wasm, false); err != nil {
		closeRuntime()
		return nil, nil, err
	}
	return handler, closeRuntime, nil
}

func sourceSlug(m *soyapack.Manifest) string {
	return strings.TrimPrefix(m.Expose.VirtualModelID, "soya:")
}

// RestoreSourceAgents restores the selected version of each source Agent.
func RestoreSourceAgents(k *kernel.Kernel, dataDir string) (int, []string) {
	root := filepath.Join(dataDir, "source-builds")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, []string{err.Error()}
	}
	var loaded int
	var warnings []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".active") {
			continue
		}
		if err := restoreSourceAgent(k, dataDir, filepath.Join(root, entry.Name())); err != nil {
			warnings = append(warnings, fmt.Sprintf("restore %s: %v", entry.Name(), err))
			continue
		}
		loaded++
	}
	return loaded, warnings
}

func restoreSourceAgent(k *kernel.Kernel, dataDir, active string) error {
	selected, err := os.ReadFile(active)
	if err != nil {
		return err
	}
	version := string(selected)
	if !filepath.IsLocal(version) || filepath.Base(version) != version || version == "." {
		return errors.New("invalid active source version")
	}
	packDir := filepath.Join(dataDir, "source-packs", version)
	m, err := soyapack.LoadFromFile(filepath.Join(packDir, "soyapack.yaml"))
	if err != nil {
		return err
	}
	if err := soyapack.Validate(m); err != nil {
		return err
	}
	if m.Source == nil || m.Source.Profile != soyapack.SourceOffline ||
		m.Name+"@"+m.Version != version || sourceSlug(m)+".active" != filepath.Base(active) {
		return errors.New("active source publication does not match the signed manifest")
	}
	handler, closeRuntime, err := prepareSourceAgent(context.Background(), m, packDir, dataDir, false)
	if err != nil {
		return err
	}
	if err := k.RegisterSourceAgent(m, handler); err != nil {
		closeRuntime()
		return err
	}
	return nil
}

func writeSourceFile(path string, data []byte, immutable bool) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".source-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if !immutable {
		return os.Rename(f.Name(), path)
	}
	if err := os.Link(f.Name(), path); !errors.Is(err, os.ErrExist) {
		return err
	}
	existing, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(existing, data) {
		return errors.New("source Agent version has a different recorded artifact")
	}
	return nil
}

func buildSource(ctx context.Context, staging string, inputs sourceBuildInputs) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if strings.ContainsAny(staging, ",\n") {
		return nil, errors.New("invalid source staging mount path")
	}
	goos, goarch := "wasip1", "wasm"
	if inputs.Profile == soyapack.SourceTrustedMoon {
		goos, goarch, _ = strings.Cut(inputs.Target, "/")
	}
	const script = `actual="$(go env GOVERSION)"
if [ "$actual" != "$1" ]; then
  printf 'builder toolchain mismatch: got %s, expected %s\n' "$actual" "$1" >&2
  exit 1
fi
if [ "$2" = trusted-moon-v1 ] && [ "$(go list -mod=vendor -f '{{.Name}}' .)" != main ]; then
  printf 'source archive root must be a Go main package\n' >&2
  exit 1
fi
go build -mod=vendor -trimpath -buildvcs=false -o /tmp/agent .
cat /tmp/agent`
	// A CID file lets cancellation clean up even if the Docker client was killed.
	cidDir, err := os.MkdirTemp("", "soya-source-build-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(cidDir)
	cidFile := filepath.Join(cidDir, "cid")
	defer func() {
		if cid, err := os.ReadFile(cidFile); err == nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = exec.CommandContext(cleanup, "docker", "rm", "-f", strings.TrimSpace(string(cid))).Run()
		}
	}()
	// Match the owner of the private staging directory without adding DAC privileges.
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--cidfile", cidFile,
		"--platform="+inputs.BuilderPlatform,
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--memory=1024m", "--cpus=2", "--pids-limit=128",
		"--tmpfs=/tmp:rw,size=384m", "--workdir=/src",
		"--mount", "type=bind,src="+staging+",dst=/src,readonly",
		"--env=HOME=/tmp", "--env=GOCACHE=/tmp/go-cache", "--env=GOPATH=/tmp/go",
		"--env=GOENV=off", "--env=GOTOOLCHAIN=local", "--env=GOWORK=off",
		"--env=GOPROXY=off", "--env=GOSUMDB=off", "--env=CGO_ENABLED=0",
		"--env=GOOS="+goos, "--env=GOARCH="+goarch, "--entrypoint=/bin/sh",
		inputs.Builder, "-ec", script, "build", inputs.Toolchain, inputs.Profile)
	stdout := &sourceOutput{remaining: 32 << 20}
	stderr := &sourceOutput{remaining: 8 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("isolated Go build failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if stdout.exceeded || stdout.Len() == 0 {
		return nil, errors.New("source build produced an empty or oversized artifact")
	}
	return stdout.Bytes(), nil
}

func sourceHandler(ctx context.Context, wasm []byte, cache, digest string) (kernel.Handler, func(), error) {
	engine := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter().
		WithMemoryLimitPages(2048).WithCloseOnContextDone(true))
	closeRuntime := func() { _ = engine.Close(context.Background()) }
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, engine); err != nil {
		closeRuntime()
		return nil, nil, err
	}
	module, err := engine.CompileModule(ctx, wasm)
	if err != nil {
		closeRuntime()
		return nil, nil, fmt.Errorf("validate compiled source command: %w", err)
	}
	if _, exists := module.ExportedFunctions()["_start"]; !exists {
		closeRuntime()
		return nil, nil, errors.New("compiled source command is missing _start")
	}
	return func(ctx context.Context, _ auth.Identity, req llmcall.Request, out chan<- llmcall.Chunk) error {
		artifact, err := os.ReadFile(cache)
		if err != nil || digestBytes(artifact) != digest {
			return errors.New("published source artifact is missing or invalid; redeploy to revalidate")
		}
		input, err := json.Marshal(req)
		if err != nil {
			return err
		}
		if len(input) > 1<<20 {
			return errors.New("source request exceeds 1 MiB")
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		stdout := &sourceOutput{remaining: 1 << 20}
		config := wazero.NewModuleConfig().WithName("").WithStdin(bytes.NewReader(input)).WithStdout(stdout)
		instance, err := engine.InstantiateModule(ctx, module, config)
		if err != nil {
			return fmt.Errorf("run verified source command: %w", err)
		}
		defer instance.Close(context.Background())
		if stdout.exceeded || !utf8.Valid(stdout.Bytes()) {
			return errors.New("source output exceeds the limit or is not UTF-8")
		}
		for _, chunk := range []llmcall.Chunk{{Delta: stdout.String()}, {Done: true, FinishReason: "stop"}} {
			select {
			case out <- chunk:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}, closeRuntime, nil
}

type sourceOutput struct {
	bytes.Buffer
	remaining int
	exceeded  bool
}

func (b *sourceOutput) Write(data []byte) (int, error) {
	if len(data) > b.remaining {
		b.exceeded = true
		return 0, io.ErrShortWrite
	}
	b.remaining -= len(data)
	return b.Buffer.Write(data)
}

func digestBytes(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
