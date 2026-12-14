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
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/score-spec/score-go/v2/score"
	corev1 "k8s.io/api/core/v1"
	k8s "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const volumeResourceType = "volume"

// k8sBuilder builds Kubernetes objects from a Score workload.
type k8sBuilder struct {
	workload      score.Workload
	substitutions score.Substitutions
	secrets       SecretSaver
	serviceName   string
}

// newK8sBuilder returns a builder for the workload. serviceName names the secrets and file volumes.
func newK8sBuilder(workload score.Workload, substitutions score.Substitutions, secrets SecretSaver, serviceName string) *k8sBuilder {
	return &k8sBuilder{
		workload:      workload,
		substitutions: substitutions,
		secrets:       secrets,
		serviceName:   serviceName,
	}
}

func (b *k8sBuilder) EnvVar(ctx context.Context, containerName string) ([]corev1.EnvVar, error) {
	envVars := make([]corev1.EnvVar, 0)
	for name, value := range b.workload.Containers[containerName].Variables {
		placeholders := getAllPlaceholdersInString(value)

		if ref, err := b.wholeSecretRef(value, placeholders); err != nil {
			return nil, fmt.Errorf("resolving variable %s in container %s: %w", name, containerName, err)
		} else if ref != nil {
			envVars = append(envVars, corev1.EnvVar{
				Name:      name,
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: ref},
			})
			continue
		}

		placeholderStrs := map[string]string{}
		isSecret := false
		for _, placeholder := range placeholders {
			output, err := b.substitutions.Resolve(placeholder)
			if err != nil {
				return nil, err
			}
			if output.Secret != nil && output.Secret.Type == score.SecretTypeGCPSM {
				return nil, fmt.Errorf("cloud run can only reference a whole secret: the entire variable value must be a secret reference, got: %s", value)
			}
			if output.Secret != nil {
				isSecret = true
				str, err := secretValue(output.Secret)
				if err != nil {
					return nil, fmt.Errorf("resolving placeholder ${%s} in secret with name %s: %w", placeholder, name, err)
				}
				placeholderStrs[placeholder] = str
			} else if output.Value != nil {
				str, err := decodeToString(output.Value)
				if err != nil {
					return nil, fmt.Errorf("resolving placeholder ${%s}: %w", placeholder, err)
				}
				placeholderStrs[placeholder] = str
			}
		}
		replacedVal, err := replaceAllPlaceholdersInString(value, placeholderStrs)
		if err != nil {
			return nil, fmt.Errorf("resolving variable %s in container %s: %w", name, containerName, err)
		}
		if isSecret {
			// Save the secret to GSM and add the env var reference
			secretName := secretID(b.serviceName, containerName, "env", name)
			secretVersion, err := b.secrets.SaveSecret(ctx, b.serviceName, secretName, replacedVal)
			if err != nil {
				return nil, fmt.Errorf("resolving variable %s in container %s: saving secret to google secret manager: %w", name, containerName, err)
			}
			envVars = append(envVars, corev1.EnvVar{
				Name: name,
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						Key: secretVersion,
						LocalObjectReference: corev1.LocalObjectReference{
							Name: secretName,
						},
					},
				},
			})
		} else {
			envVars = append(envVars, corev1.EnvVar{
				Name:  name,
				Value: replacedVal,
			})
		}
	}
	slices.SortFunc(envVars, func(a, b corev1.EnvVar) int {
		return strings.Compare(a.Name, b.Name)
	})
	return envVars, nil
}

// Volumes builds the volumes and their mounts for each container.
//
// A volume source must be ${resources.NAME}, with NAME a resource of type volume.
// Its substitution is the whole resource, not one output: a value with a
// google-cloud-run key holding a Kubernetes volume spec, for example:
//
//	resources.data:
//	  value:
//	    google-cloud-run:
//	      csi: {driver: gcsfuse.run.googleapis.com, volumeAttributes: {bucketName: my-bucket}}
func (b *k8sBuilder) Volumes() (map[string][]corev1.VolumeMount, []corev1.Volume, error) {
	volumes := map[string]corev1.Volume{}
	volumeMounts := map[string][]corev1.VolumeMount{}

	for containerName, container := range b.workload.Containers {
		if len(container.Volumes) > 0 {
			volumeMounts[containerName] = []corev1.VolumeMount{}
		}
		for mountPath, volume := range container.Volumes {
			placeholders := getAllPlaceholdersInString(volume.Source)
			if len(placeholders) != 1 || !strings.HasPrefix(volume.Source, "${") || !strings.HasSuffix(volume.Source, "}") {
				return nil, nil, fmt.Errorf("resolving volume containers.%s.volumes.%s: source must be a placeholder referencing a volume, got \"%s\"", containerName, mountPath, volume.Source)
			}
			parts := strings.Split(placeholders[0], ".")
			if len(parts) != 2 || parts[0] != "resources" {
				return nil, nil, fmt.Errorf("resolving volume containers.%s.volumes.%s: source must be a placeholder referencing a volume, i.e. of the form ${resources.NAME} got ${%s}", containerName, mountPath, placeholders[0])
			}
			if volumeRes, exists := b.workload.Resources[parts[1]]; exists {
				if volumeRes.Type != volumeResourceType {
					return nil, nil, fmt.Errorf("resolving volume containers.%s.volumes.%s: placeholder ${%s} in source is not of type volume, got %s", containerName, mountPath, placeholders[0], volumeRes.Type)
				}
			} else {
				return nil, nil, fmt.Errorf("resolving volume containers.%s.volumes.%s: placeholder ${%s} cannot be resolved: no resource with name %s", containerName, mountPath, placeholders[0], parts[1])
			}

			volName := parts[1]

			if _, exists := volumes[volName]; !exists {
				output, err := b.substitutions.Resolve(placeholders[0])
				if err != nil {
					return nil, nil, fmt.Errorf("resolving volume resource %s: %w", placeholders[0], err)
				}
				if outputAsMap, ok := output.Value.(map[string]any); !ok {
					return nil, nil, fmt.Errorf("resolving volume resource %s: invalid output for platform %s, expected object, got %T", placeholders[0], Platform, output.Value)
				} else if volumeAsMap, ok := outputAsMap[Platform].(map[string]any); !ok {
					return nil, nil, fmt.Errorf("resolving volume resource %s: platform %s does not exist in output or is not an object", placeholders[0], Platform)
				} else {
					var k8sVolume corev1.Volume
					if err := decodeViaJSON(volumeAsMap, &k8sVolume); err != nil {
						return nil, nil, fmt.Errorf("resolving volume resource %s: unable to parse output for platform %s as k8s volume: %w", placeholders[0], Platform, err)
					}
					k8sVolume.Name = volName
					volumes[volName] = k8sVolume
				}
			}
			subPath := ""
			if volume.Path != nil {
				subPath = *volume.Path
			}

			readOnly := false
			var recursiveReadOnlyMode *corev1.RecursiveReadOnlyMode
			// Kubernetes only allows recursiveReadOnly (other than Disabled) when readOnly is true.
			if volume.ReadOnly != nil && *volume.ReadOnly {
				readOnly = true
				r := corev1.RecursiveReadOnlyIfPossible
				recursiveReadOnlyMode = &r
			}
			volumeMounts[containerName] = append(volumeMounts[containerName], corev1.VolumeMount{
				Name:              volName,
				ReadOnly:          readOnly,
				RecursiveReadOnly: recursiveReadOnlyMode,
				MountPath:         mountPath,
				SubPath:           subPath,
				MountPropagation:  nil, // Default ti "None"
				SubPathExpr:       "",  // Mutually exclusive to SubPath
			})
		}
	}
	volumesAsSlice := make([]corev1.Volume, 0, len(volumes))
	for _, volume := range volumes {
		volumesAsSlice = append(volumesAsSlice, volume)
	}
	return volumeMounts, volumesAsSlice, nil
}

func (b *k8sBuilder) ContainerFiles(ctx context.Context) (map[string][]corev1.VolumeMount, []corev1.Volume, error) {
	volumes := make([]corev1.Volume, 0)
	volumeMounts := map[string][]corev1.VolumeMount{}

	for containerName, container := range b.workload.Containers {
		dirs := map[string]map[string]*score.ContainerFile{}
		for filePath, fileObj := range container.Files {
			dir, name := path.Split(filePath)
			dir = path.Clean(dir)
			if _, exists := dirs[dir]; !exists {
				dirs[dir] = map[string]*score.ContainerFile{}
			}
			dirs[dir][name] = &fileObj
		}
		if len(dirs) == 0 {
			continue
		}

		volumeMounts[containerName] = []corev1.VolumeMount{}

		for dir, files := range dirs {
			if !path.IsAbs(dir) {
				return nil, nil, fmt.Errorf("processing containers.%s.files: \"%s\" is not an absolute path", containerName, dir)
			}
			// guranateed to be 63 characters or less to comply with DNS Label requirement
			volumeName := toSlug(fmt.Sprintf("%s-%s",
				strLastN(strings.ReplaceAll(dir, "/", "-")[1:], 32),
				strFirstN(hashStr(fmt.Sprintf("%s-%s-%s", b.serviceName, containerName, dir)), 30),
			))

			if len(files) > 1 {
				// See https://docs.cloud.google.com/run/docs/configuring/services/secrets#limitations
				return nil, nil, fmt.Errorf("more then one file specified in directory %s: cloudrun only supports mounting 1 file per directory from google secret manager(gsm), got %d (See: https://docs.cloud.google.com/run/docs/configuring/services/secrets#limitations)", dir, len(files))
			}
			var fileName string
			for fn := range files {
				fileName = fn
			}
			content, err := b.ExpandFile(*files[fileName], containerName)
			if err != nil {
				return nil, nil, err
			}
			if content.Secret == nil {
				return nil, nil, fmt.Errorf("file %s/%s: cloudrun only supports mounting files from google secret manager secrets (gsm)", dir, fileName)
			}
			fileMode, err := fileModeFromString(files[fileName].Mode)
			if err != nil {
				return nil, nil, fmt.Errorf("file mode for file %s/%s is invalid: %w", dir, fileName, err)
			}
			var secretName, secretVersion string
			if content.Secret.Type == score.SecretTypeGCPSM {
				ref, err := toSecretKeySelector(content.Secret.Ref)
				if err != nil {
					return nil, nil, fmt.Errorf("file %s/%s: %w", dir, fileName, err)
				}
				secretName, secretVersion = ref.Name, ref.Key
			} else {
				// Save the secret to GSM
				str, err := decodeToString(content.Secret.Value)
				if err != nil {
					return nil, nil, fmt.Errorf("file %s/%s: %w", dir, fileName, err)
				}
				secretName = secretID(b.serviceName, containerName, "vol", fileName)
				secretVersion, err = b.secrets.SaveSecret(ctx, b.serviceName, secretName, str)
				if err != nil {
					return nil, nil, fmt.Errorf("file %s/%s: saving secret to google secret manager: %w", dir, fileName, err)
				}
			}
			volume := corev1.Volume{
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: secretName,
						Items: []corev1.KeyToPath{
							{
								Key:  secretVersion,
								Path: fileName,
								Mode: fileMode,
							},
						},
					},
				},
				Name: volumeName,
			}
			volumeMounts[containerName] = append(volumeMounts[containerName], corev1.VolumeMount{
				Name:      volume.Name,
				ReadOnly:  true,
				MountPath: dir,
			})
			volumes = append(volumes, volume)
		}

		// Avoid arbitrary changes in order due to map -> slice conversion
		slices.SortFunc(volumeMounts[containerName], func(a, b corev1.VolumeMount) int {
			return strings.Compare(a.Name, b.Name)
		})
	}
	slices.SortFunc(volumes, func(a, b corev1.Volume) int {
		return strings.Compare(a.Name, b.Name)
	})
	return volumeMounts, volumes, nil
}

func (b *k8sBuilder) Pod(ctx context.Context) (*corev1.Pod, error) {
	volumeMounts, volumes, err := b.Volumes()
	if err != nil {
		return nil, err
	}
	fileVolumeMounts, fileVolumes, err := b.ContainerFiles(ctx)
	if err != nil {
		return nil, err
	}
	volumes = append(volumes, fileVolumes...)
	if len(volumes) == 0 {
		// Stay as true as possible to the defaults, nil rather than empty slice
		volumes = nil
	} else {
		slices.SortFunc(volumes, func(a, b corev1.Volume) int {
			return strings.Compare(a.Name, b.Name)
		})
	}
	containers := make([]corev1.Container, 0)
	for containerName, scoreContainer := range b.workload.Containers {
		envVars, err := b.EnvVar(ctx, containerName)
		if err != nil {
			return nil, err
		}
		containerVolumeMounts := make([]corev1.VolumeMount, 0)
		if _, exists := volumeMounts[containerName]; exists {
			containerVolumeMounts = append(containerVolumeMounts, volumeMounts[containerName]...)
		}
		if _, exists := fileVolumeMounts[containerName]; exists {
			containerVolumeMounts = append(containerVolumeMounts, fileVolumeMounts[containerName]...)
		}
		if len(containerVolumeMounts) == 0 {
			// Stay as true as possible to the defaults, nil rather than empty slice
			containerVolumeMounts = nil
		} else {
			// One volume can be mounted at several paths, so the name alone isn't a stable order.
			slices.SortFunc(containerVolumeMounts, func(a, b corev1.VolumeMount) int {
				return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.MountPath, b.MountPath))
			})
		}
		resReq, err := k8sResourceRequirementsFromScore(scoreContainer.Resources)
		if err != nil {
			return nil, fmt.Errorf("containers.%s: %w", containerName, err)
		}
		livenessProbe, err := k8sProbeFromScore(scoreContainer.LivenessProbe)
		if err != nil {
			return nil, fmt.Errorf("containers.%s.livenessProbe: %w", containerName, err)
		}
		readinessProbe, err := k8sProbeFromScore(scoreContainer.ReadinessProbe)
		if err != nil {
			return nil, fmt.Errorf("containers.%s.readinessProbe: %w", containerName, err)
		}

		containers = append(containers, corev1.Container{
			Name:           containerName,
			Image:          scoreContainer.Image,
			Command:        scoreContainer.Command,
			Args:           scoreContainer.Args,
			WorkingDir:     "",
			Env:            envVars,
			Resources:      resReq,
			VolumeMounts:   containerVolumeMounts,
			LivenessProbe:  livenessProbe,
			ReadinessProbe: readinessProbe,
		})
	}
	slices.SortFunc(containers, func(a, b corev1.Container) int {
		return strings.Compare(a.Name, b.Name)
	})
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{},
		Spec: corev1.PodSpec{
			Volumes:    volumes,
			Containers: containers,
		},
	}, nil
}

// ExpandFile returns the SubValue that can be used as the value of
// the file.
//
// A file with a secret in it is a direct secret. Only direct secrets are supported.
func (b *k8sBuilder) ExpandFile(file score.ContainerFile, containerName string) (*score.SubValue, error) {
	if file.Content == nil {
		return nil, fmt.Errorf("content missing")
	}
	if file.NoExpand != nil && *file.NoExpand {
		return &score.SubValue{Value: *file.Content}, nil
	}
	placeholders := getAllPlaceholdersInString(*file.Content)
	placeholderStrs := map[string]string{}
	isOutputSecret := false
	for _, placeholder := range placeholders {
		output, err := b.substitutions.Resolve(placeholder)
		if err != nil {
			return nil, err
		}
		if output.Secret != nil && output.Secret.Type == score.SecretTypeGCPSM {
			if len(placeholders) != 1 || *file.Content != "${"+placeholder+"}" {
				return nil, fmt.Errorf("cloud run can only reference a whole secret: the entire file content must be a secret reference")
			}
			return &score.SubValue{Secret: output.Secret}, nil
		}
		if output.Secret != nil {
			if placeholderStrs[placeholder], err = secretValue(output.Secret); err != nil {
				return nil, fmt.Errorf("resolving placeholder ${%s}: %w", placeholder, err)
			}
			isOutputSecret = true
		} else if output.Value != nil {
			if placeholderStrs[placeholder], err = decodeToString(output.Value); err != nil {
				return nil, fmt.Errorf("resolving placeholder ${%s}: %w", placeholder, err)
			}
		}
	}
	expandedFile, err := replaceAllPlaceholdersInString(*file.Content, placeholderStrs)
	if err != nil {
		return nil, err
	}
	if isOutputSecret {
		return &score.SubValue{Secret: &score.SecretRef{Value: expandedFile, Type: score.SecretTypeDirect}}, nil
	}
	return &score.SubValue{Value: expandedFile}, nil
}

// wholeSecretRef returns a secret key selector when the value is exactly one placeholder resolving to a gcpsm
// secret reference, and nil otherwise.
func (b *k8sBuilder) wholeSecretRef(value string, placeholders []string) (*corev1.SecretKeySelector, error) {
	if len(placeholders) != 1 || value != "${"+placeholders[0]+"}" {
		return nil, nil
	}
	output, err := b.substitutions.Resolve(placeholders[0])
	if err != nil {
		return nil, err
	}
	if output.Secret == nil || output.Secret.Type != score.SecretTypeGCPSM {
		return nil, nil
	}
	ref, err := toSecretKeySelector(output.Secret.Ref)
	if err != nil {
		return nil, fmt.Errorf("resolving placeholder ${%s}: %w", placeholders[0], err)
	}
	return ref, nil
}

// toSecretKeySelector converts a Secret Manager secret `projects/PROJECT/secrets/SECRET[/versions/VERSION]` into
// a k8s secret key reference.
func toSecretKeySelector(ref string) (*corev1.SecretKeySelector, error) {
	parts := strings.Split(ref, "/")
	valid := (len(parts) == 4 || len(parts) == 6 && parts[4] == "versions" && parts[5] != "") &&
		parts[0] == "projects" && parts[1] != "" && parts[2] == "secrets" && parts[3] != ""
	if !valid {
		return nil, fmt.Errorf("invalid secret reference %q: want projects/PROJECT/secrets/SECRET[/versions/VERSION]", ref)
	}
	version := "latest"
	if len(parts) == 6 {
		version = parts[5]
	}
	return &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: strings.Join(parts[:4], "/")},
		Key:                  version,
	}, nil
}

// secretValue returns the value of a secret.
func secretValue(secret *score.SecretRef) (string, error) {
	switch secret.Type {
	case score.SecretTypeDirect:
		if secret.Value == nil {
			return "", fmt.Errorf("direct secret has no value")
		}
		return decodeToString(secret.Value)
	default:
		// gcpsm references are mapped to Cloud Run secret references before values are expanded.
		// Other secret stores are not supported by Cloud Run.
		return "", fmt.Errorf("unsupported secret type %q: Cloud Run only supports %q and %q secrets", secret.Type, score.SecretTypeGCPSM, score.SecretTypeDirect)
	}
}

func k8sResourceRequirementsFromScore(resources *score.ContainerResources) (corev1.ResourceRequirements, error) {
	var resourceReqs corev1.ResourceRequirements
	if resources != nil {
		var err error
		if resources.Requests != nil {
			resourceReqs.Requests, err = k8sResourceListFromScore(resources.Requests)
			if err != nil {
				return corev1.ResourceRequirements{}, fmt.Errorf("converting resources.requests%w", err)
			}
		}
		if resources.Limits != nil {
			resourceReqs.Limits, err = k8sResourceListFromScore(resources.Limits)
			if err != nil {
				return corev1.ResourceRequirements{}, fmt.Errorf("converting resources.limits%w", err)
			}
		}
	}
	return resourceReqs, nil
}

func k8sProbeFromScore(scoreProbe *score.ContainerProbe) (*corev1.Probe, error) {
	if scoreProbe == nil {
		return nil, nil
	}
	probe := corev1.Probe{}
	if httpGet := scoreProbe.HttpGet; httpGet != nil {
		probeHandler := corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path: httpGet.Path,
				Port: intstr.FromInt32(int32(httpGet.Port)),
			},
		}
		if httpGet.Host != nil {
			probeHandler.HTTPGet.Host = *httpGet.Host
		}
		if httpGet.Scheme != nil {
			probeHandler.HTTPGet.Scheme = corev1.URIScheme(*httpGet.Scheme)
		}

		if len(httpGet.HttpHeaders) > 0 {
			headers := make([]corev1.HTTPHeader, 0, len(httpGet.HttpHeaders))
			for _, header := range httpGet.HttpHeaders {
				headers = append(headers, corev1.HTTPHeader{Name: header.Name, Value: header.Value})
			}
			probeHandler.HTTPGet.HTTPHeaders = headers
		}
		probe.ProbeHandler = probeHandler

	} else if scoreProbe.Exec != nil {
		probe.ProbeHandler = corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: scoreProbe.Exec.Command,
			},
		}
	} else {
		return &corev1.Probe{}, fmt.Errorf("only \"httpGet\" and \"exec\" probes supported")
	}
	return &probe, nil
}

func k8sResourceListFromScore(input *score.ResourcesLimits) (corev1.ResourceList, error) {
	var err error
	output := corev1.ResourceList{}
	if input.Cpu != nil {
		output["cpu"], err = k8s.ParseQuantity(*input.Cpu)
		if err != nil {
			return nil, fmt.Errorf(".cpu: %w", err)
		}
	}
	if input.Memory != nil {
		output["memory"], err = k8s.ParseQuantity(*input.Memory)
		if err != nil {
			return nil, fmt.Errorf(".memory: %w", err)
		}
	}
	return output, nil
}

func fileModeFromString(mode *string) (*int32, error) {
	if mode == nil {
		return nil, nil
	}
	parsedMode, err := strconv.ParseInt(*mode, 8, 32)
	if err != nil {
		return nil, fmt.Errorf("expected octal number, got \"%s\": %w", *mode, err)
	}
	return new(int32(parsedMode)), nil
}

func strFirstN(s string, n int) string {
	l := len(s)
	if n > l {
		return s
	}
	return s[:n]
}

func strLastN(s string, n int) string {
	l := len(s)
	if n > l {
		return s
	}
	return s[l-n:]
}

func hashStr(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}
