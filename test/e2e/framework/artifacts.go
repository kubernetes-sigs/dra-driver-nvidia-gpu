/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package framework

import (
	"bytes"
	"os"
	"path/filepath"

	"sigs.k8s.io/yaml"
)

// Artifacts writes evidence files (manifests, logs, command output) to Dir.
type Artifacts struct {
	Dir string
}

// Path returns the path of artifact name.
func (a Artifacts) Path(name string) string { return filepath.Join(a.Dir, name) }

// Write saves data as artifact name. Errors are ignored: artifacts are
// evidence for review, not test results.
func (a Artifacts) Write(name string, data string) {
	_ = os.WriteFile(a.Path(name), []byte(data), 0o644)
}

// WriteYAML saves objs as a multi-document YAML artifact.
func (a Artifacts) WriteYAML(name string, objs ...any) {
	var buf bytes.Buffer
	for _, o := range objs {
		out, err := yaml.Marshal(o)
		if err != nil {
			continue
		}
		buf.WriteString("---\n")
		buf.Write(out)
	}
	a.Write(name, buf.String())
}
