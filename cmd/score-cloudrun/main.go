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

// Command score-cloudrun generates Google Cloud Run service manifests from Score
// workloads.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/score-spec/score-go/v2/score"
	"sigs.k8s.io/yaml"

	cloudrun "github.com/humanitec/cloudrun-score-generator"
)

const usage = `score-cloudrun generates Google Cloud Run service manifests from Score workloads.

Usage:
  score-cloudrun generate --file score.yaml [--substitutions subs.yaml] [--service-name NAME] [--output yaml|json]

Commands:
  generate  Print the Cloud Run service manifest for a Score workload.

Run "score-cloudrun COMMAND --help" for the flags of a command.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// usageError is an error in how the command was called. It exits with code 2.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usageErrorf(format string, args ...any) error {
	return usageError{msg: fmt.Sprintf(format, args...)}
}

// run runs the command line args and returns the exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}

	var err error
	switch args[0] {
	case "generate":
		err = runGenerate(ctx, args[1:], stdout, stderr)
	case "help", "-h", "-help", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return 0
	default:
		err = usageErrorf("unknown command %q", args[0])
	}

	var uerr usageError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, &uerr):
		_, _ = fmt.Fprintf(stderr, "score-cloudrun: %v\nRun \"score-cloudrun --help\" for usage.\n", err)
		return 2
	default:
		_, _ = fmt.Fprintf(stderr, "score-cloudrun: %v\n", err)
		return 1
	}
}

// newFlagSet returns a flag set for the command that reports parse errors as usage errors.
func newFlagSet(name, synopsis string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "Usage: score-cloudrun %s\n\n%s\n\nFlags:\n", name, synopsis)
		fs.PrintDefaults()
	}
	return fs
}

// parse parses args into fs and rejects positional arguments.
func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{msg: err.Error()}
	}
	if fs.NArg() > 0 {
		return usageErrorf("%s: unexpected arguments: %s", fs.Name(), strings.Join(fs.Args(), " "))
	}
	return nil
}

func runGenerate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("generate", `Generates the Cloud Run service manifest for a Score workload, as YAML or JSON.

Only ${resources.*} placeholders are resolved. The Score specification must be normalized.

Secrets must already be stored in Google Secret Manager: a secret substitution is a gcpsm
reference, which the manifest references.`, stderr)
	file := fs.String("file", "", "Score workload file, YAML or JSON (required)")
	subsFile := fs.String("substitutions", "", "substitutions file, YAML or JSON: a map of placeholders, such as resources.db.host, to {value: ...} or {secret: {type: gcpsm, ref: projects/PROJECT/secrets/SECRET[/versions/VERSION]}}")
	serviceName := fs.String("service-name", "", "Cloud Run service name, instead of the workload's annotation or metadata.name")
	output := fs.String("output", "yaml", "output format: yaml or json")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *file == "" {
		return usageErrorf("generate: --file is required")
	}
	if *output != "yaml" && *output != "json" {
		return usageErrorf("generate: --output must be yaml or json, got %q", *output)
	}

	var workload score.Workload
	if err := readFile(*file, &workload); err != nil {
		return err
	}
	substitutions := score.Substitutions{}
	if *subsFile != "" {
		if err := readFile(*subsFile, &substitutions); err != nil {
			return err
		}
	}
	if *serviceName != "" {
		workload = cloudrun.WithServiceName(workload, *serviceName)
	}

	manifests, err := cloudrun.NewGenerator().Generate(ctx, &workload, substitutions)
	if err != nil {
		return err
	}
	manifest := manifests[cloudrun.ServiceManifestKey]
	if *output == "yaml" {
		if manifest, err = yaml.JSONToYAML(manifest); err != nil {
			return fmt.Errorf("converting the manifest to yaml: %w", err)
		}
	} else {
		manifest = append(manifest, '\n')
	}
	if _, err := stdout.Write(manifest); err != nil {
		return fmt.Errorf("writing the manifest: %w", err)
	}
	return nil
}

// readFile decodes the YAML or JSON file at path into out.
func readFile(path string, out any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
