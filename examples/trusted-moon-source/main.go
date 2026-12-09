// This fixture substitutes local files for the Kubernetes and DingTalk services.
package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	log, err := os.ReadFile(os.Getenv("KUBECONFIG"))
	if err != nil {
		os.Exit(1)
	}
	report := fmt.Sprintf("Fixture report: %d log lines\n", len(strings.Split(strings.TrimSpace(string(log)), "\n")))
	switch os.Getenv("SOYA_MOON_MODE") {
	case "dry-run":
		if os.Getenv("SOYA_MOON_DINGTALK_CONFIG") != "" {
			os.Exit(2)
		}
	case "deliver":
		destination, err := os.ReadFile(os.Getenv("SOYA_MOON_DINGTALK_CONFIG"))
		if err != nil || os.WriteFile(strings.TrimSpace(string(destination)), []byte(report), 0o600) != nil {
			os.Exit(3)
		}
	default:
		os.Exit(4)
	}
	fmt.Print(report)
}
