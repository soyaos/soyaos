package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
)

// moonNativeJob is configured by the Moon operator on the local machine.
// Arguments may reference existing private application configuration.
type moonNativeJob struct {
	Executable string   `json:"executable"`
	Args       []string `json:"args"`
}

var errMoonNativeStart = errors.New("cannot start Moon native job executable")

type moonNativeExitError int

func (e moonNativeExitError) Error() string {
	return fmt.Sprintf("Moon native job exited with status %d", e)
}

func cmdMoonRunNative(args []string) error {
	flags := flag.NewFlagSet("moon run-native", flag.ContinueOnError)
	path := flags.String("job", "", "local JSON file with an absolute executable path and arguments")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *path == "" || flags.NArg() != 0 {
		return errors.New("usage: soya moon run-native --job FILE")
	}
	job, err := readMoonNativeJob(*path)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := job.run(ctx); err != nil {
		return err
	}
	fmt.Println("Moon native job completed")
	return nil
}

func readMoonNativeJob(path string) (moonNativeJob, error) {
	file, err := os.Open(path)
	if err != nil {
		return moonNativeJob{}, errors.New("cannot open Moon native job file")
	}
	defer file.Close()
	var job moonNativeJob
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&job); err != nil {
		return moonNativeJob{}, errors.New("invalid Moon native job JSON")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return moonNativeJob{}, errors.New("Moon native job must contain one JSON object")
	}
	if !filepath.IsAbs(job.Executable) {
		return moonNativeJob{}, errors.New("Moon native job requires an absolute executable path")
	}
	return job, nil
}

func (job moonNativeJob) run(ctx context.Context) error {
	// The local program owns its outputs. Moon reports the exit status only.
	err := exec.CommandContext(ctx, job.Executable, job.Args...).Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return moonNativeExitError(exit.ExitCode())
	}
	if err != nil {
		return errMoonNativeStart
	}
	return nil
}
