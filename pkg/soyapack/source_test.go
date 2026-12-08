package soyapack

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"
	"testing/fstest"
)

func TestVerifySourceInventory(t *testing.T) {
	tree := fstest.MapFS{
		"soyapack.yaml": {Data: []byte("source: enabled")},
		"go.mod":        {Data: []byte("module example.test/source")},
		"main.go":       {Data: []byte("package main")},
	}
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := SourceInventory(tree)
	if err != nil {
		t.Fatal(err)
	}
	tree["source.sig"] = &fstest.MapFile{Data: []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(private, payload)))}
	if _, err := VerifySource(tree, public); err != nil {
		t.Fatal(err)
	}
	tree["collector.go"] = &fstest.MapFile{Data: []byte{0x7f, 'E', 'L', 'F', 0}}
	if _, err := SourceInventory(tree); err == nil {
		t.Fatal("binary with source extension was accepted")
	}
	delete(tree, "collector.go")
	tree["key.txt"] = &fstest.MapFile{Data: []byte("-----BEGIN PRIVATE KEY-----")}
	if _, err := SourceInventory(tree); err == nil {
		t.Fatal("private key was accepted")
	}
	delete(tree, "key.txt")
	tree["main.go"].Data = []byte("package changed")
	if _, err := VerifySource(tree, public); err == nil {
		t.Fatal("tampered source was accepted")
	}
}
