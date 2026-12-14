package config

import (
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	valid := map[string]string{"NAMESPACE": "monitoring", "STATEFULSET_NAME": "prometheus-prometheus", "CLAIM_TEMPLATES": "data"}
	with := func(changes map[string]string, unset ...string) map[string]string {
		env := map[string]string{}
		for k, v := range valid {
			env[k] = v
		}
		for k, v := range changes {
			env[k] = v
		}
		for _, k := range unset {
			delete(env, k)
		}
		return env
	}

	tests := []struct {
		name    string
		env     map[string]string
		want    Config
		wantErr []string
	}{
		{name: "defaults are dry run without single replica", env: valid,
			want: Config{Namespace: "monitoring", StatefulSetName: "prometheus-prometheus", ClaimTemplate: "data", DryRun: true}},
		{name: "explicit live mode with acknowledgement", env: with(map[string]string{"DRY_RUN": "false", "ALLOW_SINGLE_REPLICA": "true"}),
			want: Config{Namespace: "monitoring", StatefulSetName: "prometheus-prometheus", ClaimTemplate: "data", AllowSingleReplica: true}},
		{name: "acknowledgement does not disable dry run", env: with(map[string]string{"ALLOW_SINGLE_REPLICA": "true"}),
			want: Config{Namespace: "monitoring", StatefulSetName: "prometheus-prometheus", ClaimTemplate: "data", DryRun: true, AllowSingleReplica: true}},
		{name: "nothing set", env: map[string]string{},
			wantErr: []string{"NAMESPACE: is required", "STATEFULSET_NAME: is required", "CLAIM_TEMPLATES: is required"}},
		{name: "empty required values", env: with(map[string]string{"NAMESPACE": "", "STATEFULSET_NAME": "", "CLAIM_TEMPLATES": ""}),
			wantErr: []string{"NAMESPACE: is required", "STATEFULSET_NAME: is required", "CLAIM_TEMPLATES: is required"}},
		{name: "invalid names", env: with(map[string]string{"NAMESPACE": "Monitoring", "STATEFULSET_NAME": "prometheus-*"}),
			wantErr: []string{"NAMESPACE: \"Monitoring\" is not a valid name", "STATEFULSET_NAME: \"prometheus-*\" is not a valid name"}},
		{name: "selector instead of a name", env: with(map[string]string{"STATEFULSET_NAME": "app=prometheus"}),
			wantErr: []string{"STATEFULSET_NAME: \"app=prometheus\" is not a valid name"}},
		{name: "extra claim template", env: with(map[string]string{"CLAIM_TEMPLATES": "data,wal"}),
			wantErr: []string{`CLAIM_TEMPLATES: must be exactly "data"`}},
		{name: "other claim template", env: with(map[string]string{"CLAIM_TEMPLATES": "storage"}),
			wantErr: []string{`CLAIM_TEMPLATES: must be exactly "data"`}},
		{name: "empty booleans", env: with(map[string]string{"DRY_RUN": "", "ALLOW_SINGLE_REPLICA": ""}),
			wantErr: []string{`DRY_RUN: must be exactly "true" or "false", got ""`, `ALLOW_SINGLE_REPLICA: must be exactly "true" or "false", got ""`}},
		{name: "shell truthiness", env: with(map[string]string{"DRY_RUN": "0", "ALLOW_SINGLE_REPLICA": "yes"}),
			wantErr: []string{`DRY_RUN: must be exactly "true" or "false", got "0"`, `ALLOW_SINGLE_REPLICA: must be exactly "true" or "false", got "yes"`}},
		{name: "capitalised boolean", env: with(map[string]string{"DRY_RUN": "False"}),
			wantErr: []string{`DRY_RUN: must be exactly "true" or "false", got "False"`}},
		{name: "padded boolean", env: with(map[string]string{"DRY_RUN": "false "}),
			wantErr: []string{`DRY_RUN: must be exactly "true" or "false", got "false "`}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Load(func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok })
			if len(tc.wantErr) == 0 {
				if err != nil || got != tc.want {
					t.Fatalf("Load() = %+v, %v; want %+v", got, err, tc.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("Load() = %+v, want error", got)
			}
			if got != (Config{}) {
				t.Errorf("Load() returned %+v with an error", got)
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not report %q", err, want)
				}
			}
		})
	}
}
