package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/soyaos/soyaos/pkg/kernel"
	"github.com/soyaos/soyaos/pkg/llmcall"
	"github.com/soyaos/soyaos/pkg/openaicompat"
	"github.com/soyaos/soyaos/pkg/soyapack"
	"github.com/soyaos/soyaos/pkg/store"
	"gopkg.in/yaml.v3"
)

type moonStudio struct {
	db     *moonStore
	kernel *kernel.Kernel
	admin  string
	dir    string
	mu     sync.Mutex
	link   moonLink
}

type moonDraft struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Prompt      string `json:"prompt"`
}

type moonPublication struct {
	moonDraft
	Digest string `json:"digest"`
}

func (s *moonStudio) api() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /moon/api/drafts", s.listDrafts)
	mux.HandleFunc("PUT /moon/api/drafts", s.saveDraft)
	mux.HandleFunc("POST /moon/api/preview", s.previewDraft)
	mux.HandleFunc("POST /moon/api/publish", s.publishDraft)
	mux.HandleFunc("GET /moon/api/artifacts/{name}", s.getArtifact)
	mux.HandleFunc("GET /moon/api/connection", s.connectionStatus)
	mux.HandleFunc("POST /moon/api/connection", s.connectPlanet)
	mux.HandleFunc("DELETE /moon/api/connection", s.disconnectPlanet)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if _, err := moonVerifier(s.admin).Verify(r.Context(), key); !bearer || err != nil {
			moonError(w, http.StatusUnauthorized, "Enter the Moon admin key.")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func moonJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func moonError(w http.ResponseWriter, status int, text string) {
	moonJSON(w, status, map[string]string{"error": text})
}

func moonDecode(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 48<<10)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(value) != nil || dec.Decode(new(any)) != io.EOF {
		moonError(w, http.StatusBadRequest, "Invalid JSON.")
		return false
	}
	return true
}

func (d moonDraft) valid() bool {
	return isValidSlug(d.Name) && d.Name != "echo" && strings.TrimSpace(d.Description) != "" &&
		len(d.Description) <= 500 && strings.TrimSpace(d.Prompt) != "" && len(d.Prompt) <= 24<<10
}

func (s *moonStudio) listDrafts(w http.ResponseWriter, r *http.Request) {
	drafts, err := s.db.List(r.Context(), "moon.drafts", nil)
	if err != nil {
		moonError(w, http.StatusInternalServerError, "Cannot read drafts.")
		return
	}
	publications, err := s.db.List(r.Context(), "moon.published", nil)
	if err != nil {
		moonError(w, http.StatusInternalServerError, "Cannot read published agents.")
		return
	}
	moonJSON(w, http.StatusOK, map[string][]json.RawMessage{
		"drafts": moonRecords(drafts), "published": moonRecords(publications),
	})
}

func moonRecords(pairs []store.Pair) []json.RawMessage {
	values := make([]json.RawMessage, 0, len(pairs))
	for _, p := range pairs {
		values = append(values, json.RawMessage(p.Value))
	}
	return values
}

func (s *moonStudio) saveDraft(w http.ResponseWriter, r *http.Request) {
	var d moonDraft
	if !moonDecode(w, r, &d) {
		return
	}
	if !d.valid() {
		moonError(w, http.StatusBadRequest, "Use a unique lowercase agent name, a description and a system prompt.")
		return
	}
	raw, _ := json.Marshal(d)
	if err := s.db.Put(r.Context(), "moon.drafts", []byte(d.Name), raw); err != nil {
		moonError(w, http.StatusInternalServerError, "Cannot save the draft.")
		return
	}
	moonJSON(w, http.StatusOK, d)
}

func moonManifest(d moonDraft) *soyapack.Manifest {
	return &soyapack.Manifest{
		SpecVersion: "soyapack.v0", Kind: "Agent", Name: d.Name, Version: "0.1.0",
		Description: d.Description, Authors: []soyapack.Author{{Name: "Moon owner"}}, License: "UNLICENSED",
		Runtime:     soyapack.RuntimeCompat{Compat: ">=0.1.0 <0.2.0"},
		Determinism: "read-only", Entry: "prompt.md",
		Expose: &soyapack.Expose{OpenAICompat: "chat", VirtualModelID: "soya:" + d.Name},
	}
}

func writeMoonPack(d moonDraft, dir string) error {
	manifest := moonManifest(d)
	if err := soyapack.Validate(manifest); err != nil {
		return err
	}
	raw, err := yaml.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "soyapack.yaml"), raw, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "prompt.md"), []byte(d.Prompt), 0o600)
}

func (s *moonStudio) previewDraft(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Draft   moonDraft `json:"draft"`
		Message string    `json:"message"`
	}
	if !moonDecode(w, r, &input) {
		return
	}
	if !input.Draft.valid() || strings.TrimSpace(input.Message) == "" || len(input.Message) > 8<<10 {
		moonError(w, http.StatusBadRequest, "Enter a valid draft and a test message.")
		return
	}
	if !llmcall.LoadConfigFromEnv().Configured() {
		moonError(w, http.StatusUnprocessableEntity, "Configure a model provider on the Mac mini and restart Moon before running a draft.")
		return
	}
	dir, err := os.MkdirTemp(s.dir, ".preview-*")
	if err != nil {
		moonError(w, http.StatusInternalServerError, "Cannot create a preview.")
		return
	}
	defer os.RemoveAll(dir)
	k := kernel.New()
	if err := writeMoonPack(input.Draft, dir); err != nil {
		moonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := k.RegisterFromPack(moonManifest(input.Draft), dir); err != nil {
		moonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	body, _ := json.Marshal(map[string]any{
		"model": "soya:" + input.Draft.Name, "max_tokens": 512,
		"messages": []map[string]string{{"role": "user", "content": input.Message}},
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)).WithContext(r.Context())
	request.Header.Set("Authorization", "Bearer "+s.admin)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	openaicompat.NewServer(k, moonVerifier(s.admin)).Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		moonError(w, http.StatusBadGateway, "The model provider could not complete the preview.")
		return
	}
	var output struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(response.Body.Bytes(), &output) != nil || len(output.Choices) == 0 ||
		strings.TrimSpace(output.Choices[0].Message.Content) == "" {
		moonError(w, http.StatusBadGateway, "The model provider returned no text.")
		return
	}
	moonJSON(w, http.StatusOK, map[string]string{"content": output.Choices[0].Message.Content})
}

func (s *moonStudio) publicationDir(p moonPublication) (string, error) {
	dir := filepath.Join(s.dir, "published", p.Digest)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	if _, err := os.Stat(dir); err == nil {
		return dir, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	staging, err := os.MkdirTemp(filepath.Dir(dir), ".publish-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	if err := writeMoonPack(p.moonDraft, staging); err != nil {
		return "", err
	}
	if err := os.Rename(staging, dir); err != nil {
		return "", err
	}
	return dir, nil
}

func (s *moonStudio) publishDraft(w http.ResponseWriter, r *http.Request) {
	var d moonDraft
	if !moonDecode(w, r, &d) {
		return
	}
	if !d.valid() {
		moonError(w, http.StatusBadRequest, "Enter a valid draft.")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.publish(r.Context(), d)
	if err != nil {
		moonError(w, http.StatusUnprocessableEntity, "Unable to publish the SoyaPack.")
		return
	}
	moonJSON(w, http.StatusCreated, p)
}

func (s *moonStudio) publish(ctx context.Context, d moonDraft) (moonPublication, error) {
	raw, _ := json.Marshal(d)
	sum := sha256.Sum256(raw)
	p := moonPublication{moonDraft: d, Digest: hex.EncodeToString(sum[:])}
	dir, err := s.publicationDir(p)
	if err != nil {
		return p, err
	}
	archive, err := os.CreateTemp(s.dir, ".pack-*.spk")
	if err != nil {
		return p, err
	}
	path := archive.Name()
	defer os.Remove(path)
	if err := archive.Close(); err != nil {
		return p, err
	}
	if _, _, err := buildSPK(dir, path); err != nil {
		return p, err
	}
	file, err := filesystem.NewFileFromPath(path)
	if err != nil {
		return p, err
	}
	files, err := s.db.app.NewFilesystem()
	if err != nil {
		return p, err
	}
	defer files.Close()
	if err := files.UploadFile(file, "packs/"+p.Digest+".spk"); err != nil {
		return p, err
	}
	if err := s.kernel.RegisterFromPack(moonManifest(d), dir); err != nil {
		return p, err
	}
	body, _ := json.Marshal(p)
	return p, s.db.Put(ctx, "moon.published", []byte(d.Name), body)
}

func (s *moonStudio) restore(ctx context.Context) error {
	pairs, err := s.db.List(ctx, "moon.published", nil)
	if err != nil {
		return err
	}
	for _, pair := range pairs {
		var p moonPublication
		if err := json.Unmarshal(pair.Value, &p); err != nil {
			return err
		}
		dir, err := s.publicationDir(p)
		if err != nil {
			return err
		}
		if err := s.kernel.RegisterFromPack(moonManifest(p.moonDraft), dir); err != nil {
			return fmt.Errorf("restore agent %s: %w", p.Name, err)
		}
	}
	return nil
}

func (s *moonStudio) getArtifact(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	raw, err := s.db.Get(r.Context(), "moon.published", []byte(name))
	if errors.Is(err, store.ErrNotFound) {
		moonError(w, http.StatusNotFound, "No published SoyaPack by that name.")
		return
	}
	var p moonPublication
	if err != nil || json.Unmarshal(raw, &p) != nil {
		moonError(w, http.StatusInternalServerError, "Cannot read the publication.")
		return
	}
	files, err := s.db.app.NewFilesystem()
	if err != nil {
		moonError(w, http.StatusInternalServerError, "Cannot open file storage.")
		return
	}
	defer files.Close()
	file, err := files.GetFile("packs/" + p.Digest + ".spk")
	if err != nil {
		moonError(w, http.StatusInternalServerError, "Cannot read the SoyaPack.")
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", p.Name+".spk"))
	_, _ = io.Copy(w, file)
}
