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

package cloudrun

import (
	"testing"

	"github.com/score-spec/score-go/v2/score"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestReferencedSecrets(t *testing.T) {
	workload := score.Workload{
		Metadata: score.WorkloadMetadata{"name": "hello-world"},
		Containers: score.WorkloadContainers{"main": {
			Image: "busybox:latest",
			Variables: score.ContainerVariables{
				"HOST":     "${resources.db.host}",
				"PASSWORD": "${resources.db.password}",
				"DSN":      "${resources.db.uri}",
			},
			Files: score.ContainerFiles{
				"/etc/tls/ca.pem": {Content: new("${resources.db.cert}")},
			},
		}},
		Resources: score.WorkloadResources{"db": {Type: "postgres"}},
	}
	substitutions := score.Substitutions{
		"resources.db.host":     {Value: "db.example.com"},
		"resources.db.password": {Secret: &score.SecretRef{Type: score.SecretTypeGCPSM, Ref: "projects/p/secrets/db-password/versions/1"}},
		// Another version of the same secret is listed once.
		"resources.db.uri":  {Secret: &score.SecretRef{Type: score.SecretTypeGCPSM, Ref: "projects/p/secrets/db-password/versions/2"}},
		"resources.db.cert": {Secret: &score.SecretRef{Type: score.SecretTypeGCPSM, Ref: "projects/p/secrets/db-cert"}},
	}
	manifests, err := NewGenerator().Generate(t.Context(), &workload, substitutions)
	require.NoError(t, err)
	want := []string{"projects/p/secrets/db-cert", "projects/p/secrets/db-password"}

	t.Run("json", func(t *testing.T) {
		names, err := ReferencedSecrets(manifests[ServiceManifestKey])
		require.NoError(t, err)
		assert.Equal(t, want, names)
	})

	t.Run("yaml", func(t *testing.T) {
		asYAML, err := yaml.JSONToYAML(manifests[ServiceManifestKey])
		require.NoError(t, err)
		names, err := ReferencedSecrets(asYAML)
		require.NoError(t, err)
		assert.Equal(t, want, names)
	})
}

func TestReferencedSecretsWithoutSecrets(t *testing.T) {
	names, err := ReferencedSecrets([]byte(`{"apiVersion":"serving.knative.dev/v1","kind":"Service","metadata":{"name":"hello-world"}}`))
	require.NoError(t, err)
	assert.Empty(t, names)
}

func TestReferencedSecretsRejectsAnInvalidManifest(t *testing.T) {
	testCases := []struct {
		name, manifest, wantErr string
	}{
		{name: "invalid yaml", manifest: "spec: [", wantErr: "parsing the service manifest"},
		{
			name:     "score file",
			manifest: "apiVersion: score.dev/v1b1\nmetadata: {name: hello-world}\ncontainers: {main: {image: busybox}}\n",
			wantErr:  `not a Cloud Run service manifest: want apiVersion serving.knative.dev/v1 and kind Service, got "score.dev/v1b1" and ""`,
		},
		{
			name:     "another kind",
			manifest: "apiVersion: serving.knative.dev/v1\nkind: Revision\nmetadata: {name: hello-world}\n",
			wantErr:  "not a Cloud Run service manifest",
		},
		{
			name:     "another api version",
			manifest: `{"apiVersion":"v1","kind":"Service","metadata":{"name":"hello-world"}}`,
			wantErr:  "not a Cloud Run service manifest",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ReferencedSecrets([]byte(tc.manifest))
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
