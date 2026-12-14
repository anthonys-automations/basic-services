package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

func env(vars map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := vars[k]; return v, ok }
}

func lastRecord(t *testing.T, out *bytes.Buffer) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
		t.Fatalf("last log line is not JSON: %q", out.String())
	}
	return rec
}

func TestRun(t *testing.T) {
	valid := map[string]string{"NAMESPACE": "wazuh", "STATEFULSET_NAME": "wazuh-indexer", "CLAIM_TEMPLATES": "data", "GIT_COMMIT": "abc123"}
	tests := []struct {
		name      string
		env       map[string]string
		client    func() (kubernetes.Interface, error)
		wantCode  int
		wantEvent string
	}{
		{name: "invalid configuration", env: map[string]string{"NAMESPACE": "wazuh", "DRY_RUN": "1"},
			wantCode: 2, wantEvent: "config_error"},
		{name: "no in-cluster configuration", env: valid,
			client:   func() (kubernetes.Interface, error) { return nil, rest.ErrNotInCluster },
			wantCode: 1, wantEvent: "client_error"},
		{name: "valid dry run against an empty cluster", env: valid,
			client:   func() (kubernetes.Interface, error) { return fake.NewClientset(), nil },
			wantCode: 0, wantEvent: "summary"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			newClient := func() (kubernetes.Interface, error) {
				if tc.client == nil {
					t.Fatal("client created for invalid configuration")
				}
				return tc.client()
			}
			var out bytes.Buffer
			code := run(context.Background(), env(tc.env), &out, newClient, time.Now)
			if code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d\n%s", code, tc.wantCode, out.String())
			}
			rec := lastRecord(t, &out)
			if rec["event"] != tc.wantEvent || rec["exit_code"] != float64(tc.wantCode) {
				t.Errorf("last record = %v, want event %q", rec, tc.wantEvent)
			}
			if commit, ok := tc.env["GIT_COMMIT"]; ok && rec["git_commit"] != commit {
				t.Errorf("git_commit = %v, want %q", rec["git_commit"], commit)
			}
			if ts, _ := rec["time"].(string); !strings.HasSuffix(ts, "Z") {
				t.Errorf("time %q is not UTC", ts)
			}
			if tc.wantCode == 2 {
				msg, _ := rec["error"].(string)
				for _, want := range []string{"STATEFULSET_NAME", "CLAIM_TEMPLATES", "DRY_RUN"} {
					if !strings.Contains(msg, want) {
						t.Errorf("config error %q does not mention %s", msg, want)
					}
				}
			}
		})
	}
}
