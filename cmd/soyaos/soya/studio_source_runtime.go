package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/soyaos/soyaos/pkg/auth"
	"github.com/soyaos/soyaos/pkg/control"
	"github.com/soyaos/soyaos/pkg/kernel"
	"github.com/soyaos/soyaos/pkg/llmcall"
	"github.com/soyaos/soyaos/pkg/soyapack"
	"github.com/soyaos/soyaos/pkg/store"
)

const sourceReleases = "moon.studio-source.releases"

var studioSourceDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

type studioSources struct {
	ctx context.Context
	db  store.Store
	dir string

	mu     sync.Mutex
	active map[string]activeStudioSource
}

type studioSourceRelease struct {
	Digest   string `json:"digest"`
	Previous string `json:"previous,omitempty"`
}

type studioSourceCandidate struct {
	studioSourceTrial
	Base     string `json:"base"`
	Agent    string `json:"agent"`
	Version  string `json:"version"`
	Expected string `json:"expected"`
	At       string `json:"at,omitempty"`
	TimeZone string `json:"time_zone,omitempty"`
}

type activeStudioSource struct {
	candidate studioSourceCandidate
	release   studioSourceRelease
	kernel    *kernel.Kernel
	schedule  *moonNativeSchedule
}

func openStudioSources(ctx context.Context, dir string, db store.Store) *studioSources {
	s := &studioSources{ctx: ctx, db: db, dir: dir, active: make(map[string]activeStudioSource)}
	records, err := db.List(ctx, sourceReleases, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Moon could not restore source Agent releases")
		return s
	}
	for _, record := range records {
		var release studioSourceRelease
		key := string(record.Key)
		project, agent, valid := strings.Cut(key, "/")
		if !valid || !moonProjectID.MatchString(project) || !isValidSlug(agent) ||
			json.Unmarshal(record.Value, &release) != nil || !studioSourceDigest.MatchString(release.Digest) {
			continue
		}
		active, err := s.load(key, release)
		if err == nil {
			s.mu.Lock()
			s.active[key] = active
			s.active[key], err = s.enableSchedule(key, active)
			s.mu.Unlock()
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Moon could not restore a source Agent release")
		}
	}
	return s
}

func (s *studioSources) close() {
	for _, active := range s.active {
		if active.schedule != nil {
			active.schedule.close()
		}
	}
}

func (s *studioSources) current(key string) activeStudioSource {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[key]
}

func (s *studioSources) trial(ctx context.Context, key, name string, pack []byte, sample, expected, digest string) (studioSourceCandidate, error) {
	manifest, err := studioSourceManifest(pack, name)
	if err != nil {
		return studioSourceCandidate{}, err
	}
	current := s.current(key)
	if base, exists := manifest.Extensions["x-studio-base"]; exists {
		if base, ok := base.(string); !ok || !studioSourceDigest.MatchString(base) || base != current.release.Digest {
			return studioSourceCandidate{}, errors.New("the source revision is based on another release")
		}
	}
	at, zone, err := studioSourceSchedule(manifest)
	if err != nil {
		return studioSourceCandidate{}, err
	}
	dir := filepath.Join(s.dir, key, digest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return studioSourceCandidate{}, err
	}
	trial, err := tryStudioSource(ctx, name, dir, pack, sample, expected)
	if err != nil {
		return studioSourceCandidate{}, err
	}
	candidate := studioSourceCandidate{
		Expected: expected, studioSourceTrial: trial, Base: current.release.Digest, Agent: name,
		Version: manifest.Version, At: at, TimeZone: zone,
	}
	// Keep the exact reviewed archive and its receipt tied to one build.
	if err := putStudioSourceFile(dir, "source.spk", pack); err != nil {
		return studioSourceCandidate{}, err
	}
	receipt, err := json.Marshal(candidate)
	if err != nil {
		return studioSourceCandidate{}, err
	}
	if err := putStudioSourceFile(dir, "trial.json", receipt); err != nil {
		return studioSourceCandidate{}, err
	}
	return candidate, nil
}

func (s *studioSources) load(key string, release studioSourceRelease) (activeStudioSource, error) {
	dir := filepath.Join(s.dir, key, release.Digest)
	record, err := os.ReadFile(filepath.Join(dir, "trial.json"))
	if err != nil {
		return activeStudioSource{}, errors.New("no trial result for this source package")
	}
	var candidate studioSourceCandidate
	if json.Unmarshal(record, &candidate) != nil || !candidate.Passed || candidate.Digest != release.Digest {
		return activeStudioSource{}, errors.New("the exact source package must pass its trial first")
	}
	runtime := kernel.New()
	runtime.SetScheduleHook(func(_ string, _ kernel.ScheduleSpec, _ func(context.Context)) error { return nil })
	if loaded, _ := control.RestoreSourceAgents(runtime, dir); loaded != 1 {
		return activeStudioSource{}, errors.New("the signed trial build is unavailable on this Moon")
	}
	return activeStudioSource{candidate: candidate, release: release, kernel: runtime}, nil
}

func (s *studioSources) enableSchedule(key string, source activeStudioSource) (activeStudioSource, error) {
	if source.candidate.At == "" {
		return source, nil
	}
	at, err := time.Parse("15:04", source.candidate.At)
	if err != nil {
		return source, err
	}
	zone, err := time.LoadLocation(source.candidate.TimeZone)
	if err != nil {
		return source, err
	}
	root := filepath.Join(s.dir, key)
	spec := moonNativeScheduleSpec{Name: "source:" + key, Time: source.candidate.At, TimeZone: source.candidate.TimeZone,
		Artifact: filepath.Join(root, "report.txt")}
	schedule, err := armMoonNativeSchedule(s.ctx, s.db, spec, at.Hour(), at.Minute(), zone,
		func(ctx context.Context, _ moonNativeJob) error {
			current := s.current(key)
			if current.kernel == nil {
				return errors.New("source release is unavailable")
			}
			result, err := current.kernel.ChatCompletion(ctx, auth.Identity{Subject: "system:studio-schedule"},
				llmcall.Request{Model: "soya:" + current.candidate.Agent})
			if err != nil {
				return err
			}
			return putStudioSourceFile(root, "report.txt", []byte(result.Content))
		})
	source.schedule = schedule
	return source, err
}

func (s *studioSources) switchRelease(ctx context.Context, key, digest, expectedBase string, rollback bool) (studioSourceRelease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.active[key]
	if current.release.Digest == digest {
		return current.release, nil
	}
	if current.release.Digest != expectedBase || (rollback && current.release.Previous != digest) {
		return studioSourceRelease{}, errors.New("the current release changed; review the changes again")
	}
	release := studioSourceRelease{Digest: digest, Previous: current.release.Digest}
	next, err := s.load(key, release)
	if err != nil {
		return studioSourceRelease{}, err
	}
	if !rollback && next.candidate.Base != expectedBase {
		return studioSourceRelease{}, errors.New("run the candidate trial against the current release before publishing")
	}
	if current.kernel != nil && (current.candidate.At != next.candidate.At || current.candidate.TimeZone != next.candidate.TimeZone) {
		return studioSourceRelease{}, errors.New("changing a published Agent's schedule requires a new Agent ID")
	}
	next.schedule = current.schedule
	if current.kernel == nil {
		next, err = s.enableSchedule(key, next)
		if err != nil {
			return studioSourceRelease{}, err
		}
	}
	raw, err := json.Marshal(release)
	if err == nil {
		err = s.db.Put(ctx, sourceReleases, []byte(key), raw)
	}
	if err != nil {
		if current.kernel == nil && next.schedule != nil {
			// A schedule cannot run before the release is visible.
			s.mu.Unlock()
			next.schedule.close()
			s.mu.Lock()
		}
		return studioSourceRelease{}, err
	}
	s.active[key] = next
	return release, nil
}

func studioSourceSchedule(manifest *soyapack.Manifest) (string, string, error) {
	if len(manifest.Schedules) == 0 {
		return "", "", nil
	}
	decl := manifest.Schedules[0]
	fields := strings.Fields(decl.Cron)
	if len(fields) != 5 || decl.Once != "" || decl.TZ == "" || decl.TZ == "Local" ||
		strings.Join(fields[2:], " ") != "* * *" || len(decl.Payload) > 0 ||
		(decl.MissedFire != "" && decl.MissedFire != "skip") {
		return "", "", errors.New("Studio supports a daily HH:MM schedule, IANA time zone and skip policy")
	}
	minute, mErr := strconv.Atoi(fields[0])
	hour, hErr := strconv.Atoi(fields[1])
	_, zErr := time.LoadLocation(decl.TZ)
	if mErr != nil || hErr != nil || zErr != nil || minute < 0 || minute > 59 || hour < 0 || hour > 23 {
		return "", "", errors.New("invalid daily source schedule")
	}
	return fmt.Sprintf("%02d:%02d", hour, minute), decl.TZ, nil
}

func putStudioSourceFile(dir, name string, data []byte) error {
	file, err := os.CreateTemp(dir, ".studio-source-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(dir, name))
}
