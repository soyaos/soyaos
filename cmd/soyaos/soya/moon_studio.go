package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/soyaos/soyaos/pkg/kernel"
	"github.com/soyaos/soyaos/pkg/soyapack"
	"github.com/soyaos/soyaos/pkg/store"
	"gopkg.in/yaml.v3"
)

type moonStudio struct {
	db             *moonStore
	kernel         *kernel.Kernel
	admin          string
	dir            string
	mu             sync.Mutex
	link           moonLink
	nativeSchedule *moonNativeSchedule
	production     *moonProductionStudio
	sources        *studioSources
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
	mux.HandleFunc("PATCH /moon/api/connection", s.setConnectionEnabled)
	mux.HandleFunc("DELETE /moon/api/connection", s.disconnectPlanet)
	if s.nativeSchedule != nil {
		mux.HandleFunc("GET /moon/api/native-schedule", s.nativeSchedule.readStatus)
		mux.HandleFunc("POST /moon/api/native-schedule/{action}", s.nativeSchedule.handleAction)
	}
	if s.production != nil {
		s.production.register(mux)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if _, err := moonVerifier(s.admin).Verify(r.Context(), key); !bearer || err != nil {
			moonError(w, http.StatusUnauthorized, "Enter the Moon admin key.")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *moonStudio) nativeTask() *moonNativeSchedule {
	if s.production != nil {
		if installed := s.production.current.Load(); installed != nil {
			return installed.schedule
		}
	}
	return s.nativeSchedule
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
	return moonDecodeLimit(w, r, value, 48<<10)
}

func moonDecodeLimit(w http.ResponseWriter, r *http.Request, value any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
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

type moonProjectKey struct{}

var moonProjectID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func moonProject(ctx context.Context) string {
	project, _ := ctx.Value(moonProjectKey{}).(string)
	return project
}

func moonRecordScope(ctx context.Context, collection string) (string, string) {
	if project := moonProject(ctx); project != "" {
		return "moon.project." + collection, project + "/"
	}
	return "moon." + collection, ""
}

func projectRuntimeDraft(project string, draft moonDraft) moonDraft {
	if project != "" {
		digest := sha256.Sum256([]byte(project + "/" + draft.Name))
		draft.Name = "project-" + hex.EncodeToString(digest[:19])
	}
	return draft
}

func (s *moonStudio) listDrafts(w http.ResponseWriter, r *http.Request) {
	draftsNS, prefix := moonRecordScope(r.Context(), "drafts")
	drafts, err := s.db.List(r.Context(), draftsNS, []byte(prefix))
	if err != nil {
		moonError(w, http.StatusInternalServerError, "Cannot read drafts.")
		return
	}
	publishedNS, prefix := moonRecordScope(r.Context(), "published")
	publications, err := s.db.List(r.Context(), publishedNS, []byte(prefix))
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
	namespace, prefix := moonRecordScope(r.Context(), "drafts")
	if err := s.db.Put(r.Context(), namespace, []byte(prefix+d.Name), raw); err != nil {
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
	runtimeDraft := projectRuntimeDraft(moonProject(ctx), d)
	raw, _ := json.Marshal(runtimeDraft)
	sum := sha256.Sum256(raw)
	p := moonPublication{moonDraft: d, Digest: hex.EncodeToString(sum[:])}
	dir, err := s.publicationDir(moonPublication{moonDraft: runtimeDraft, Digest: p.Digest})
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
	if err := s.kernel.RegisterFromPack(moonManifest(runtimeDraft), dir); err != nil {
		return p, err
	}
	body, _ := json.Marshal(p)
	namespace, prefix := moonRecordScope(ctx, "published")
	return p, s.db.Put(ctx, namespace, []byte(prefix+d.Name), body)
}

func (s *moonStudio) restore(ctx context.Context) error {
	for _, namespace := range []string{"moon.published", "moon.project.published"} {
		pairs, err := s.db.List(ctx, namespace, nil)
		if err != nil {
			return err
		}
		for _, pair := range pairs {
			var p moonPublication
			if err := json.Unmarshal(pair.Value, &p); err != nil {
				return err
			}
			if namespace == "moon.project.published" {
				project, _, _ := strings.Cut(string(pair.Key), "/")
				p.moonDraft = projectRuntimeDraft(project, p.moonDraft)
			}
			dir, err := s.publicationDir(p)
			if err != nil {
				return err
			}
			if err := s.kernel.RegisterFromPack(moonManifest(p.moonDraft), dir); err != nil {
				return fmt.Errorf("restore agent %s: %w", p.Name, err)
			}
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
