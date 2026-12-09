package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/soyaos/soyaos/pkg/kernel"
	"github.com/soyaos/soyaos/pkg/llmcall"
)

type moonPreviewInput struct {
	Draft   moonDraft `json:"draft"`
	Message string    `json:"message"`
}

type moonPreviewError struct {
	status  int
	message string
}

func (s *moonStudio) previewDraft(w http.ResponseWriter, r *http.Request) {
	var input moonPreviewInput
	if !moonDecode(w, r, &input) {
		return
	}

	if r.Header.Get("Accept") != "text/event-stream" {
		var content strings.Builder
		if failure := s.runPreview(r.Context(), input, func(delta string) error {
			content.WriteString(delta)
			return nil
		}); failure != nil {
			moonError(w, failure.status, failure.message)
			return
		}
		moonJSON(w, http.StatusOK, map[string]string{"content": content.String()})
		return
	}

	controller := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store, no-transform")
	emit := func(event string, data any) error {
		body, err := json.Marshal(data)
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, body); err != nil {
			return err
		}
		return controller.Flush()
	}
	if emit("ready", struct{}{}) != nil {
		return
	}
	failure := s.runPreview(r.Context(), input, func(delta string) error {
		return emit("delta", map[string]string{"content": delta})
	})
	if failure != nil {
		_ = emit("error", map[string]any{"status": failure.status, "error": failure.message})
		return
	}
	_ = emit("done", struct{}{})
}

func (s *moonStudio) runPreview(ctx context.Context, input moonPreviewInput, emit func(string) error) *moonPreviewError {
	return s.runMoonConversation(ctx, input, nil, emit)
}

func (s *moonStudio) runMoonConversation(ctx context.Context, input moonPreviewInput, history []llmcall.Message, emit func(string) error) *moonPreviewError {
	if !input.Draft.valid() || strings.TrimSpace(input.Message) == "" || len(input.Message) > 8<<10 {
		return &moonPreviewError{http.StatusBadRequest, "Enter a valid draft and a test message."}
	}
	if !llmcall.LoadConfigFromEnv().Configured() {
		return &moonPreviewError{http.StatusUnprocessableEntity, "Configure a model provider on the Mac mini and restart Moon before running a draft."}
	}
	dir, err := os.MkdirTemp(s.dir, ".preview-*")
	if err != nil {
		return &moonPreviewError{http.StatusInternalServerError, "Cannot create a preview."}
	}
	defer os.RemoveAll(dir)

	k := kernel.New()
	if err := writeMoonPack(input.Draft, dir); err != nil {
		return &moonPreviewError{http.StatusUnprocessableEntity, err.Error()}
	}
	if err := k.RegisterFromPack(moonManifest(input.Draft), dir); err != nil {
		return &moonPreviewError{http.StatusUnprocessableEntity, err.Error()}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	id, _ := moonVerifier(s.admin).Verify(ctx, s.admin)
	chunks := make(chan llmcall.Chunk, 8)
	result := make(chan error, 1)
	go func() {
		defer close(chunks)
		result <- k.ChatCompletionStream(ctx, id, llmcall.Request{
			Model:    "soya:" + input.Draft.Name,
			Messages: append(history, llmcall.Message{Role: "user", Content: input.Message}),
			Stream:   true, MaxTokens: 512,
		}, chunks)
	}()

	hasText := false
	var failure *moonPreviewError
	bytes := 0
	for chunk := range chunks {
		if failure != nil || chunk.Done || chunk.Delta == "" {
			continue
		}
		bytes += len(chunk.Delta)
		if bytes > 128<<10 {
			failure = &moonPreviewError{http.StatusRequestEntityTooLarge, "Moon preview output is too large."}
			cancel()
			continue
		}
		if err := emit(chunk.Delta); err != nil {
			failure = &moonPreviewError{http.StatusBadGateway, "Could not deliver the preview output."}
			cancel()
			continue
		}
		hasText = hasText || strings.TrimSpace(chunk.Delta) != ""
	}
	err = <-result
	if failure != nil {
		return failure
	}
	if err != nil || ctx.Err() != nil {
		return &moonPreviewError{http.StatusBadGateway, "The model provider could not complete the preview."}
	}
	if !hasText {
		return &moonPreviewError{http.StatusBadGateway, "The model provider returned no text."}
	}
	return nil
}
