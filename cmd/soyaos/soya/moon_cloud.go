package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/soyaos/soyaos/pkg/store"
)

const moonPlanet = "https://developer.soyaos.ai/moon/v1"

type moonPairing struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

type moonCommand struct {
	ID      string          `json:"id"`
	Action  string          `json:"action"`
	Body    json.RawMessage `json:"body"`
	Project string          `json:"project"`
	Stream  bool            `json:"stream"`
}

type moonLink struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	pairing moonPairing
	online  bool
}

func (s *moonStudio) startConnector(ctx context.Context) error {
	s.link.ctx = ctx
	raw, err := s.db.Get(ctx, "moon", []byte("pairing"))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var pairing moonPairing
	if err := json.Unmarshal(raw, &pairing); err != nil {
		return err
	}
	s.beginConnector(pairing)
	return nil
}

// beginConnector is called while the link mutex is held or before serving.
func (s *moonStudio) beginConnector(pairing moonPairing) {
	ctx, cancel := context.WithCancel(s.link.ctx)
	s.link.cancel, s.link.pairing = cancel, pairing
	done := make(chan struct{})
	s.link.done = done
	go func() {
		defer close(done)
		s.pollPlanet(ctx, pairing)
	}()
}

func (s *moonStudio) closeConnector() {
	s.link.mu.Lock()
	stop, done := s.link.cancel, s.link.done
	s.link.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
}

func (s *moonStudio) connectionStatus(w http.ResponseWriter, _ *http.Request) {
	s.link.mu.Lock()
	defer s.link.mu.Unlock()
	moonJSON(w, http.StatusOK, map[string]any{"id": s.link.pairing.ID, "online": s.link.online})
}

func (s *moonStudio) connectPlanet(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Code string `json:"code"`
	}
	if !moonDecode(w, r, &input) {
		return
	}
	input.Code = strings.TrimSpace(input.Code)
	if len(input.Code) != 32 {
		moonError(w, http.StatusBadRequest, "Paste the one-time code from Cloud Studio.")
		return
	}
	s.link.mu.Lock()
	defer s.link.mu.Unlock()
	if s.link.pairing.ID != "" {
		moonError(w, http.StatusConflict, "Disconnect this Moon before pairing again.")
		return
	}
	var pairing moonPairing
	if err := planetRequest(r.Context(), "/pair", "", input, &pairing); err != nil {
		moonError(w, http.StatusBadGateway, "Unable to pair. Check the code and try again.")
		return
	}
	if pairing.ID == "" || pairing.Token == "" {
		moonError(w, http.StatusBadGateway, "Cloud returned an invalid pairing.")
		return
	}
	body, _ := json.Marshal(pairing)
	if err := s.db.Put(r.Context(), "moon", []byte("pairing"), body); err != nil {
		_ = planetRequest(r.Context(), "/unlink", pairing.Token, nil, nil)
		moonError(w, http.StatusInternalServerError, "Cannot store the Moon credentials.")
		return
	}
	s.beginConnector(pairing)
	moonJSON(w, http.StatusCreated, map[string]string{"id": pairing.ID})
}

func (s *moonStudio) disconnectPlanet(w http.ResponseWriter, r *http.Request) {
	s.link.mu.Lock()
	defer s.link.mu.Unlock()
	if s.link.pairing.ID != "" {
		if err := planetRequest(r.Context(), "/unlink", s.link.pairing.Token, nil, nil); err != nil {
			moonError(w, http.StatusBadGateway, "Unable to disconnect from Cloud.")
			return
		}
		if err := s.db.Delete(r.Context(), "moon", []byte("pairing")); err != nil {
			moonError(w, http.StatusInternalServerError, "Cannot clear the Moon credentials.")
			return
		}
		s.link.cancel()
		s.link.pairing = moonPairing{}
		s.link.online = false
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *moonStudio) pollPlanet(ctx context.Context, pairing moonPairing) {
	for ctx.Err() == nil {
		var cmd moonCommand
		err := planetRequest(ctx, "/pull", pairing.Token, nil, &cmd)
		s.link.mu.Lock()
		if s.link.pairing.ID == pairing.ID {
			s.link.online = err == nil && ctx.Err() == nil
		}
		s.link.mu.Unlock()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(4 * time.Second):
				continue
			}
		}
		if cmd.ID != "" {
			s.runPlanetCommand(ctx, pairing, cmd)
		}
	}
}

func (s *moonStudio) runPlanetCommand(ctx context.Context, pairing moonPairing, cmd moonCommand) {
	if cmd.Project != "" {
		if !moonProjectID.MatchString(cmd.Project) {
			return
		}
		ctx = context.WithValue(ctx, moonProjectKey{}, cmd.Project)
	}
	if cmd.Action == "studio-source" {
		requestCtx, cancel := context.WithTimeout(ctx, 225*time.Second)
		status, body := s.runStudioSourceCommand(requestCtx, cmd.Body)
		cancel()
		replyCtx, stop := context.WithTimeout(ctx, 8*time.Second)
		defer stop()
		_ = planetRequest(replyCtx, "/result", pairing.Token, map[string]any{"id": cmd.ID, "status": status, "body": body}, nil)
		return
	}
	if (cmd.Action == "preview" || cmd.Action == "agent-chat") && cmd.Stream {
		s.runPlanetPreview(ctx, pairing, cmd)
		return
	}
	method, path := "", ""
	switch cmd.Action {
	case "list":
		method, path = http.MethodGet, "/moon/api/drafts"
	case "save":
		method, path = http.MethodPut, "/moon/api/drafts"
	case "preview":
		method, path = http.MethodPost, "/moon/api/preview"
	case "publish":
		method, path = http.MethodPost, "/moon/api/publish"
	default:
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	req := httptest.NewRequest(method, path, bytes.NewReader(cmd.Body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+s.admin)
	rec := httptest.NewRecorder()
	s.api().ServeHTTP(rec, req)
	body := json.RawMessage(rec.Body.Bytes())
	if len(body) > 512<<10 || !json.Valid(body) {
		body = json.RawMessage(`{"error":"Invalid or oversized Moon response."}`)
		rec.Code = http.StatusBadGateway
	}
	_ = planetRequest(ctx, "/result", pairing.Token, struct {
		ID     string          `json:"id"`
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}{cmd.ID, rec.Code, body}, nil)
}

func planetRequest(ctx context.Context, path, token string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, moonPlanet+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if path == "/pull" {
		req.Header.Set("X-Soya-Moon-Preview", "sse")
		req.Header.Set("X-Soya-Moon-Projects", "v1")
		req.Header.Set("X-Soya-Moon-Agent-Chat", "v1")
		req.Header.Set("X-Soya-Moon-Studio-Source", "v1")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("Cloud response returned %d", response.StatusCode)
	}
	if out == nil || response.StatusCode == http.StatusNoContent {
		_, err := io.Copy(io.Discard, io.LimitReader(response.Body, 1024))
		return err
	}
	return json.NewDecoder(io.LimitReader(response.Body, 512<<10)).Decode(out)
}
