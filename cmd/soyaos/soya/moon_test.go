package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
