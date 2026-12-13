package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMoonRestoresPairingWithCloudPaused(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db, err := openMoonStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Put(ctx, "moon", []byte("pairing"), []byte(`{"id":"moon-test","token":"test-token"}`)); err != nil {
		t.Fatal(err)
	}
	studio := &moonStudio{db: db, admin: "test-admin"}
	if err := studio.startConnector(ctx, false); err != nil {
		t.Fatal(err)
	}
	request := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/moon/api/connection", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-admin")
		out := httptest.NewRecorder()
		studio.api().ServeHTTP(out, req)
		return out
	}
	status := request(http.MethodGet, "")
	if status.Code != http.StatusOK || status.Body.String() != "{\"enabled\":false,\"id\":\"moon-test\",\"online\":false}\n" {
		t.Fatalf("unexpected restored state: %d %s", status.Code, status.Body)
	}

	// Use a cancellable stand-in for the connection so the test makes no cloud requests.
	_, stop := context.WithCancel(ctx)
	defer stop()
	canceled := false
	studio.link.cancel = func() { canceled = true; stop() }
	studio.link.running = true
	if out := request(http.MethodPatch, `{"enabled":false}`); out.Code != http.StatusConflict || canceled {
		t.Fatalf("pause interrupted an active command: status=%d canceled=%v", out.Code, canceled)
	}
	studio.link.running = false
	if out := request(http.MethodPatch, `{"enabled":false}`); out.Code != http.StatusNoContent || !canceled {
		t.Fatalf("pause did not stop idle polling: status=%d canceled=%v", out.Code, canceled)
	}
	if studio.link.pairing.ID != "moon-test" || studio.link.cancel != nil {
		t.Fatal("pause must leave the pairing available for resume")
	}
}

func TestMoonRetryLimitCapsAtTwoMinutes(t *testing.T) {
	var limit time.Duration
	for _, seconds := range []int{4, 8, 16, 32, 64, 120, 120} {
		limit = nextMoonRetryLimit(limit)
		if limit != time.Duration(seconds)*time.Second {
			t.Fatalf("retry limit = %s, want %d seconds", limit, seconds)
		}
	}
}
