# cloudrun-score-generator

A Go library that turns a [Score](https://score.dev) workload into a
[Google Cloud Run](https://cloud.google.com/run) service manifest
(`serving.knative.dev/v1` `Service`). This manifest can be applied with `gcloud run services replace`.

Secrets are referenced, never written into the manifest: they live in Google Secret Manager,
and the substitutions point to them.

`cloudrun.Generator` implements the `score.Generator` interface from
[`github.com/score-spec/score-go/v2/score`](https://github.com/score-spec/score-go/tree/v2), so it
can be combined with any `score.Normalizer` and `score.Provisioner`.

## Installation

As a library:

```sh
go get github.com/humanitec/cloudrun-score-generator@latest
```

As a command line tool:

```sh
go install github.com/humanitec/cloudrun-score-generator/cmd/score-cloudrun@latest
```

The root package is named `cloudrun`, not after the module path, so you refer to it as `cloudrun.Generator`.

## Usage

Given a Score file:

```yaml
apiVersion: score.dev/v1b1
metadata:
  name: hello-world
containers:
  main:
    image: ghcr.io/example/hello-world:latest
    variables:
      DB_HOST: ${resources.db.host}
      DB_PASSWORD: ${resources.db.password}
service:
  ports:
    http1:
      port: 8080
resources:
  db:
    type: postgres
```

load it, provide substitutions for its `${resources.*}` placeholders, and generate the manifest:

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/score-spec/score-go/v2/score"
	"sigs.k8s.io/yaml"

	cloudrun "github.com/humanitec/cloudrun-score-generator"
)

func main() {
	ctx := context.Background()

	src, err := os.ReadFile("score.yaml")
	if err != nil {
		log.Fatal(err)
	}
	var workload score.Workload
	if err := yaml.Unmarshal(src, &workload); err != nil {
		log.Fatal(err)
	}

	// Substitutions normally come from your score.Provisioner: one entry per ${resources.*} placeholder.
	substitutions := score.Substitutions{
		"resources.db.host":     {Value: "10.0.0.5"},
		"resources.db.password": {Secret: &score.SecretRef{
			Type: score.SecretTypeGCPSM,
			Ref:  "projects/my-gcp-project/secrets/db-password/versions/1",
		}},
	}

	var gen score.Generator = cloudrun.NewGenerator()
	manifests, err := gen.Generate(ctx, &workload, substitutions)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(string(manifests[cloudrun.ServiceManifestKey]))
}
```

`Generate` returns a map with one entry, `cloudrun.ServiceManifestKey`, which holds the service
manifest as JSON. In this example `DB_HOST` is set as a plain value. `DB_PASSWORD` references
version 1 of the `db-password` secret through `secretKeyRef`.

### Substitutions

Each key in `score.Substitutions` is a placeholder expression without the surrounding `${}`, for
example `resources.db.host`. Only `resources.*` placeholders are resolved. Replace any other
placeholders, such as `${metadata.name}`, before calling `Generate` (it should be a part of Normalization).

A `score.SubValue` holds either:

- `Value`: a plain value. Values that aren't strings are encoded as JSON.
- `Secret`: a reference to an existing Secret Manager secret, of type `score.SecretTypeGCPSM`
  (`gcpsm`), with `SecretRef.Ref` set to `projects/PROJECT/secrets/SECRET/versions/VERSION`, or
  `projects/PROJECT/secrets/SECRET` for the latest version.

A variable or file whose whole value is one `gcpsm` placeholder, such as
`DATABASE_URL: ${resources.db.uri}`, references that secret version from the manifest. Cloud Run can
only reference a whole secret, so a `gcpsm` placeholder can't be combined with other text or
placeholders. To use a composite value such as a connection string, have the resource output it as a
single secret, or pass the parts as separate variables and assemble them in the container.

Other variables are set as plain values. Files are always mounted from Secret Manager, so a file's
content must be one `gcpsm` placeholder (see [Limitations](#limitations)).

### Service name

The service is named after `metadata.name`, unless the workload has the
`google-cloud-run.score.dev/service-name` annotation (`cloudrun.ServiceNameAnnotation`). Use
`cloudrun.WithServiceName` to set it, for example to deploy one workload to several environments:

```go
workload = cloudrun.WithServiceName(workload, "hello-world-dev")
```

`cloudrun.ServiceName(&workload)` returns the name the generator will use.

### Secrets

The service's identity needs access to the secrets the manifest references. `cloudrun.ReferencedSecrets`
lists them, as `projects/PROJECT/secrets/SECRET`, for example to grant
`roles/secretmanager.secretAccessor` before deploying:

```go
secrets, err := cloudrun.ReferencedSecrets(manifests[cloudrun.ServiceManifestKey])
```

### Volumes

A volume source must be `${resources.NAME}`, where `NAME` is a resource of type `volume`. Its
substitution is the whole resource: a value with a `google-cloud-run` key holding a Kubernetes
volume spec. For example, to mount a Cloud Storage bucket:

```go
substitutions["resources.data"] = score.SubValue{Value: map[string]any{
	"google-cloud-run": map[string]any{
		"csi": map[string]any{
			"driver":           "gcsfuse.run.googleapis.com",
			"volumeAttributes": map[string]any{"bucketName": "my-bucket"},
		},
	},
}}
```

## Limitations

Cloud Run limitations:

- **Ports:** at most one port. If the workload has a `service`, it can have only one container.
  Name the port `http1` or `h2c` to choose the protocol.
- **Files:** file content can only be mounted from a Secret Manager secret, and only one file per
  directory ([details](https://cloud.google.com/run/docs/configuring/services/secrets#limitations)).

## Command line tool

`score-cloudrun generate` prints the service manifest as YAML, or as JSON with `--output json`.
The workload and the substitutions are read from YAML or JSON files.
The substitutions file maps placeholders to values, in the format of `score.Substitutions`:

```yaml
resources.db.host:
  value: 10.0.0.5
resources.db.password:
  secret:
    type: gcpsm
    ref: projects/my-gcp-project/secrets/db-password/versions/1
```

The tool runs no normalizer or provisioner. Only `${resources.*}` placeholders are resolved.

```sh
score-cloudrun generate --file score.yaml --substitutions subs.yaml --service-name hello-world-dev > service.yaml
gcloud run services replace service.yaml --region europe-west1
```

Run `score-cloudrun --help` or `score-cloudrun generate --help` for all flags. The tool exits
with code 2 for usage errors and 1 for other errors.
