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

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func scrapeMetrics(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	NewLegacyPrometheusHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status code: got %d, want %d", rec.Code, http.StatusOK)
	}
	return rec.Body.String()
}

func TestSetTaintedDevices(t *testing.T) {
	resetDRARequestMetricsForTest()

	xid := TaintSeries{Key: "gpu.nvidia.com/xid", Effect: "NoSchedule"}
	lost := TaintSeries{Key: "gpu.nvidia.com/gpu-lost", Effect: "NoExecute"}
	known := []TaintSeries{xid, lost}

	SetTaintedDevices("node-1", "gpu.nvidia.com", known, map[TaintSeries]int{xid: 2})
	body := scrapeMetrics(t)
	for _, want := range []string{
		`nvidia_dra_tainted_devices{driver="gpu.nvidia.com",effect="NoSchedule",node="node-1",taint_key="gpu.nvidia.com/xid"} 2`,
		`nvidia_dra_tainted_devices{driver="gpu.nvidia.com",effect="NoExecute",node="node-1",taint_key="gpu.nvidia.com/gpu-lost"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %s\nfull output:\n%s", want, body)
		}
	}

	// Cleared taints must drop back to 0, not disappear.
	SetTaintedDevices("node-1", "gpu.nvidia.com", known, nil)
	body = scrapeMetrics(t)
	want := `nvidia_dra_tainted_devices{driver="gpu.nvidia.com",effect="NoSchedule",node="node-1",taint_key="gpu.nvidia.com/xid"} 0`
	if !strings.Contains(body, want) {
		t.Fatalf("metrics output missing %s\nfull output:\n%s", want, body)
	}
}
