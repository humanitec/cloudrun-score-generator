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
	"encoding/json"
	"strings"
	"testing"

	"github.com/score-spec/score-go/v2/score"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	servingv1 "knative.dev/serving/pkg/apis/serving/v1"
)

// A generator is not bound to one service: each workload names its own service.
func TestGenerateMultipleWorkloads(t *testing.T) {
	substitutions := score.Substitutions{
		"resources.db.password": {Secret: &score.SecretRef{Type: score.SecretTypeGCPSM, Ref: "projects/p/secrets/db-password/versions/1"}},
	}
	workloadFor := func(name string) score.Workload {
		return score.Workload{
			Metadata: score.WorkloadMetadata{"name": name},
			Containers: score.WorkloadContainers{"main": {
				Image:     "busybox:latest",
				Variables: score.ContainerVariables{"WORKLOAD": name, "PASSWORD": "${resources.db.password}"},
			}},
			Resources: score.WorkloadResources{"db": {Type: "postgres"}},
		}
	}
	gen := NewGenerator()

	for _, tc := range []struct{ workload, service string }{
		{workload: "one", service: "one-dev"},
		{workload: "two", service: "two-dev"},
	} {
		workload := WithServiceName(workloadFor(tc.workload), tc.service)
		manifests, err := gen.Generate(t.Context(), &workload, substitutions)
		require.NoError(t, err)

		var service servingv1.Service
		require.NoError(t, json.Unmarshal(manifests["service"], &service))
		assert.Equal(t, tc.service, service.Name)
		env := service.Spec.Template.Spec.Containers[0].Env
		require.Len(t, env, 2)
		assert.Equal(t, tc.workload, env[1].Value, "each workload keeps its own variables")
		assert.Equal(t, "projects/p/secrets/db-password", env[0].ValueFrom.SecretKeyRef.Name)
	}
}

// A service block without containers has no container to put the port on.
func TestGenerateNoContainers(t *testing.T) {
	workload := score.Workload{
		Metadata: score.WorkloadMetadata{"name": "hello-world"},
		Service:  &score.WorkloadService{},
	}

	manifests, err := NewGenerator().Generate(t.Context(), &workload, nil)

	require.ErrorContains(t, err, "needs at least one container")
	assert.Nil(t, manifests)
}

func TestGenerateNoServiceName(t *testing.T) {
	workload := score.Workload{
		Containers: score.WorkloadContainers{"main": {Image: "busybox:latest"}},
	}

	manifests, err := NewGenerator().Generate(t.Context(), &workload, nil)

	require.ErrorContains(t, err, "needs a name")
	assert.Nil(t, manifests)
}

func TestGenerateServiceName(t *testing.T) {
	for _, tc := range []struct {
		name  string
		valid bool
	}{
		{name: "a", valid: true},
		{name: "hello-world-2", valid: true},
		{name: "a" + strings.Repeat("b", 62), valid: true},
		{name: "a" + strings.Repeat("b", 63)},
		{name: "Hello"},
		{name: "1hello"},
		{name: "-hello"},
		{name: "hello-"},
		{name: "hello_world"},
		{name: "hello.world"},
		{name: "héllo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workload := WithServiceName(score.Workload{
				Containers: score.WorkloadContainers{"main": {Image: "busybox:latest"}},
			}, tc.name)

			_, err := NewGenerator().Generate(t.Context(), &workload, nil)

			if tc.valid {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "invalid Cloud Run service name")
		})
	}
}

func TestGenerateNilWorkload(t *testing.T) {
	manifests, err := NewGenerator().Generate(t.Context(), nil, nil)

	require.ErrorContains(t, err, "no workload")
	assert.Nil(t, manifests)
}
