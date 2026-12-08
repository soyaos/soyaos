package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/soyaos/soyaos/pkg/llmcall"
)

func TestMoonModelEnvDefaultsAndPrecedence(t *testing.T) {
	const unrelated = "SOYA_MOON_ENV_TEST_OTHER"
	for _, name := range []string{llmcall.EnvAPIKey, llmcall.EnvBaseURL, llmcall.EnvModel, unrelated} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(llmcall.EnvModel, "shell-model")
	dir := t.TempDir()
	working := filepath.Join(dir, "working.env")
	adjacent := filepath.Join(dir, ".env")
	if err := os.WriteFile(adjacent, []byte("SOYA_MODEL_API_KEY='test key'\nSOYA_MODEL_DEFAULT=file-model\n"+unrelated+"=ignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loadMoonModelEnv(working, adjacent); err != nil {
		t.Fatal(err)
	}
	if cfg := llmcall.LoadConfigFromEnv(); cfg.APIKey != "test key" || cfg.Model != "shell-model" {
		t.Fatal("Moon did not combine the dotenv defaults with the process environment")
	}
	if _, ok := os.LookupEnv(unrelated); ok {
		t.Fatal("Moon exported an unrelated dotenv value")
	}
	if err := os.WriteFile(working, []byte("SOYA_MODEL_BASE_URL=https://working.example/v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loadMoonModelEnv(working, adjacent); err != nil {
		t.Fatal(err)
	}
	if os.Getenv(llmcall.EnvBaseURL) != "https://working.example/v1" {
		t.Fatal("Moon ignored the first dotenv file")
	}
	if err := os.WriteFile(working, []byte("SOYA_MODEL_API_KEY='must-not-leak"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loadMoonModelEnv(working, adjacent); err == nil || strings.Contains(err.Error(), "must-not-leak") {
		t.Fatal("Moon did not safely report invalid dotenv syntax")
	}
}
