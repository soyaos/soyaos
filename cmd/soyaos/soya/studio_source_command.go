package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/soyaos/soyaos/pkg/store"
)

type studioSourceCommand struct {
	Project  string `json:"project"`
	Agent    string `json:"agent"`
	Mode     string `json:"mode"`
	Pack     []byte `json:"pack"`
	Sample   string `json:"sample"`
	Expected string `json:"expected"`
	Digest   string `json:"digest"`
	Base     string `json:"base"`
	Reason   string `json:"reason"`
}

func (s *moonStudio) runStudioSourceCommand(ctx context.Context, body []byte) (int, any) {
	reject := func(status int, message string) (int, any) {
		return status, map[string]string{"error": message}
	}
	var input studioSourceCommand
	if json.Unmarshal(body, &input) != nil || !moonProjectID.MatchString(input.Project) ||
		!isValidSlug(input.Agent) || input.Agent == "echo" ||
		(moonProject(ctx) != "" && moonProject(ctx) != input.Project) {
		return reject(400, "Invalid source Agent target.")
	}
	if s.sources == nil {
		return reject(503, "Source authoring is unavailable.")
	}
	key := input.Project + "/" + input.Agent
	current := s.sources.current(key)
	switch input.Mode {
	case "status":
		return 200, current.release
	case "revision-context":
		if input.Reason != "failure" && input.Reason != "request" {
			return reject(400, "Choose a failure or a new request.")
		}
		schedule := current.schedule
		kind := "source"
		if current.kernel == nil {
			if s.nativeSchedule == nil || s.nativeSchedule.spec.ChatProject != input.Project ||
				s.nativeSchedule.spec.Name != input.Agent {
				return reject(404, "No published source or bound native schedule was found.")
			}
			schedule = s.nativeSchedule
			kind = "native"
		}
		if input.Reason == "failure" && (schedule == nil || !schedule.repeatedChatFailure()) {
			return reject(409, "The latest failures have not repeated. Check the run history or request a specific change.")
		}
		diagnostics := json.RawMessage(`{"runs":[]}`)
		if schedule != nil {
			diagnostics = json.RawMessage(schedule.chatStatus())
		}
		return 200, map[string]any{"kind": kind, "digest": current.release.Digest, "diagnostics": diagnostics}
	case "validate":
		manifest, err := studioSourceManifest(input.Pack, input.Agent)
		if err != nil {
			return reject(422, err.Error())
		}
		at, zone, err := studioSourceSchedule(manifest)
		if err != nil {
			return reject(422, err.Error())
		}
		return 200, map[string]string{"agent": manifest.Name, "version": manifest.Version, "at": at, "time_zone": zone, "profile": manifest.Source.Profile}
	case "review":
		if !studioSourceDigest.MatchString(input.Digest) {
			return reject(400, "A source package digest is required.")
		}
		data, err := os.ReadFile(filepath.Join(s.sources.dir, key, input.Digest, "trial.json"))
		var result studioSourceCandidate
		if err != nil || json.Unmarshal(data, &result) != nil || result.Digest != input.Digest {
			return reject(404, "No trial result is available for that package.")
		}
		return 200, result
	case "trial":
		if len(input.Pack) == 0 || len(input.Pack) > studioSourceArchiveLimit ||
			len(input.Sample) > 8192 || len(input.Expected) > 8192 || input.Expected == "" {
			return reject(400, "A signed source pack and expected fixture result are required.")
		}
		if s.nativeSchedule != nil && s.nativeSchedule.spec.ChatProject == input.Project &&
			s.nativeSchedule.spec.Name == input.Agent {
			return reject(409, "This Agent identifier is already used by a local native schedule.")
		}
		namespace, prefix := moonRecordScope(ctx, "published")
		if _, err := s.db.Get(ctx, namespace, []byte(prefix+input.Agent)); !errors.Is(err, store.ErrNotFound) {
			return reject(409, "This Agent identifier is unavailable for source publication.")
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(input.Pack))
		if digest == current.release.Digest || digest == current.release.Previous {
			return reject(409, "This source package is already part of the release history.")
		}
		result, err := s.sources.trial(ctx, key, input.Agent, input.Pack, input.Sample, input.Expected, digest)
		if err != nil {
			return reject(422, err.Error())
		}
		return 200, result
	case "download":
		digest := input.Digest
		if digest == "" {
			digest = current.release.Digest
		}
		if !studioSourceDigest.MatchString(digest) {
			return reject(404, "A source package is unavailable.")
		}
		pack, err := os.ReadFile(filepath.Join(s.sources.dir, key, digest, "source.spk"))
		if err != nil || len(pack) > studioSourceArchiveLimit || fmt.Sprintf("%x", sha256.Sum256(pack)) != digest {
			return reject(404, "A source package is unavailable.")
		}
		return 200, map[string][]byte{"pack": pack}
	case "publish", "rollback":
		if s.nativeSchedule != nil && s.nativeSchedule.spec.ChatProject == input.Project &&
			s.nativeSchedule.spec.Name == input.Agent {
			return reject(409, "The native Agent is deployed and reviewed on its Moon.")
		}
		if !studioSourceDigest.MatchString(input.Digest) ||
			(input.Base != "" && !studioSourceDigest.MatchString(input.Base)) {
			return reject(400, "A reviewed source package digest is required.")
		}
		release, err := s.sources.switchRelease(ctx, key, input.Digest, input.Base, input.Mode == "rollback")
		if err != nil {
			return reject(409, err.Error())
		}
		return http.StatusOK, release
	default:
		return reject(400, "Unknown source authoring action.")
	}
}
