package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/joho/godotenv"
	"github.com/soyaos/soyaos/pkg/llmcall"
)

// The first existing file supplies defaults for Moon's model configuration.
// Keep other dotenv settings out of the process environment.
func loadMoonModelEnv(paths ...string) error {
	for _, path := range paths {
		values, err := godotenv.Read(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			// Parser errors can contain the original line, including credentials.
			return fmt.Errorf("cannot read Moon model configuration from %q: check file permissions and dotenv syntax", path)
		}
		for _, name := range []string{
			llmcall.EnvAPIKey, llmcall.EnvBaseURL, llmcall.EnvModel,
			llmcall.EnvEnableThinking, llmcall.EnvThinkingBudget,
		} {
			value, inFile := values[name]
			_, inProcess := os.LookupEnv(name)
			if inFile && !inProcess {
				if err := os.Setenv(name, value); err != nil {
					return fmt.Errorf("invalid value for %s in %q", name, path)
				}
			}
		}
		return nil
	}
	return nil
}
