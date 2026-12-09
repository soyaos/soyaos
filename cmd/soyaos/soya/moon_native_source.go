package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/soyaos/soyaos/pkg/control"
	"github.com/soyaos/soyaos/pkg/soyapack"
)

type moonNativeSourceJob struct {
	Config        string `json:"config"`
	Release       string `json:"release"`
	Report        string `json:"report"`
	Deliver       bool   `json:"deliver,omitempty"`
	CheckDelivery bool   `json:"check_delivery,omitempty"`
}

func (job moonNativeJob) validateSource() error {
	if job.Executable != "" || len(job.Args) != 0 || !filepath.IsAbs(job.Source.Config) ||
		!filepath.IsAbs(job.Source.Report) || job.Source.Release == "" ||
		(job.Source.Deliver && job.Source.CheckDelivery) {
		return errors.New("Moon source job requires a release and absolute config and report paths")
	}
	return nil
}

func cmdMoonPublishSource(args []string) error {
	flags := flag.NewFlagSet("moon publish-source", flag.ContinueOnError)
	config := flags.String("config", "", "local trusted Moon source policy JSON")
	pack := flags.String("pack", "", "signed native source SoyaPack archive")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *config == "" || *pack == "" || flags.NArg() != 0 {
		return errors.New("usage: soya moon publish-source --config FILE --pack FILE")
	}
	policy, err := readMoonSourcePolicy(*config)
	if err != nil {
		return err
	}
	file, err := os.Open(*pack)
	if err != nil {
		return errors.New("cannot open signed Moon source pack")
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > 34<<20 {
		return errors.New("signed Moon source pack must be a regular file of at most 34 MiB")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	release, err := policy.PublishMoonSource(ctx, file)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(release)
}

func readMoonSourcePolicy(path string) (control.MoonSourcePolicy, error) {
	var policy control.MoonSourcePolicy
	file, err := os.Open(path)
	if err != nil {
		return policy, errors.New("cannot open trusted Moon source policy")
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&policy) != nil || decoder.Decode(new(any)) != io.EOF {
		return policy, errors.New("invalid trusted Moon source policy JSON")
	}
	return policy, nil
}

func (job moonNativeSourceJob) run(ctx context.Context) error {
	policy, err := readMoonSourcePolicy(job.Config)
	if err != nil {
		return err
	}
	release, binary, err := policy.LoadMoonSource(job.Release)
	if err != nil {
		return err
	}
	return job.runVerified(ctx, policy, release, binary)
}

func (job moonNativeSourceJob) runVerified(ctx context.Context, policy control.MoonSourcePolicy, release control.MoonSourceRelease, binary []byte) error {
	dir, err := os.MkdirTemp("", "soya-moon-run-")
	if err != nil {
		return errors.New("cannot create private Moon source run directory")
	}
	defer os.RemoveAll(dir)
	env, err := job.environment(dir, policy, release)
	if err != nil {
		return err
	}
	// Execute a private copy of the exact bytes verified above.
	executable := filepath.Join(dir, "agent")
	if err := os.WriteFile(executable, binary, 0o700); err != nil {
		return errors.New("cannot stage verified Moon source executable")
	}
	report, err := os.CreateTemp(filepath.Dir(job.Report), ".moon-report-")
	if err != nil {
		return errors.New("cannot create Moon source report")
	}
	defer os.Remove(report.Name())

	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = report
	runErr := runMoonNativeCommand(ctx, cmd)
	closeErr := report.Close()
	if runErr != nil {
		return runErr
	}
	if closeErr != nil || os.Rename(report.Name(), job.Report) != nil {
		return errors.New("cannot save Moon source report")
	}
	return nil
}

func (job moonNativeSourceJob) environment(dir string, policy control.MoonSourcePolicy, release control.MoonSourceRelease) ([]string, error) {
	mode := "dry-run"
	if job.Deliver || job.CheckDelivery {
		if !slices.Contains(release.Capabilities, soyapack.MoonDingTalkSend) {
			return nil, errors.New("Moon source delivery requires the signed dingtalk.send capability")
		}
		mode = "deliver"
		if job.CheckDelivery {
			mode = "check-delivery"
		}
	}
	env := []string{"HOME=" + dir, "TMPDIR=" + dir, "PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin", "SOYA_MOON_MODE=" + mode}
	for _, capability := range release.Capabilities {
		switch capability {
		case soyapack.MoonKubernetesLogs:
			if !job.CheckDelivery {
				env = append(env, "KUBECONFIG="+policy.Connections[capability])
			}
		case soyapack.MoonDingTalkSend:
			if job.Deliver || job.CheckDelivery {
				env = append(env, "SOYA_MOON_DINGTALK_CONFIG="+policy.Connections[capability])
			}
		}
	}
	return env, nil
}
