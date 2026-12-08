package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/soyaos/soyaos/pkg/kernel"
)

func TestMoonPublishesAndRestoresPack(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := openMoonStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	admin, err := moonAdminKey(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	s := &moonStudio{db: db, kernel: kernel.New(), admin: admin, dir: dir}
	draft := moonDraft{Name: "test-moon", Description: "A test agent", Prompt: "Reply in a short sentence."}
	raw, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	request := func(api http.Handler, method, host, path, token string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(string(raw)))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		return w
	}
	handler := s.handler()
	if got := request(handler, "GET", "untrusted.example", "/moon/api/drafts", admin); got.Code != 400 {
		t.Fatalf("unexpected host status: %d", got.Code)
	}
	if got := request(handler, "PUT", "localhost", "/moon/api/drafts", "sk-soya-dev-local"); got.Code != 401 {
		t.Fatalf("development key accepted: %d", got.Code)
	}
	if got := request(handler, "PUT", "localhost", "/moon/api/drafts", admin); got.Code != 200 {
		t.Fatal(got.Body.String())
	}
	if got := request(handler, "POST", "localhost", "/moon/api/publish", admin); got.Code != 201 {
		t.Fatal(got.Body.String())
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	restored, err := openMoonStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	s = &moonStudio{db: restored, kernel: kernel.New(), admin: admin, dir: dir}
	if err := s.restore(ctx); err != nil {
		t.Fatal(err)
	}
	if len(s.kernel.List()) != 1 {
		t.Fatal("published agent was not restored")
	}
	if got := request(s.handler(), "GET", "localhost", "/moon/api/artifacts/test-moon", admin); got.Code != 200 || got.Body.Len() < 32 || got.Body.Bytes()[0] != 0x1f {
		t.Fatalf("pack download status %d", got.Code)
	}
}

func TestMoonPreviewUsesConfiguredModel(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(body), "Reply briefly.") {
			t.Error("upstream did not receive draft prompt")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"preview verified\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()
	t.Setenv("SOYA_MODEL_API_KEY", "test-provider")
	t.Setenv("SOYA_MODEL_BASE_URL", provider.URL)
	t.Setenv("SOYA_MODEL_DEFAULT", "test-model")
	s := &moonStudio{admin: "sk-soya-test", dir: t.TempDir()}
	req := httptest.NewRequest(http.MethodPost, "/moon/api/preview", strings.NewReader(`{"draft":{"name":"moon-preview","description":"test draft","prompt":"Reply briefly."},"message":"hello"}`))
	req.Header.Set("Authorization", "Bearer "+s.admin)
	response := httptest.NewRecorder()
	s.api().ServeHTTP(response, req)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "preview verified") {
		t.Fatalf("preview failed: %d %s", response.Code, response.Body.String())
	}
}

func TestMoonPreviewStreamsBeforeProviderFinishes(t *testing.T) {
	release := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmtFrame := func(text string) {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\""+text+"\"}}]}\n\n")
			w.(http.Flusher).Flush()
		}
		fmtFrame("第一段")
		select {
		case <-release:
			fmtFrame("第二段")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case <-r.Context().Done():
		}
	}))
	defer provider.Close()
	t.Setenv("SOYA_MODEL_API_KEY", "test-provider")
	t.Setenv("SOYA_MODEL_BASE_URL", provider.URL)
	t.Setenv("SOYA_MODEL_DEFAULT", "test-model")
	s := &moonStudio{admin: "sk-soya-test", dir: t.TempDir()}
	studio := httptest.NewServer(s.api())
	defer studio.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, studio.URL+"/moon/api/preview", strings.NewReader(
		`{"draft":{"name":"moon-preview","description":"test draft","prompt":"Reply briefly."},"message":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.admin)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := studio.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE response %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(resp.Body)
	for _, want := range []string{"event: ready\n", "data: {}\n", "\n", "event: delta\n", "data: {\"content\":\"第一段\"}\n"} {
		got, err := reader.ReadString('\n')
		if err != nil || got != want {
			t.Fatalf("received %q (%v), expected %q before releasing the provider", got, err, want)
		}
	}
	close(release)
	remaining, err := io.ReadAll(reader)
	if err != nil || !strings.Contains(string(remaining), "第二段") || !strings.Contains(string(remaining), "event: done") {
		t.Fatalf("preview tail %q, err %v", remaining, err)
	}
}

func TestMoonProjectPublicationsWithSameNameRemainSeparateAfterRestore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := openMoonStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	studio := &moonStudio{db: db, kernel: kernel.New(), dir: dir, admin: "test-admin"}
	projects := []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"}
	draft := moonDraft{Name: "same-agent", Description: "Agent", Prompt: "First project prompt."}
	var publications []moonPublication
	for _, project := range projects {
		scoped := context.WithValue(ctx, moonProjectKey{}, project)
		publication, err := studio.publish(scoped, draft)
		if err != nil {
			t.Fatal(err)
		}
		publications = append(publications, publication)
		draft.Prompt = "Second project prompt."
	}
	if publications[0].Digest == publications[1].Digest {
		t.Fatal("projects shared an artifact digest")
	}
	studio.kernel = kernel.New()
	if err := studio.restore(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(studio.kernel.List()); got != 2 {
		t.Fatalf("restored %d agents, want 2", got)
	}
	for i, project := range projects {
		request := httptest.NewRequest(http.MethodGet, "/moon/api/drafts", nil)
		request.Header.Set("Authorization", "Bearer "+studio.admin)
		response := httptest.NewRecorder()
		studio.api().ServeHTTP(response, request.WithContext(context.WithValue(ctx, moonProjectKey{}, project)))
		var result struct {
			Published []moonPublication
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Published) != 1 || result.Published[0] != publications[i] {
			t.Fatalf("unexpected publications: %+v", result.Published)
		}
	}
}
