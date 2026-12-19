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

package metrics

import "k8s.io/component-base/metrics"

var taintedDevices = metrics.NewGaugeVec(
	&metrics.GaugeOpts{
		Namespace: "nvidia_dra",
		Name:      "tainted_devices",
		Help: "Current number of devices carrying a health taint, by taint key and effect. " +
			"A device can carry several taints, so do not sum across taint_key.",
	},
	[]string{"node", "driver", "taint_key", "effect"},
)

// TaintSeries identifies one nvidia_dra_tainted_devices series.
type TaintSeries struct {
	Key    string
	Effect string
}

// SetTaintedDevices sets every known (key, effect) series, using 0 when no
// device carries that taint. All known series are set on every call instead
// of Reset + Set, so a scrape never sees missing series and cleared taints
// go back to 0.
func SetTaintedDevices(node, driver string, known []TaintSeries, counts map[TaintSeries]int) {
	Register()
	for _, s := range known {
		taintedDevices.WithLabelValues(node, driver, s.Key, s.Effect).Set(float64(counts[s]))
	}
}
