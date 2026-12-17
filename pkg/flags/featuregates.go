/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package flags

import (
	"fmt"
	"strings"

	"github.com/spf13/pflag"
	"github.com/urfave/cli/v2"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"
	"k8s.io/klog/v2"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

// FeatureGateConfig manages the unified feature gate registry containing both
// project-specific and standard Kubernetes feature gates.
type FeatureGateConfig struct{}

// NewFeatureGateConfig creates a new unified feature gate configuration.
func NewFeatureGateConfig() *FeatureGateConfig {
	return &FeatureGateConfig{}
}

// Flags returns the CLI flags for the unified feature gate configuration.
func (f *FeatureGateConfig) Flags() []cli.Flag {
	var fs pflag.FlagSet

	// Add the unified feature gates flag containing both project and logging features
	fs.AddFlag(&pflag.Flag{
		Name: "feature-gates",
		Usage: "A set of key=value pairs that describe feature gates for alpha/experimental features. " +
			"Options are:\n     " + strings.Join(featuregates.KnownFeatures(), "\n     "),
		Value: featuregates.FeatureGates().(pflag.Value), //nolint:forcetypeassert // No need for type check: FeatureGates is a *featuregate.featureGate, which implements pflag.Value.
	})

	var flags []cli.Flag
	fs.VisitAll(func(flag *pflag.Flag) {
		flags = append(flags, pflagToCLI(flag, "Feature Gates:"))
	})
	return flags
}

// DisableFeatureGatesUnsupportedByServer disables the default-enabled feature
// gates that require a newer Kubernetes release than the API server runs.
// Gates the user enabled explicitly, by name or through AllAlpha or AllBeta,
// are left as they are, with a warning naming the Kubernetes feature gates
// the cluster must enable for them.
func DisableFeatureGatesUnsupportedByServer(client discovery.ServerVersionInterface) error {
	info, err := client.ServerVersion()
	if err != nil {
		return fmt.Errorf("get Kubernetes server version: %w", err)
	}
	serverVersion, err := version.ParseGeneric(info.GitVersion)
	if err != nil {
		return fmt.Errorf("parse Kubernetes server version %q: %w", info.GitVersion, err)
	}

	disabled, kept, err := featuregates.DisableUnsupportedFeatureGates(serverVersion)
	if err != nil {
		return err
	}
	for _, feature := range disabled {
		klog.Warningf("Disabled default-enabled feature gate %s: it requires Kubernetes %s or later, but the API server runs %s; set %s=true explicitly to keep it enabled",
			feature, featuregates.MinKubernetesVersion(feature), info.GitVersion, feature)
	}
	for _, feature := range kept {
		kubernetesGates := featuregates.KubernetesFeatureGates(feature)
		if len(kubernetesGates) == 0 {
			klog.Warningf("Feature gate %s is enabled explicitly, but it requires Kubernetes %s or later and the API server runs %s",
				feature, featuregates.MinKubernetesVersion(feature), info.GitVersion)
			continue
		}
		klog.Warningf("Feature gate %s is enabled explicitly, but it requires Kubernetes %s or later and the API server runs %s; the cluster must enable the Kubernetes feature gates %s, otherwise the API server drops the fields they guard",
			feature, featuregates.MinKubernetesVersion(feature), info.GitVersion, strings.Join(kubernetesGates, ", "))
	}
	klog.Infof("Feature gates after checking Kubernetes %s: %#v", info.GitVersion, featuregates.ToMap())
	return nil
}
