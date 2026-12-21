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
	"fmt"
	"slices"

	servingv1 "knative.dev/serving/pkg/apis/serving/v1"
	"sigs.k8s.io/yaml"
)

// ReferencedSecrets returns the sorted, unique Secret Manager secrets, as projects/PROJECT/secrets/SECRET,
// that a Cloud Run service manifest references in environment variables and secret volumes.
// For example, to grant the service's identity access to them.
//
// It returns an error for anything but a serving.knative.dev/v1 Service.
func ReferencedSecrets(manifest []byte) ([]string, error) {
	var service servingv1.Service
	if err := yaml.Unmarshal(manifest, &service); err != nil {
		return nil, fmt.Errorf("parsing the service manifest: %w", err)
	}
	if apiVersion := servingv1.SchemeGroupVersion.String(); service.APIVersion != apiVersion || service.Kind != "Service" {
		return nil, fmt.Errorf("not a Cloud Run service manifest: want apiVersion %s and kind Service, got %q and %q",
			apiVersion, service.APIVersion, service.Kind)
	}

	spec := service.Spec.Template.Spec
	var names []string
	for _, container := range spec.Containers {
		for _, env := range container.Env {
			if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
				names = append(names, env.ValueFrom.SecretKeyRef.Name)
			}
		}
	}
	for _, volume := range spec.Volumes {
		if volume.Secret != nil {
			names = append(names, volume.Secret.SecretName)
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}
