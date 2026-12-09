package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/soyaos/soyaos/pkg/soyapack"
)

func TestStudioSourceSignatureBindsExactDraftAndKeepsKeyOutsidePack(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "draft")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":  "module example.org/daily\n\ngo 1.23.0\n",
		"main.go": "package main\nfunc main() {}\n",
		"soyapack.yaml": `spec_version: soyapack.v0
kind: Agent
name: daily
version: 0.1.0
description: Example Agent
authors: [{name: SoyaOS}]
license: MIT
runtime: {compat: ">=0.1.0"}
determinism: pure
expose: {virtual_model_id: "soya:daily"}
source:
  toolchain: go1.23.12
  targets: [darwin/arm64, linux/amd64]
  profile: offline-v1
`,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(root, "signer.pem")
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(key, filepath.Join(dir, "private.pem")); err != nil {
		t.Fatal(err)
	}
	// The draft inventory rejects a symlink even when the CLI key path is outside.
	if err := cmdSignStudioSource([]string{"--key", key, dir}); err == nil {
		t.Fatal("signing accepted a non-regular inventory entry")
	}
	if err := os.Remove(filepath.Join(dir, "private.pem")); err != nil {
		t.Fatal(err)
	}
	if err := cmdSignStudioSource([]string{"--key", key, dir}); err != nil {
		t.Fatal(err)
	}
	tree := sourceArchiveFS{os.DirFS(dir)}
	if _, err := soyapack.VerifySource(tree, public); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() { println(1) }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := soyapack.VerifySource(tree, public); err == nil {
		t.Fatal("edited draft passed signature verification")
	}
}
