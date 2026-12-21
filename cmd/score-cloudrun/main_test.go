// Copyright 2026 Ternki GmbH
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	servingv1 "knative.dev/serving/pkg/apis/serving/v1"
	"sigs.k8s.io/yaml"
)

const workloadYAML = `apiVersion: score.dev/v1b1
metadata:
  name: hello-world
containers:
  main:
    image: busybox:latest
    variables:
      DB_HOST: ${resources.db.host}
      DB_PASSWORD: ${resources.db.password}
resources:
  db:
    type: postgres
`

const substitutionsYAML = `resources.db.host:
  value: 10.0.0.5
resources.db.password:
  secret:
    type: gcpsm
    ref: projects/my-project/secrets/db-password/versions/2
`

// writeFile writes content in a temporary directory, converted from YAML
// to JSON if asJSON is set, and returns its path.
func writeFile(t *testing.T, name, content string, asJSON bool) string {
	t.Helper()
	data := []byte(content)
	if asJSON {
		var err error
		data, err = yaml.YAMLToJSON(data)
		require.NoError(t, err)
	}
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func runArgs(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestGenerate(t *testing.T) {
	testCases := []struct {
		name, workloadFile, substitutionsFile string
		output                                string // --output; empty means the default
		jsonInputs                            bool   // write the input files as JSON
		wantJSON                              bool
	}{
		{name: "yaml by default", workloadFile: "score.yaml", substitutionsFile: "subs.yml"},
		{name: "json", workloadFile: "score.json", substitutionsFile: "subs.json", jsonInputs: true, output: "json", wantJSON: true},
		{name: "json without .json extension", workloadFile: "score.yaml", substitutionsFile: "subs", jsonInputs: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"generate",
				"--file", writeFile(t, tc.workloadFile, workloadYAML, tc.jsonInputs),
				"--substitutions", writeFile(t, tc.substitutionsFile, substitutionsYAML, tc.jsonInputs),
				"--service-name", "hello-world-dev",
			}
			if tc.output != "" {
				args = append(args, "--output", tc.output)
			}
			code, stdout, stderr := runArgs(t, args...)
			require.Equal(t, 0, code, stderr)
			assert.Equal(t, tc.wantJSON, json.Valid([]byte(stdout)), stdout)

			var service servingv1.Service
			require.NoError(t, yaml.Unmarshal([]byte(stdout), &service))
			assert.Equal(t, "hello-world-dev", service.Name)
			env := service.Spec.Template.Spec.Containers[0].Env
			require.Len(t, env, 2)
			assert.Equal(t, "10.0.0.5", env[0].Value)
			require.NotNil(t, env[1].ValueFrom)
			assert.Equal(t, "projects/my-project/secrets/db-password", env[1].ValueFrom.SecretKeyRef.Name)
			assert.Equal(t, "2", env[1].ValueFrom.SecretKeyRef.Key)
			assert.Empty(t, stderr)
		})
	}
}

func TestUsageErrors(t *testing.T) {
	workload := writeFile(t, "score.yaml", workloadYAML, false)

	testCases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "no command", args: nil, wantErr: "Usage:"},
		{name: "unknown command", args: []string{"deploy"}, wantErr: `unknown command "deploy"`},
		{name: "unknown flag", args: []string{"generate", "--nope"}, wantErr: "flag provided but not defined: -nope"},
		{name: "positional arguments", args: []string{"generate", "--file", workload, "extra"}, wantErr: "unexpected arguments: extra"},
		{name: "generate without file", args: []string{"generate"}, wantErr: "--file is required"},
		{name: "unknown output format", args: []string{"generate", "--file", workload, "--output", "toml"}, wantErr: `--output must be yaml or json, got "toml"`},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runArgs(t, tc.args...)
			assert.Equal(t, 2, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, tc.wantErr)
		})
	}
}

func TestErrors(t *testing.T) {
	testCases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "missing file",
			args:    []string{"generate", "--file", filepath.Join(t.TempDir(), "missing.yaml")},
			wantErr: "no such file or directory",
		},
		{
			name:    "invalid workload",
			args:    []string{"generate", "--file", writeFile(t, "score.json", "metadata: {name: x}", true)},
			wantErr: "score.json",
		},
		{
			name:    "workload the generator rejects",
			args:    []string{"generate", "--file", writeFile(t, "score.yaml", "apiVersion: score.dev/v1b1\nmetadata: {name: x}\ncontainers: {}\n", false)},
			wantErr: "a Cloud Run service needs at least one container",
		},
		{
			name: "direct secret",
			args: []string{"generate",
				"--file", writeFile(t, "score.yaml", workloadYAML, false),
				"--substitutions", writeFile(t, "subs.yaml", "resources.db.host: {value: h}\nresources.db.password: {secret: {type: direct, value: s3cr3t}}\n", false),
			},
			wantErr: `unsupported secret type "direct"`,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runArgs(t, tc.args...)
			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, tc.wantErr)
		})
	}
}

func TestHelp(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"help"}, {"generate", "--help"}, {"generate", "-h"}} {
		code, _, _ := runArgs(t, args...)
		assert.Equal(t, 0, code, args)
	}
}
