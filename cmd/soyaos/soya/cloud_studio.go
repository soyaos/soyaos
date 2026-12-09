package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

func cmdCloudStudio(args []string) error {
	if len(args) > 0 && args[0] == "sign-source" {
		return cmdSignStudioSource(args[1:])
	}
	if len(args) == 0 {
		return errors.New("usage: soya studio projects | save-draft | sign-source | source-generate | source-operation")
	}
	if args[0] != "projects" && args[0] != "save-draft" && args[0] != "source-generate" && args[0] != "source-operation" {
		return fmt.Errorf("unknown Studio command %q", args[0])
	}
	flags := flag.NewFlagSet("studio "+args[0], flag.ContinueOnError)
	project := flags.String("project", "", "Cloud Studio project ID (defaults to your personal project)")
	staging := flags.Bool("staging", false, "Use the staging Studio and its API key")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	var body = []byte("{}")
	switch args[0] {
	case "projects":
		if flags.NArg() != 0 {
			return errors.New("usage: soya studio projects")
		}
	case "save-draft", "source-generate", "source-operation":
		if flags.NArg() != 1 {
			return fmt.Errorf("usage: soya studio %s [--project ID] FILE", args[0])
		}
		file, err := os.Open(flags.Arg(0))
		if err != nil {
			return err
		}
		defer file.Close()
		limit := int64(128 << 10)
		if args[0] == "source-operation" {
			limit = 460 << 10
		}
		body, err = io.ReadAll(io.LimitReader(file, limit+1))
		if err != nil {
			return err
		}
		if int64(len(body)) > limit {
			return fmt.Errorf("request JSON exceeds %d KiB", limit>>10)
		}
	}
	key := os.Getenv("SOYA_STUDIO_KEY")
	if key == "" {
		return errors.New("set SOYA_STUDIO_KEY to a Studio CLI key created in Cloud Studio")
	}
	base := moonPlanet
	if *staging {
		base = "https://developer-staging.soyaos.ai/moon/v1"
	}
	endpoint := base + "/" + args[0]
	if *project != "" {
		endpoint += "?project=" + url.QueryEscape(*project)
	}
	timeout := 15 * time.Second
	if args[0] == "source-generate" || args[0] == "source-operation" {
		timeout = 260 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("Studio request failed (%d): %s", response.StatusCode, detail)
	}
	_, err = io.Copy(os.Stdout, response.Body)
	return err
}
