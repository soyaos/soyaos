package soyapack

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

var sourceToolchain = regexp.MustCompile(`^go1\.[0-9]+\.[0-9]+$`)

const (
	SourceOffline      = "offline-v1"
	SourceTrustedMoon  = "trusted-moon-v1"
	MoonKubernetesLogs = "kubernetes.logs"
	MoonDingTalkSend   = "dingtalk.send"
)

func (s *SourceDecl) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return wrap("source must be a mapping")
	}
	for i := 0; i < len(node.Content); i += 2 {
		switch field := node.Content[i].Value; field {
		case "toolchain", "targets", "profile", "capabilities":
		default:
			return wrap("unknown source field %q", field)
		}
	}
	type declaration SourceDecl
	return node.Decode((*declaration)(s))
}

func validateSource(m *Manifest) error {
	s := m.Source
	if !sourceToolchain.MatchString(s.Toolchain) || len(s.Targets) == 0 {
		return wrap("source requires an exact Go toolchain and targets")
	}
	seen := make(map[string]bool, len(s.Targets))
	for _, target := range s.Targets {
		switch target {
		case "linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64":
		default:
			return wrap("source target %q is unsupported", target)
		}
		if seen[target] {
			return wrap("source target %q is duplicated", target)
		}
		seen[target] = true
	}
	if m.Sandbox != nil || m.Capabilities != nil || m.StorageNAS != nil || m.DataPlane != nil ||
		m.Channels != nil || m.Actions != nil || m.Uses != nil || m.Prompt != nil {
		return wrap("source profiles do not support extra capabilities, prompt settings, actions or connections")
	}
	switch s.Profile {
	case SourceTrustedMoon:
		if m.Expose != nil || len(m.Schedules) != 0 || (m.Affinity != "" && m.Affinity != AffinityMoon) {
			return wrap("trusted-moon-v1 is Moon-only and uses local execution and scheduling configuration")
		}
		granted := make(map[string]bool, len(s.Capabilities))
		for _, capability := range s.Capabilities {
			if (capability != MoonKubernetesLogs && capability != MoonDingTalkSend) || granted[capability] {
				return wrap("unsupported or duplicate trusted Moon capability %q", capability)
			}
			granted[capability] = true
		}
		return nil
	case SourceOffline:
		if s.Capabilities != nil {
			return wrap("offline-v1 does not support native capabilities")
		}
	default:
		return wrap("unsupported source profile %q", s.Profile)
	}
	if len(m.Schedules) > 1 {
		return wrap("offline-v1 supports at most one schedule")
	}
	if m.Expose == nil || m.Expose.VirtualModelID == "" {
		return wrap("source requires expose.virtual_model_id")
	}
	return nil
}

// SourceInventory returns the canonical payload signed by a source pack.
func SourceInventory(tree fs.FS) ([]byte, error) {
	var inventory bytes.Buffer
	inventory.WriteString("soyapack.source.v1\n")
	var total int64
	digests := map[string][sha256.Size]byte{}
	err := fs.WalkDir(tree, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.ContainsRune(name, '\\') || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return fmt.Errorf("invalid source pack path %q", name)
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("source pack file %q is not regular", name)
		}
		total += info.Size()
		if total > 32<<20 || len(digests) >= 4096 {
			return fmt.Errorf("source pack exceeds inventory limits")
		}
		data, err := fs.ReadFile(tree, name)
		if err != nil {
			return err
		}
		if name == "source.sig" {
			if _, err := decodeSourceSignature(data); err != nil {
				return err
			}
			return nil
		}
		if !sourceText(name, data) {
			return fmt.Errorf("source pack file %q is not permitted text", name)
		}
		digests[name] = sha256.Sum256(data)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, required := range []string{"soyapack.yaml", "go.mod"} {
		if _, ok := digests[required]; !ok {
			return nil, fmt.Errorf("source pack is missing %s", required)
		}
	}
	names := make([]string, 0, len(digests))
	for name := range digests {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(&inventory, "%x  %s\n", digests[name], name)
	}
	return inventory.Bytes(), nil
}

func sourceText(name string, data []byte) bool {
	base := strings.ToLower(path.Base(name))
	if strings.HasPrefix(base, ".env") {
		return false
	}
	switch base {
	case "license", "notice", "go.mod", "go.sum", ".gitignore":
	default:
		switch path.Ext(base) {
		case ".go", ".s", ".md", ".txt", ".json", ".yaml", ".yml", ".csv", ".toml":
		default:
			return false
		}
	}
	return utf8.Valid(data) && !bytes.ContainsRune(data, 0) &&
		!(bytes.Contains(data, []byte("-----BEGIN ")) && bytes.Contains(data, []byte("PRIVATE KEY-----")))
}

// VerifySource verifies the exact file inventory against a trusted key.
func VerifySource(tree fs.FS, key ed25519.PublicKey) (string, error) {
	inventory, err := SourceInventory(tree)
	if err != nil {
		return "", err
	}
	encoded, err := fs.ReadFile(tree, "source.sig")
	if err != nil {
		return "", fmt.Errorf("source signature: %w", err)
	}
	signature, err := decodeSourceSignature(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, inventory, signature) {
		return "", fmt.Errorf("source signature is invalid or untrusted")
	}
	digest := sha256.Sum256(inventory)
	return hex.EncodeToString(digest[:]), nil
}

func decodeSourceSignature(encoded []byte) ([]byte, error) {
	signature, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encoded)))
	if err != nil || len(signature) != ed25519.SignatureSize {
		return nil, fmt.Errorf("source signature must contain a Base64 Ed25519 signature")
	}
	return signature, nil
}
