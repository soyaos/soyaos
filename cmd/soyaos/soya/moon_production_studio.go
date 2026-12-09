package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/soyaos/soyaos/pkg/control"
	"github.com/soyaos/soyaos/pkg/soyapack"
	"github.com/soyaos/soyaos/pkg/store"
)

const moonProductionArchiveLimit = 34 << 20

type moonProductionStudio struct {
	ctx     context.Context
	studio  *moonStudio
	db      store.Store
	dir     string
	mu      sync.Mutex
	current atomic.Pointer[moonProductionDeployment]
}

type moonProductionRecord struct {
	Spec    moonNativeScheduleSpec    `json:"spec"`
	Release control.MoonSourceRelease `json:"release"`
}

type moonProductionDeployment struct {
	moonProductionRecord
	schedule *moonNativeSchedule
}

func openMoonProductionStudio(ctx context.Context, studio *moonStudio, db store.Store) (*moonProductionStudio, error) {
	dir, err := filepath.Abs(filepath.Join(studio.dir, "production-source"))
	if err != nil {
		return nil, err
	}
	p := &moonProductionStudio{ctx: ctx, studio: studio, db: db, dir: dir}
	raw, err := os.ReadFile(p.recordPath())
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	var record moonProductionRecord
	if json.Unmarshal(raw, &record) != nil || record.Spec.Collect.Source == nil {
		return nil, errors.New("invalid Moon Studio production deployment")
	}
	return p, p.arm(record)
}

func (p *moonProductionStudio) recordPath() string {
	return filepath.Join(p.dir, "deployment.json")
}

func (p *moonProductionStudio) arm(record moonProductionRecord) error {
	spec := record.Spec
	spec.startPaused = true
	at, atErr := time.Parse("15:04", spec.Time)
	zone, zoneErr := time.LoadLocation(spec.TimeZone)
	if atErr != nil || zoneErr != nil {
		return errors.New("invalid production schedule")
	}
	schedule, err := armMoonNativeSchedule(p.ctx, p.db, spec, at.Hour(), at.Minute(), zone,
		func(ctx context.Context, job moonNativeJob) error { return job.run(ctx) })
	if err != nil {
		return err
	}
	p.current.Store(&moonProductionDeployment{moonProductionRecord: record, schedule: schedule})
	return nil
}

func (p *moonProductionStudio) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if deployment := p.current.Load(); deployment != nil {
		deployment.schedule.close()
	}
}

func (p *moonProductionStudio) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /moon/api/production-source", localMoonProduction(p.status))
	mux.HandleFunc("POST /moon/api/production-source", localMoonProduction(p.install))
	mux.HandleFunc("POST /moon/api/production-source/{action}", localMoonProduction(p.action))
	mux.HandleFunc("GET /moon/api/production-source/report/{kind}", localMoonProduction(p.report))
}

func localMoonProduction(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		peer, _, _ := net.SplitHostPort(r.RemoteAddr)
		peerIP, _ := netip.ParseAddr(peer)
		host := r.Host
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
		hostIP, _ := netip.ParseAddr(strings.Trim(host, "[]"))
		if !peerIP.Unmap().IsLoopback() || (host != "localhost" && !hostIP.Unmap().IsLoopback()) {
			moonError(w, http.StatusForbidden, "Open Studio on the target Moon through localhost.")
			return
		}
		next(w, r)
	}
}

func (p *moonProductionStudio) status(w http.ResponseWriter, _ *http.Request) {
	deployment := p.current.Load()
	if deployment == nil {
		moonJSON(w, http.StatusOK, map[string]bool{"installed": false})
		return
	}
	moonJSON(w, http.StatusOK, map[string]any{
		"installed": true, "release": deployment.Release, "schedule": json.RawMessage(deployment.schedule.chatStatus()),
		"project": deployment.Spec.ChatProject, "model_calls": 0,
	})
}

func (p *moonProductionStudio) install(w http.ResponseWriter, r *http.Request) {
	if !p.mu.TryLock() {
		moonError(w, http.StatusConflict, "Another deployment is in progress.")
		return
	}
	defer p.mu.Unlock()
	if _, err := os.Stat(p.recordPath()); !errors.Is(err, os.ErrNotExist) {
		moonError(w, http.StatusConflict, "This Moon already has a production deployment. Reload Studio to see its state.")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, moonProductionArchiveLimit+(64<<10))
	if r.ParseMultipartForm(1<<20) != nil {
		moonError(w, http.StatusBadRequest, "Upload a SoyaPack of at most 34 MiB.")
		return
	}
	defer r.MultipartForm.RemoveAll()
	pack, header, err := r.FormFile("pack")
	if err != nil {
		moonError(w, http.StatusBadRequest, "Choose a SoyaPack.")
		return
	}
	defer pack.Close()
	project, at, tz := r.PostFormValue("project"), r.PostFormValue("time"), r.PostFormValue("time_zone")
	parsedTime, timeErr := time.Parse("15:04", at)
	_, zoneErr := time.LoadLocation(tz)
	if header.Size == 0 || header.Size > moonProductionArchiveLimit || !moonProjectID.MatchString(project) ||
		timeErr != nil || parsedTime.Format("15:04") != at || zoneErr != nil || tz == "" || tz == "Local" {
		moonError(w, http.StatusBadRequest, "Enter a valid Project ID, HH:MM, IANA time zone and SoyaPack.")
		return
	}
	p.studio.link.mu.Lock()
	moonID := p.studio.link.pairing.ID
	p.studio.link.mu.Unlock()
	expectedMoon := r.PostFormValue("expected_moon")
	if moonID == "" || (expectedMoon != "" && moonID != expectedMoon) {
		moonError(w, http.StatusConflict, "Open the local Studio on the Moon selected in Cloud Studio.")
		return
	}
	if os.MkdirAll(p.dir, 0o700) != nil {
		moonError(w, http.StatusInternalServerError, "Cannot create private production storage.")
		return
	}
	dir, err := os.MkdirTemp(p.dir, "release-")
	if err != nil {
		moonError(w, http.StatusInternalServerError, "Cannot stage the production release.")
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(dir)
		}
	}()

	policy := control.MoonSourcePolicy{
		MoonID: moonID, StateDir: filepath.Join(dir, "artifacts"),
		TrustedKey: r.PostFormValue("trusted_key"), AllowUnsigned: true, BuilderImage: r.PostFormValue("builder_image"),
		Connections: map[string]string{
			soyapack.MoonKubernetesLogs: r.PostFormValue("kubernetes_logs"),
			soyapack.MoonDingTalkSend:   r.PostFormValue("dingtalk_send"),
		},
	}
	for _, path := range policy.Connections {
		info, err := os.Stat(path)
		if !filepath.IsAbs(path) || err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
			moonError(w, http.StatusBadRequest, "Choose absolute paths to private connection files on this Moon (permissions 0600).")
			return
		}
	}

	release, err := policy.PublishMoonSource(r.Context(), pack)
	if err != nil {
		moonError(w, http.StatusUnprocessableEntity, "Cannot validate or build the SoyaPack. Check its builder digest, target and connection grants.")
		return
	}
	if !slices.Contains(release.Capabilities, soyapack.MoonKubernetesLogs) ||
		!slices.Contains(release.Capabilities, soyapack.MoonDingTalkSend) {
		moonError(w, http.StatusUnprocessableEntity, "The source pack must declare both production connections.")
		return
	}
	name, _, _ := strings.Cut(release.Release, "@")
	namespace, prefix := moonRecordScope(context.WithValue(r.Context(), moonProjectKey{}, project), "published")
	_, publishedErr := p.studio.db.Get(r.Context(), namespace, []byte(prefix+name))
	_, scheduleErr := p.db.Get(r.Context(), moonNativeScheduleNamespace, []byte(name))
	if !errors.Is(publishedErr, store.ErrNotFound) || !errors.Is(scheduleErr, store.ErrNotFound) ||
		p.studio.chatSource(project, name).kernel != nil {
		moonError(w, http.StatusConflict, "This Agent name already has a publication or a schedule on this Moon.")
		return
	}

	config := filepath.Join(dir, "policy.json")
	if writeMoonProductionJSON(config, policy) != nil {
		moonError(w, http.StatusInternalServerError, "Cannot save private connection bindings.")
		return
	}
	job := moonNativeSourceJob{Config: config, Release: release.Release, Report: filepath.Join(dir, "preflight.json")}
	if err := job.run(r.Context()); err != nil {
		moonError(w, http.StatusUnprocessableEntity, "No-delivery trial failed. Check the Kubernetes connection and approved collector prerequisites.")
		return
	}
	if info, err := os.Stat(job.Report); err != nil || info.Size() == 0 {
		moonError(w, http.StatusUnprocessableEntity, "The no-delivery trial did not produce a report.")
		return
	}
	job.CheckDelivery = true
	job.Report = filepath.Join(dir, "delivery-check")
	if err := job.run(r.Context()); err != nil {
		moonError(w, http.StatusUnprocessableEntity, "DingTalk authentication check failed. No message was sent.")
		return
	}
	job.CheckDelivery, job.Deliver = false, true
	job.Report = filepath.Join(dir, "report.json")
	record := moonProductionRecord{
		Release: release,
		Spec: moonNativeScheduleSpec{Name: name, ChatProject: project, Time: at, TimeZone: tz,
			Collect: moonNativeJob{Source: &job}, Artifact: job.Report},
	}
	tmp := filepath.Join(dir, "deployment.json")
	if r.Context().Err() != nil || writeMoonProductionJSON(tmp, record) != nil || os.Rename(tmp, p.recordPath()) != nil {
		moonError(w, http.StatusInternalServerError, "Cannot install the paused production schedule.")
		return
	}
	committed = true
	if p.arm(record) != nil {
		moonError(w, http.StatusInternalServerError, "The deployment is saved. Restart Moon to load the paused schedule.")
		return
	}
	p.status(w, r)
}

func writeMoonProductionJSON(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

func (p *moonProductionStudio) action(w http.ResponseWriter, r *http.Request) {
	deployment := p.current.Load()
	if deployment == nil {
		moonError(w, http.StatusNotFound, "Install a production schedule first.")
		return
	}
	switch r.PathValue("action") {
	case "pause", "resume", "resolve":
		deployment.schedule.handleAction(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (p *moonProductionStudio) report(w http.ResponseWriter, r *http.Request) {
	deployment := p.current.Load()
	if deployment == nil {
		http.NotFound(w, r)
		return
	}
	path := deployment.Spec.Artifact
	switch r.PathValue("kind") {
	case "preflight":
		path = filepath.Join(filepath.Dir(path), "preflight.json")
	case "latest":
		deployment.schedule.mu.Lock()
		defer deployment.schedule.mu.Unlock()
		runs := deployment.schedule.state.Runs
		if len(runs) == 0 || runs[len(runs)-1].Status != nativeCompleted || runs[len(runs)-1].Artifact != path {
			moonError(w, http.StatusNotFound, "The latest production run has no verified report.")
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	file, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+filepath.Base(path))
	http.ServeContent(w, r, filepath.Base(path), info.ModTime(), file)
}
