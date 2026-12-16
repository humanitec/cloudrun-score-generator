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

// Package cloudrun generates Google Cloud Run service manifests from Score workloads.
package cloudrun

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/score-spec/score-go/v2/score"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	servingv1 "knative.dev/serving/pkg/apis/serving/v1"
)

// Platform defines a target platform for which K8s objects are generated.
// Cloud Run is built on Knative and uses Kubernetes API specification, that's why we can use
// Kubernetes Score converter, but we need to specify the target platform as Cloud Run for specifics.
const Platform = "google-cloud-run"

// ServiceManifestKey is the key used for the Cloud Run service manifest in the Generator's output.
const ServiceManifestKey = "service"

// ServiceNameAnnotation is the workload annotation that names the Cloud Run service.
// Without it, the service is named after metadata.name.
const ServiceNameAnnotation = "google-cloud-run.score.dev/service-name"

// Generator generates a Cloud Run service manifest from a Score workload.
//
// Secrets are referenced, never stored: a secret substitution must be a gcpsm reference to an existing
// Secret Manager secret.
type Generator struct{}

var _ score.Generator = (*Generator)(nil)

// NewGenerator returns a Generator.
func NewGenerator() *Generator {
	return &Generator{}
}

// Generate generates a Cloud Run Service manifest from the score spec and the substitution map.
func (p *Generator) Generate(_ context.Context, spec *score.Workload, substitutions score.Substitutions) (map[string][]byte, error) {
	if spec == nil {
		return nil, fmt.Errorf("no workload to generate a Cloud Run service from")
	}
	if len(spec.Containers) == 0 {
		return nil, fmt.Errorf("a Cloud Run service needs at least one container")
	}

	serviceName := ServiceName(spec)
	if serviceName == "" {
		return nil, fmt.Errorf("a Cloud Run service needs a name: set metadata.name or the %s annotation", ServiceNameAnnotation)
	}
	// Cloud Run accepts DNS-1035 labels as service names.
	if errs := validation.IsDNS1035Label(serviceName); len(errs) > 0 {
		return nil, fmt.Errorf("invalid Cloud Run service name %q: %s", serviceName, strings.Join(errs, "; "))
	}

	builder := newK8sBuilder(*spec, substitutions, serviceName)

	pod, err := builder.Pod()
	if err != nil {
		return nil, fmt.Errorf("generating cloud run pod: %w", err)
	}

	if spec.Service != nil {
		if len(spec.Service.Ports) > 1 {
			return nil, fmt.Errorf("cloudrun only supports a single port, got %d ports", len(spec.Service.Ports))
		}
		containerPorts := make([]corev1.ContainerPort, 0)
		for portName, port := range spec.Service.Ports {
			portNum := int32(port.Port)
			if port.TargetPort != nil {
				portNum = int32(*port.TargetPort)
			}
			containerPort := corev1.ContainerPort{
				ContainerPort: portNum,
			}
			if portName == "http1" || portName == "h2c" {
				containerPort.Name = portName
			}
			containerPorts = append(containerPorts, containerPort)
		}
		if len(spec.Containers) > 1 {
			return nil, fmt.Errorf("cloudrun only supports ingress on a single container: ambiguous container as there are %d containers", len(spec.Containers))
		}
		container := pod.Spec.Containers[0]
		container.Ports = containerPorts
		pod.Spec.Containers[0] = container
	}

	service := servingv1.Service{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "serving.knative.dev/v1",
			Kind:       "Service",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: serviceName,
		},
		Spec: servingv1.ServiceSpec{
			ConfigurationSpec: servingv1.ConfigurationSpec{
				Template: servingv1.RevisionTemplateSpec{
					ObjectMeta: pod.ObjectMeta,
					Spec: servingv1.RevisionSpec{
						PodSpec: pod.Spec,
					},
				},
			},
		},
	}

	serviceAsBytes, err := json.Marshal(&service)
	if err != nil {
		return nil, fmt.Errorf("unable to serialize knative service to json: %w", err)
	}

	return map[string][]byte{
		ServiceManifestKey: serviceAsBytes,
	}, nil
}
