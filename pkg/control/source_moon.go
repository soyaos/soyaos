package control

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	internalpack "github.com/soyaos/soyaos/pkg/control/internal/pack"
	"github.com/soyaos/soyaos/pkg/soyapack"
)

// MoonSourcePolicy is supplied by the local operator. Connections are absolute
// paths to private host configuration files, keyed by capability name.
type MoonSourcePolicy struct {
	MoonID        string            `json:"moon_id"`
	StateDir      string            `json:"state_dir"`
	TrustedKey    string            `json:"trusted_key,omitempty"`
	AllowUnsigned bool              `json:"allow_unsigned,omitempty"`
	BuilderImage  string            `json:"builder_image"`
	Connections   map[string]string `json:"connections"`
}

// MoonSourceRelease identifies an immutable native publication on one Moon.
type MoonSourceRelease struct {
	Release         string   `json:"release"`
	MoonID          string   `json:"moon_id"`
	SourceDigest    string   `json:"source_sha256"`
	ArtifactDigest  string   `json:"artifact_sha256"`
	Target          string   `json:"target"`
	Profile         string   `json:"profile"`
	Toolchain       string   `json:"toolchain"`
	Builder         string   `json:"builder_image"`
	BuilderPlatform string   `json:"builder_platform"`
	Capabilities    []string `json:"capabilities,omitempty"`
}

// PublishMoonSource validates and builds a native pack on its target Moon.
func (p MoonSourcePolicy) PublishMoonSource(ctx context.Context, pack io.Reader) (MoonSourceRelease, error) {
	return p.publish(ctx, pack, buildSource)
}

func (p MoonSourcePolicy) publish(ctx context.Context, pack io.Reader, build func(context.Context, string, sourceBuildInputs) ([]byte, error)) (MoonSourceRelease, error) {
	if err := p.validate(); err != nil {
		return MoonSourceRelease{}, err
	}
	if err := os.MkdirAll(p.StateDir, 0o700); err != nil {
		return MoonSourceRelease{}, err
	}
	if err := p.checkStateDir(); err != nil {
		return MoonSourceRelease{}, err
	}
	pending, err := os.MkdirTemp(p.StateDir, ".publish-")
	if err != nil {
		return MoonSourceRelease{}, err
	}
	defer os.RemoveAll(pending)

	staging := filepath.Join(pending, "source")
	if _, err := internalpack.ExtractSource(io.LimitReader(pack, 34<<20), staging); err != nil {
		return MoonSourceRelease{}, err
	}
	want, err := p.verify(staging)
	if err != nil {
		return MoonSourceRelease{}, err
	}
	final := filepath.Join(p.StateDir, want.Release)
	if _, err := os.Lstat(final); err == nil {
		return p.reuse(final, want)
	} else if !errors.Is(err, os.ErrNotExist) {
		return MoonSourceRelease{}, err
	}
	inputs := sourceBuildInputs{
		Source: want.SourceDigest, Toolchain: want.Toolchain, Target: want.Target,
		Profile: want.Profile, Builder: want.Builder, BuilderPlatform: want.BuilderPlatform,
	}
	binary, err := build(ctx, staging, inputs)
	if err != nil {
		return MoonSourceRelease{}, err
	}
	want.ArtifactDigest = digestBytes(binary)
	receipt, err := json.Marshal(want)
	if err != nil {
		return MoonSourceRelease{}, err
	}
	if err := os.WriteFile(filepath.Join(pending, "agent"), binary, 0o600); err != nil {
		return MoonSourceRelease{}, err
	}
	if err := os.WriteFile(filepath.Join(pending, "release.json"), receipt, 0o600); err != nil {
		return MoonSourceRelease{}, err
	}
	if err := os.Rename(pending, final); err != nil {
		if _, existsErr := os.Lstat(final); existsErr == nil {
			return p.reuse(final, want)
		}
		return MoonSourceRelease{}, err
	}
	return want, nil
}

func (p MoonSourcePolicy) reuse(dir string, want MoonSourceRelease) (MoonSourceRelease, error) {
	record, _, err := p.load(dir, want.Release)
	if err != nil {
		return MoonSourceRelease{}, err
	}
	if record.SourceDigest != want.SourceDigest ||
		(want.ArtifactDigest != "" && record.ArtifactDigest != want.ArtifactDigest) {
		return MoonSourceRelease{}, errors.New("Moon source version is already bound to different source or artifact bytes")
	}
	return record, nil
}

// LoadMoonSource revalidates the source inventory, current grants, and exact native
// artifact before returning the bytes to the local Moon runner.
func (p MoonSourcePolicy) LoadMoonSource(release string) (MoonSourceRelease, []byte, error) {
	if err := p.validate(); err != nil {
		return MoonSourceRelease{}, nil, err
	}
	if err := p.checkStateDir(); err != nil {
		return MoonSourceRelease{}, nil, err
	}
	if !filepath.IsLocal(release) || filepath.Base(release) != release || release[0] == '.' {
		return MoonSourceRelease{}, nil, errors.New("invalid Moon source release identity")
	}
	return p.load(filepath.Join(p.StateDir, release), release)
}

func (p MoonSourcePolicy) checkStateDir() error {
	info, err := os.Lstat(p.StateDir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("Moon source state directory must be a private directory")
	}
	return nil
}

func (p MoonSourcePolicy) load(dir, release string) (MoonSourceRelease, []byte, error) {
	expected, err := p.verify(filepath.Join(dir, "source"))
	if err != nil {
		return MoonSourceRelease{}, nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "release.json"))
	if err != nil {
		return MoonSourceRelease{}, nil, errors.New("Moon source release receipt is unavailable")
	}
	var record MoonSourceRelease
	if err := json.Unmarshal(raw, &record); err != nil {
		return MoonSourceRelease{}, nil, errors.New("invalid Moon source release receipt")
	}
	expected.ArtifactDigest = record.ArtifactDigest
	if expected.Release != release || !sameMoonSourceRelease(record, expected) {
		return MoonSourceRelease{}, nil, errors.New("Moon source release does not match its verified build inputs or target Moon")
	}
	artifact, err := os.ReadFile(filepath.Join(dir, "agent"))
	if err != nil || len(artifact) == 0 || digestBytes(artifact) != record.ArtifactDigest {
		return MoonSourceRelease{}, nil, errors.New("Moon source artifact is missing or its digest differs from the release receipt")
	}
	return record, artifact, nil
}

func sameMoonSourceRelease(a, b MoonSourceRelease) bool {
	return a.Release == b.Release && a.MoonID == b.MoonID && a.SourceDigest == b.SourceDigest &&
		a.ArtifactDigest == b.ArtifactDigest && a.Target == b.Target && a.Profile == b.Profile &&
		a.Toolchain == b.Toolchain && a.Builder == b.Builder && a.BuilderPlatform == b.BuilderPlatform &&
		slices.Equal(a.Capabilities, b.Capabilities)
}

func (p MoonSourcePolicy) validate() error {
	if !sourceImageDigest.MatchString(p.BuilderImage) || p.MoonID == "" || !filepath.IsAbs(p.StateDir) {
		return errors.New("trusted Moon source requires a Moon ID, private absolute state directory and approved builder digest")
	}
	if p.TrustedKey != "" || !p.AllowUnsigned {
		key, err := base64.StdEncoding.DecodeString(p.TrustedKey)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return errors.New("signed Moon source requires an Ed25519 public key")
		}
	}
	return nil
}

func (p MoonSourcePolicy) sourceDigest(tree string) (string, error) {
	source := os.DirFS(tree)
	if p.TrustedKey != "" || !p.AllowUnsigned {
		key, _ := base64.StdEncoding.DecodeString(p.TrustedKey)
		return soyapack.VerifySource(source, key)
	}
	inventory, err := soyapack.SourceInventory(source)
	if err != nil {
		return "", err
	}
	return digestBytes(inventory), nil
}

func (p MoonSourcePolicy) verify(dir string) (MoonSourceRelease, error) {
	digest, err := p.sourceDigest(dir)
	if err != nil {
		return MoonSourceRelease{}, err
	}
	m, err := soyapack.LoadFromFile(filepath.Join(dir, "soyapack.yaml"))
	if err != nil {
		return MoonSourceRelease{}, err
	}
	if err := soyapack.Validate(m); err != nil {
		return MoonSourceRelease{}, err
	}
	if m.Source == nil || m.Source.Profile != soyapack.SourceTrustedMoon {
		return MoonSourceRelease{}, errors.New("local Moon source publication requires the trusted-moon-v1 profile")
	}
	target := runtime.GOOS + "/" + runtime.GOARCH
	if !slices.Contains(m.Source.Targets, target) {
		return MoonSourceRelease{}, fmt.Errorf("native source pack does not support Moon target %s", target)
	}
	for _, capability := range m.Source.Capabilities {
		path := p.Connections[capability]
		if !filepath.IsAbs(path) {
			return MoonSourceRelease{}, fmt.Errorf("Moon has not granted %s", capability)
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return MoonSourceRelease{}, fmt.Errorf("Moon connection for %s is unavailable", capability)
		}
	}
	return MoonSourceRelease{
		Release: m.Name + "@" + m.Version, MoonID: p.MoonID, SourceDigest: digest,
		Target: target, Profile: m.Source.Profile, Toolchain: m.Source.Toolchain,
		Builder: p.BuilderImage, BuilderPlatform: "linux/" + runtime.GOARCH, Capabilities: m.Source.Capabilities,
	}, nil
}
