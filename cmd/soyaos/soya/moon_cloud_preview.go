package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// The first chunk is forwarded immediately. Subsequent chunks share short
// batches to avoid an Internet round trip for every model token.
func (s *moonStudio) runPlanetPreview(parent context.Context, pairing moonPairing, cmd moonCommand) {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	generate := func(ctx context.Context, emit func(string) error) *moonPreviewError {
		if cmd.Action == "agent-chat" {
			var input moonAgentChatInput
			if json.Unmarshal(cmd.Body, &input) != nil {
				return &moonPreviewError{http.StatusBadRequest, "Invalid Agent Chat input."}
			}
			return s.runAgentChat(ctx, input, emit)
		}
		var input moonPreviewInput
		if json.Unmarshal(cmd.Body, &input) != nil {
			return &moonPreviewError{http.StatusBadRequest, "Invalid preview input."}
		}
		return s.runPreview(ctx, input, emit)
	}
	status := http.StatusOK
	response := map[string]string{}
	if failure := relayMoonStream(ctx, pairing.Token, cmd.ID, generate); failure != nil {
		status = failure.status
		response["error"] = failure.message
	}
	replyCtx, stop := context.WithTimeout(parent, 4*time.Second)
	defer stop()
	_ = planetRequest(replyCtx, "/result", pairing.Token, map[string]any{
		"id": cmd.ID, "status": status, "body": response,
	}, nil)
}

func relayMoonStream(ctx context.Context, token, id string, generate func(context.Context, func(string) error) *moonPreviewError) *moonPreviewError {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	chunks := make(chan string, 16)
	result := make(chan *moonPreviewError, 1)
	go func() {
		defer close(chunks)
		result <- generate(ctx, func(text string) error {
			select {
			case chunks <- text:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()

	ticker := time.NewTicker(75 * time.Millisecond)
	defer ticker.Stop()
	var pending strings.Builder
	flush := func() bool {
		text := pending.String()
		pending.Reset()
		for len(text) > 0 {
			size := min(len(text), 24<<10)
			for size < len(text) && !utf8.RuneStart(text[size]) {
				size--
			}
			requestCtx, stop := context.WithTimeout(ctx, 4*time.Second)
			err := planetRequest(requestCtx, "/delta", token, map[string]string{"id": id, "content": text[:size]}, nil)
			stop()
			if err != nil {
				return false
			}
			text = text[size:]
		}
		return true
	}

	first := true
	deliveryFailure := &moonPreviewError{http.StatusBadGateway, "Could not deliver the preview output."}
	for {
		select {
		case <-ctx.Done():
			return &moonPreviewError{http.StatusGatewayTimeout, "Moon did not finish the preview in time."}
		case text, ok := <-chunks:
			if !ok {
				if !flush() {
					return deliveryFailure
				}
				return <-result
			}
			pending.WriteString(text)
			if (first || pending.Len() >= 24<<10) && !flush() {
				return deliveryFailure
			}
			first = false
		case <-ticker.C:
			if !flush() {
				return deliveryFailure
			}
		}
	}
}
