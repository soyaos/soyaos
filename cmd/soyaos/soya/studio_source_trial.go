package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/soyaos/soyaos/pkg/auth"
	"github.com/soyaos/soyaos/pkg/control"
	"github.com/soyaos/soyaos/pkg/kernel"
	"github.com/soyaos/soyaos/pkg/llmcall"
	"github.com/soyaos/soyaos/pkg/soyapack"
	"gopkg.in/yaml.v3"
)

const studioSourceArchiveLimit = 320 << 10

func studioSourceManifest(pack []byte, name string) (*soyapack.Manifest, error) {
	if len(pack) > studioSourceArchiveLimit {
		return nil, errors.New("source pack exceeds the Studio upload limit")
	}
	gzip, err := gzip.NewReader(bytes.NewReader(pack))
	if err != nil {
		return nil, errors.New("invalid SoyaPack gzip archive")
	}
	defer gzip.Close()
	files := tar.NewReader(io.LimitReader(gzip, 34<<20))
	for {
		header, err := files.Next()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("source pack is missing soyapack.yaml")
		}
		if err != nil {
			return nil, errors.New("invalid SoyaPack archive")
		}
		if header.Name != "soyapack.yaml" {
			continue
		}
		if header.Typeflag != tar.TypeReg || header.Size > 64<<10 {
			return nil, errors.New("invalid source pack manifest")
		}
		var manifest soyapack.Manifest
		if err := yaml.NewDecoder(files).Decode(&manifest); err != nil {
			return nil, errors.New("invalid source pack manifest")
		}
		if err := soyapack.Validate(&manifest); err != nil {
			return nil, err
		}
		if manifest.Source == nil || manifest.Source.Profile != soyapack.SourceOffline ||
			manifest.Name != name || manifest.Expose.VirtualModelID != "soya:"+name {
			return nil, errors.New("the signed source manifest must identify the selected Agent")
		}
		return &manifest, nil
	}
}

type studioSourceTrial struct {
	Digest string `json:"digest"`
	Passed bool   `json:"passed"`
	Output string `json:"output"`
}

// The control server validates the signed archive and runs its pinned builder.
// The trial kernel is private and records no runnable schedule. The WASI
// handler receives only the fixture request, with no host connections.
func tryStudioSource(ctx context.Context, agent, dataDir string, pack []byte, sample, expected string) (studioSourceTrial, error) {
	if _, err := studioSourceManifest(pack, agent); err != nil {
		return studioSourceTrial{}, err
	}
	body := new(bytes.Buffer)
	form := multipart.NewWriter(body)
	file, err := form.CreateFormFile("pack", "source.spk")
	if err != nil {
		return studioSourceTrial{}, err
	}
	if _, err := file.Write(pack); err != nil {
		return studioSourceTrial{}, err
	}
	if err := form.Close(); err != nil {
		return studioSourceTrial{}, err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(pack))
	request := httptest.NewRequest(http.MethodPost, "/control/v0/packs", body).WithContext(ctx)
	request.RemoteAddr = "127.0.0.1:0"
	request.Header.Set("Content-Type", form.FormDataContentType())
	request.Header.Set("X-Spk-Sha256", digest)
	temporary := kernel.New()
	temporary.SetScheduleHook(func(_ string, _ kernel.ScheduleSpec, _ func(context.Context)) error { return nil })
	response := httptest.NewRecorder()
	control.NewServer(temporary).WithDataDir(dataDir).Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		// Compiler and filesystem errors can include paths and raw source.
		return studioSourceTrial{}, errors.New("source build failed; verify the signature, target, and approved builder on Moon")
	}
	result, err := temporary.ChatCompletion(ctx, auth.Identity{Subject: "system:studio-trial"}, llmcall.Request{
		Model: "soya:" + agent, Messages: []llmcall.Message{{Role: "user", Content: sample}},
	})
	if err != nil {
		return studioSourceTrial{}, errors.New("the source Agent did not complete the isolated fixture")
	}
	if len(result.Content) > 96<<10 {
		return studioSourceTrial{}, errors.New("fixture output exceeds 96 KiB")
	}
	return studioSourceTrial{Digest: digest, Output: result.Content, Passed: strings.TrimSpace(result.Content) == strings.TrimSpace(expected)}, nil
}
