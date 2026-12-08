package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"time"
)

// Outgoing is persisted at the source before the target can apply a handoff.
// The receiving Moon advances the generation and retains an idempotent receipt.
type moonNativeMove struct {
	Name       string `json:"name"`
	Time       string `json:"time"`
	TimeZone   string `json:"time_zone"`
	Source     string `json:"source"`
	Target     string `json:"target"`
	Generation uint64 `json:"generation"`
}

type moonNativeHandoff struct {
	Move   moonNativeMove  `json:"move"`
	NextAt time.Time       `json:"next_at"`
	Paused bool            `json:"paused"`
	Runs   []moonNativeRun `json:"runs"`
}

type moonNativeDestination struct {
	URL string `json:"url"`
	Key string `json:"key"`
}

const nativeHandoffLimit = 4 << 20

var (
	errMoveUnavailable = errors.New("目标 Moon 不兼容、已有执行权或尚未待命。")
	errMoveUnknown     = errors.New("有未核对的投递。请核对投递账本后重试。")
	errMoveDraining    = errors.New("源 Moon 已停止领取新任务。当前运行结束后，用同一目标重试。")
)

func (s *moonNativeSchedule) handleMove(w http.ResponseWriter, r *http.Request) {
	var err error
	switch r.PathValue("action") {
	case "check-target", "move":
		var target moonNativeDestination
		if !moonDecode(w, r, &target) {
			return
		}
		var reply map[string]string
		reply, err = s.moveTo(r.Context(), target, r.PathValue("action") == "check-target")
		if err == nil {
			moonJSON(w, http.StatusOK, reply)
			return
		}
	case "prepare":
		var move moonNativeMove
		if !moonDecode(w, r, &move) {
			return
		}
		var build string
		build, err = s.prepare(r.Context(), move)
		if err == nil {
			moonJSON(w, http.StatusOK, map[string]string{"platform": runtime.GOOS + "/" + runtime.GOARCH, "build": build})
			return
		}
	case "receive":
		var handoff moonNativeHandoff
		if !moonDecodeLimit(w, r, &handoff, nativeHandoffLimit) {
			return
		}
		err = s.receive(handoff)
	}
	if err != nil {
		moonError(w, http.StatusConflict, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *moonNativeSchedule) moveTo(ctx context.Context, input moonNativeDestination, checkOnly bool) (map[string]string, error) {
	if !s.moveMu.TryLock() {
		return nil, errors.New("此 Moon 已在交接日程。")
	}
	defer s.moveMu.Unlock()
	target, err := url.Parse(input.URL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") ||
		target.User != nil || (target.Path != "" && target.Path != "/") ||
		target.RawQuery != "" || target.Fragment != "" || !allowedMoonHost(target.Host) || input.Key == "" {
		return nil, errors.New("请填写目标 Moon 的本地或私网地址及管理密钥。")
	}
	client := &http.Client{
		Timeout:       25 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var remote moonNativeScheduleState
	if err := callNativeMoon(ctx, client, target, input.Key, "", nil, &remote); err != nil {
		return nil, errors.New("无法读取目标 Moon。检查服务地址、调度配置及管理密钥。")
	}
	move, err := s.proposeMove(remote.Node)
	if err != nil {
		return nil, err
	}
	var result map[string]string
	if err := callNativeMoon(ctx, client, target, input.Key, "/prepare", move, &result); err != nil {
		return nil, err
	}
	if checkOnly {
		return result, nil
	}
	handoff, err := s.freeze(move)
	if err != nil {
		return nil, err
	}
	if err := callNativeMoon(ctx, client, target, input.Key, "/receive", handoff, nil); err != nil {
		return nil, fmt.Errorf("源 Moon 已停止领取任务。用同一目标重试交接：%w", err)
	}
	return result, nil
}

func hasUnknownDelivery(runs []moonNativeRun) bool {
	return slices.ContainsFunc(runs, func(run moonNativeRun) bool { return run.Status == nativeDeliveryUnknown })
}

func (s *moonNativeSchedule) proposeMove(target string) (moonNativeMove, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state
	if s.closed || state.Standby || target == "" || target == state.Node {
		return moonNativeMove{}, errMoveUnavailable
	}
	if state.Outgoing != nil {
		if state.Outgoing.Target != target {
			return moonNativeMove{}, errors.New("已有交接目标。请使用同一目标重试。")
		}
		return *state.Outgoing, nil
	}
	if hasUnknownDelivery(state.Runs) {
		return moonNativeMove{}, errMoveUnknown
	}
	return moonNativeMove{
		Name: s.spec.Name, Time: state.Time, TimeZone: state.TimeZone,
		Source: state.Node, Target: target, Generation: state.Generation + 1,
	}, nil
}

func (s *moonNativeSchedule) prepare(ctx context.Context, move moonNativeMove) (string, error) {
	s.mu.Lock()
	state := s.state
	if state.Receipt != nil && *state.Receipt == move {
		s.mu.Unlock()
		return state.Build, nil
	}
	if !s.canReceive(move) || s.preflighting || (state.Prepared != nil && *state.Prepared != move) {
		s.mu.Unlock()
		return "", errMoveUnavailable
	}
	build, err := s.collectorBuild()
	if err != nil {
		s.mu.Unlock()
		return "", err
	}
	if state.Prepared != nil && state.Build == build {
		s.mu.Unlock()
		return build, nil
	}
	s.preflighting = true
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	defer cancel()
	preflightErr := s.preflight(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.preflighting = false
	if preflightErr != nil {
		return "", preflightErr
	}
	if !s.canReceive(move) {
		return "", errMoveUnavailable
	}
	state = s.state
	state.Prepared = &move
	state.Build = build
	return build, s.save(state)
}

func (s *moonNativeSchedule) collectorBuild() (string, error) {
	if info, err := os.Stat(s.spec.Collect.Executable); err != nil || !info.Mode().IsRegular() {
		return "", errors.New("目标 Moon 的采集程序缺失或类型不受支持。")
	}
	file, err := os.Open(s.spec.Collect.Executable)
	if err != nil {
		return "", errors.New("无法读取目标 Moon 的采集程序。")
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", errors.New("无法核对目标 Moon 的采集程序摘要。")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (s *moonNativeSchedule) preflight(ctx context.Context) error {
	if s.spec.Deliver != nil {
		if _, err := exec.LookPath(s.spec.Deliver.Executable); err != nil {
			return errors.New("目标 Moon 的投递程序不可运行。修正目标任务配置后重试。")
		}
		if s.spec.Preflight == nil {
			return errors.New("目标 Moon 缺少本机投递预检命令。")
		}
	}
	if s.spec.Preflight != nil {
		if err := s.run(ctx, *s.spec.Preflight); err != nil {
			return errors.New("目标 Moon 的连接预检未通过。请核对本机配置。")
		}
	}
	if err := s.run(ctx, s.spec.Collect); err != nil {
		return errors.New("目标 Moon 的无投递采集未通过。请核对本机程序和配置。")
	}
	return nil
}

func (s *moonNativeSchedule) canReceive(move moonNativeMove) bool {
	state := s.state
	return !s.closed && !state.ownsSchedule() && move.Target == state.Node &&
		move.Source != "" && move.Source != state.Node && move.Generation > state.Generation &&
		move.Name == s.spec.Name && move.Time == state.Time && move.TimeZone == state.TimeZone &&
		(state.Outgoing == nil || state.Outgoing.Target == move.Source)
}

func (s *moonNativeSchedule) freeze(move moonNativeMove) (moonNativeHandoff, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state
	if s.closed || state.Standby || move.Source != state.Node || move.Generation != state.Generation+1 ||
		(state.Outgoing != nil && *state.Outgoing != move) {
		return moonNativeHandoff{}, errMoveUnavailable
	}
	if state.Outgoing == nil {
		state.Outgoing = &move
		state.OutgoingPaused = state.Paused
		state.Paused = true
		if err := s.save(state); err != nil {
			return moonNativeHandoff{}, err
		}
		if err := s.arm(); err != nil {
			return moonNativeHandoff{}, err
		}
	}
	if hasUnknownDelivery(state.Runs) {
		return moonNativeHandoff{}, errMoveUnknown
	}
	if slices.ContainsFunc(state.Runs, func(run moonNativeRun) bool {
		return run.Status == nativeCollecting || run.Status == nativeDelivering
	}) {
		return moonNativeHandoff{}, errMoveDraining
	}
	return moonNativeHandoff{Move: move, NextAt: state.NextAt, Paused: state.OutgoingPaused, Runs: state.Runs}, nil
}

func (s *moonNativeSchedule) receive(handoff moonNativeHandoff) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state
	move := handoff.Move
	if state.Receipt != nil && *state.Receipt == move {
		return nil
	}
	if !s.canReceive(move) || state.Prepared == nil || *state.Prepared != move || handoff.NextAt.IsZero() {
		return errMoveUnavailable
	}
	build, err := s.collectorBuild()
	if err != nil || build != state.Build {
		return errors.New("目标采集程序已变更。请重新预检后交接。")
	}
	for _, run := range handoff.Runs {
		switch run.Status {
		case nativeCompleted, nativeCollectionFail, nativeDeliveryFail:
		default:
			return errMoveUnknown
		}
	}
	state.Outgoing, state.Prepared, state.Receipt = nil, nil, &move
	state.OutgoingPaused = false
	state.Standby, state.Generation = false, move.Generation
	state.Runs, state.NextAt, state.Paused = handoff.Runs, handoff.NextAt, handoff.Paused
	if err := s.save(state); err != nil {
		return err
	}
	return s.arm()
}

func callNativeMoon(ctx context.Context, client *http.Client, target *url.URL, key, suffix string, input, output any) error {
	endpoint := *target
	endpoint.Path = "/moon/api/native-schedule" + suffix
	method := http.MethodGet
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		method, body = http.MethodPost, bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return errors.New("目标 Moon 地址无效。")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("目标 Moon 无法连接。")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var reply struct{ Error string }
		if resp.StatusCode == http.StatusConflict && json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&reply) == nil && reply.Error != "" {
			return errors.New(reply.Error)
		}
		return fmt.Errorf("目标 Moon 返回 HTTP %d。", resp.StatusCode)
	}
	if output != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, nativeHandoffLimit)).Decode(output)
	}
	return nil
}
