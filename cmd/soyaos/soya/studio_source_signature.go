package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/soyaos/soyaos/pkg/soyapack"
)

func cmdSignStudioSource(args []string) error {
	flags := flag.NewFlagSet("studio sign-source", flag.ContinueOnError)
	keyPath := flags.String("key", "", "local PKCS#8 Ed25519 private key in PEM format")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *keyPath == "" || flags.NArg() != 1 {
		return errors.New("usage: soya studio sign-source --key FILE DIRECTORY")
	}
	dir, err := filepath.EvalSymlinks(flags.Arg(0))
	if err != nil {
		return err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	key, err := filepath.EvalSymlinks(*keyPath)
	if err != nil {
		return err
	}
	key, err = filepath.Abs(key)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(dir, key); err != nil || filepath.IsLocal(rel) {
		return errors.New("keep the signing key outside the source directory")
	}
	return signStudioSource(dir, key)
}

func signStudioSource(dir, keyPath string) error {
	manifest, err := soyapack.LoadFromFile(filepath.Join(dir, "soyapack.yaml"))
	if err != nil {
		return err
	}
	if err := soyapack.Validate(manifest); err != nil {
		return err
	}
	if manifest.Source == nil {
		return errors.New("the manifest must declare a source Agent")
	}
	inventory, err := soyapack.SourceInventory(sourceArchiveFS{os.DirFS(dir)})
	if err != nil {
		return err
	}
	keyFile, err := os.Open(keyPath)
	if err != nil {
		return err
	}
	defer keyFile.Close()
	data, err := io.ReadAll(io.LimitReader(keyFile, 4097))
	if err != nil {
		return err
	}
	if len(data) > 4096 {
		return errors.New("invalid Ed25519 key file")
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(rest) != 0 {
		return errors.New("expected a PKCS#8 Ed25519 private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return errors.New("invalid PKCS#8 private key")
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return errors.New("expected an Ed25519 private key")
	}
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(key, inventory))
	temp, err := os.CreateTemp(dir, ".source-signature-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := fmt.Fprintln(temp, signature)
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(dir, "source.sig"))
}
