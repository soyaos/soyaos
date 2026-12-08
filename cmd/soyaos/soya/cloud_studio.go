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
	if len(args) == 0 || (args[0] != "projects" && args[0] != "save-draft") {
		return errors.New("usage: soya studio projects | soya studio save-draft [--project ID] FILE")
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
	case "save-draft":
		if flags.NArg() != 1 {
			return errors.New("usage: soya studio save-draft [--project ID] FILE")
		}
		file, err := os.Open(flags.Arg(0))
		if err != nil {
			return err
		}
		defer file.Close()
		body, err = io.ReadAll(io.LimitReader(file, (128<<10)+1))
		if err != nil {
			return err
		}
		if len(body) > 128<<10 {
			return errors.New("draft JSON exceeds 128 KiB")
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
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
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
