package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestReplay(t *testing.T) {
	var cases []snapshot
	if err := json.Unmarshal(samples, &cases); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("report.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 5 {
		t.Fatalf("got %d snapshots", len(cases))
	}
	var report strings.Builder
	for i, s := range cases {
		fmt.Fprintf(&report, "样例 %d｜%s\n", i+1, diagnose(s))
	}
	if report.String() != string(want) {
		t.Fatalf("unexpected report:\n%s", report.String())
	}
}

func TestIncompleteOrUnapproved(t *testing.T) {
	for name, change := range map[string]func(*snapshot){
		"cluster":          func(s *snapshot) { s.Cluster = "private" },
		"namespace":        func(s *snapshot) { s.Namespace = "private" },
		"missing events":   func(s *snapshot) { s.Events = nil },
		"unknown event":    func(s *snapshot) { s.Events = []string{"private"} },
		"missing pod":      func(s *snapshot) { s.Pods = s.Pods[:1] },
		"replica mismatch": func(s *snapshot) { s.ReplicaSetReady = 1 },
		"access denied":    func(s *snapshot) { s.PodsError = "Forbidden" },
	} {
		t.Run(name, func(t *testing.T) {
			var cases []snapshot
			if err := json.Unmarshal(samples, &cases); err != nil {
				t.Fatal(err)
			}
			change(&cases[0])
			if got := diagnose(cases[0]); !strings.HasPrefix(got, "未知｜") || strings.Contains(got, "private") {
				t.Fatal(got)
			}
		})
	}
}
