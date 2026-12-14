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
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// DefaultLabelFilter is the Ginkgo label filter the suites use when none is
// given. Specs that change the cluster configuration, need manual steps, or
// take hours only run when selected explicitly.
const DefaultLabelFilter = "!disruptive && !manual && !extended"

// Config holds the settings shared by the FabricManagerPartitioning suites and
// fgctl. Every field can be overridden by the environment variable named in
// its comment.
type Config struct {
	DRANamespace              string        // DRA_NS
	DRARelease                string        // DRA_RELEASE
	DRAChart                  string        // DRA_CHART; relative paths are relative to the working directory
	DRAValues                 string        // DRA_VALUES; empty means helm --reuse-values
	GPUOperatorNamespace      string        // GPUOP_NS
	NVIDIADriver              string        // NVIDIADRIVER
	ClusterPolicy             string        // CLUSTERPOLICY
	DriverContainer           string        // DRIVER_CONTAINER
	FMSocket                  string        // FM_SOCKET
	TestNamespace             string        // TEST_NS
	AppLabel                  string        // value of the "app" label on every test object
	PullSecret                string        // PULL_SECRET
	PullSecretSourceNamespace string        // PULL_SECRET_SRC_NS
	NVBandwidthImage          string        // NVBW_IMAGE
	NVBandwidthBin            string        // NVBW_BIN
	PodTimeout                time.Duration // POD_TIMEOUT
	PrepareFailTimeout        time.Duration // PREPARE_FAIL_TIMEOUT
	DriverTimeout             time.Duration // DRIVER_TIMEOUT
	PluginTimeout             time.Duration // PLUGIN_TIMEOUT
	Node                      string        // NODE; empty means the first node with gpu.nvidia.com slices
	OutDir                    string        // OUT_DIR; the default is <name>/<timestamp> under TestsOutDir
}

// LoadConfig applies the environment on top of defaults. Fields left empty in
// defaults get the common defaults below.
func LoadConfig(defaults Config) Config {
	c := defaults
	c.DRANamespace = Env("DRA_NS", or(c.DRANamespace, "dra-driver-nvidia-gpu"))
	c.DRARelease = Env("DRA_RELEASE", or(c.DRARelease, "dra-driver-nvidia-gpu"))
	c.DRAChart = Env("DRA_CHART", or(c.DRAChart, "deployments/helm/dra-driver-nvidia-gpu"))
	c.DRAValues = Env("DRA_VALUES", c.DRAValues)
	c.GPUOperatorNamespace = Env("GPUOP_NS", or(c.GPUOperatorNamespace, "gpu-operator"))
	c.NVIDIADriver = Env("NVIDIADRIVER", or(c.NVIDIADriver, "default"))
	c.ClusterPolicy = Env("CLUSTERPOLICY", or(c.ClusterPolicy, "cluster-policy"))
	c.DriverContainer = Env("DRIVER_CONTAINER", or(c.DriverContainer, "nvidia-driver-ctr"))
	c.FMSocket = Env("FM_SOCKET", or(c.FMSocket, "/run/nvidia-fabricmanager/socket"))
	c.TestNamespace = Env("TEST_NS", or(c.TestNamespace, "fg-test"))
	c.AppLabel = or(c.AppLabel, "fg-test")
	c.PullSecret = Env("PULL_SECRET", or(c.PullSecret, "ngc-secret"))
	c.PullSecretSourceNamespace = Env("PULL_SECRET_SRC_NS", or(c.PullSecretSourceNamespace, "default"))
	c.NVBandwidthImage = Env("NVBW_IMAGE", or(c.NVBandwidthImage, "nvcr.io/nvidia/nv-mission-control/nvbandwidth:1.8.0"))
	c.NVBandwidthBin = Env("NVBW_BIN", or(c.NVBandwidthBin, "/usr/local/bin/nvbandwidth"))
	c.PodTimeout = EnvDuration("POD_TIMEOUT", orDuration(c.PodTimeout, 300*time.Second))
	c.PrepareFailTimeout = EnvDuration("PREPARE_FAIL_TIMEOUT", orDuration(c.PrepareFailTimeout, 180*time.Second))
	c.DriverTimeout = EnvDuration("DRIVER_TIMEOUT", orDuration(c.DriverTimeout, 1800*time.Second))
	c.PluginTimeout = EnvDuration("PLUGIN_TIMEOUT", orDuration(c.PluginTimeout, 600*time.Second))
	c.Node = Env("NODE", c.Node)
	c.OutDir = Env("OUT_DIR", filepath.Join(TestsOutDir(), or(c.OutDir, "fg-test"), time.Now().Format("20060102-150405")))
	return c
}

// TestsOutDir returns TESTS_OUT, or the tests-out directory at the root of the
// module that contains the working directory. go test runs each suite in its
// package directory, so a path relative to the working directory would put the
// output of each suite in a different place.
func TestsOutDir() string {
	if v := os.Getenv("TESTS_OUT"); v != "" {
		return v
	}
	wd, err := os.Getwd()
	if err != nil {
		return "tests-out"
	}
	for dir := wd; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, "tests-out")
		}
		if filepath.Dir(dir) == dir {
			return filepath.Join(wd, "tests-out")
		}
	}
}

// Env returns the environment variable name, or def when it is unset or empty.
func Env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// EnvDuration reads name as a Go duration ("10m") or a number of seconds
// ("600"), and returns def when it is unset or invalid.
func EnvDuration(name string, def time.Duration) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	if n, err := strconv.Atoi(v); err == nil {
		return time.Duration(n) * time.Second
	}
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	return def
}

// EnvInt returns the environment variable name as an int, or def when it is
// unset or invalid.
func EnvInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return n
	}
	return def
}

func or(v, def string) string {
	if v != "" {
		return v
	}
	return def
}

func orDuration(v, def time.Duration) time.Duration {
	if v != 0 {
		return v
	}
	return def
}
