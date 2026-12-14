# test/e2e

End-to-end suite for `dra-driver-nvidia-gpu` using Go + Ginkgo v2. Covers eight
DRA allocation scenarios driven by CEL selectors and embedded YAML templates.

## Coverage

| # | Test | What it validates |
|---|---|---|
| 1 | `[install]` | `gpu.nvidia.com` driver publishes a ResourceSlice with productName / driverVersion / memory. |
| 2 | `[cel/productName]` | CEL regex on `productName` schedules a pod onto a matching GPU. |
| 3 | `[cel/driverVersion]` | CEL semver `compareTo(semver(X)) >= 0` on `driverVersion`. |
| 4 | `[cel/memory]` | CEL quantity compare on `capacity.memory` at a 90% threshold. |
| 5 | `[sharing]` | N pods share a single `ResourceClaim` (time-slicing outcome). |
| 6 | `[negative]` | Unmatchable selector leaves the pod Pending with no allocation. |
| 7 | `[consumable-shares/unlimited]` | Multiple pods share the same GPU concurrently with `--consumable-shares=unlimited`. |
| 8 | `[consumable-shares/memory]` | Multiple pods with explicit fractional memory requests share the same GPU with `--consumable-shares=memory`. |

The suite detects GPU product / driver / memory from the published
`ResourceSlice` at `BeforeSuite`, so it adapts to whatever hardware the CI
harness provisions (T4, L4, A10, A100, H100, etc.).

## Prerequisites

- Kubernetes cluster with `DynamicResourceAllocation` enabled.
- GPU Operator installed (minimal mode is fine) so node-feature-discovery
  labels the node with `nvidia.com/gpu.product`, `nvidia.com/gpu.memory`,
  etc.
- DRA driver installed (`dra-driver-nvidia-gpu` chart or equivalent).
- `kubectl` on PATH; current context pointing at the target cluster.

## Running

```bash
make test-e2e                                   # from the repo root
go test -mod=vendor -tags=e2e -v -timeout=30m ./test/e2e -ginkgo.v   # directly
```

`$ARTIFACTS/junit_01.xml` is produced by `-ginkgo.junit-report`, which Prow
picks up automatically when `runner.sh` sets `ARTIFACTS`.

`make test-e2e` runs only the `test/e2e` package. The suites in its
subdirectories, described below, have their own targets.

## FabricManagerPartitioning suites

Two more Ginkgo suites test the `FabricManagerPartitioning` feature gate. CI
doesn't run them, because they need hardware that the CI lanes don't have:

| Suite | Cases | Test namespace | Make target |
|---|---|---|---|
| `fmpartitioning` | Full GPUs (`gpu.nvidia.com`) on Fabric Manager partitions | `fm-test` | `make test-e2e-fm-partitioning` |
| `fmvfio` | VFIO passthrough pods and KubeVirt VMs (`vfio.gpu.nvidia.com`) on partitions | `fm-vfio-test` | `make test-e2e-fm-vfio` |

The suites change the cluster in `KUBECONFIG`. They create pods, claim
templates, and VMs in their test namespace, and the disruptive specs restart
the GPU kubelet plugin or the GPU driver. Use a dedicated test cluster.

### Requirements

- An HGX node with NVSwitch, such as B200 or H200, with the GPU driver managed
  by the GPU Operator (an `NVIDIADriver` CR or the `ClusterPolicy`) and Fabric
  Manager in `FABRIC_MODE=1`.
- The DRA driver installed with Helm, with the feature gates that the suite
  expects. `fmpartitioning` checks the gates of the group in `GROUP`: `A`
  (`DynamicMIG`, `NVMLDeviceHealthCheck`, `FabricManagerPartitioning`), `B`
  (`PassthroughSupport`, `MPSSupport`, `FabricManagerPartitioning`), or `C`
  (`MPSSupport`, `NVMLDeviceHealthCheck`, `FabricManagerPartitioning`).
  `fmvfio` expects `PassthroughSupport`, `FabricManagerPartitioning`, and
  `DeviceMetadata`.
- For `fmvfio`: IOMMU enabled, MIG disabled, no host process holding a GPU
  open (for example, `dcgm-exporter`), and KubeVirt with the `Root` and
  `GPUsWithDRA` feature gates. The VM specs also need `ssh`, `ssh-keygen`, and
  `virtctl` on the machine that runs the suite.
- `helm` for `fgctl enable-gates` and `fgctl restore-gates`.

### Running

`fgctl` sets up the cluster for the suites. Run it from the repo root:

```bash
export KUBECONFIG=~/.kube/<cluster> NODE=<gpu-node>

go run ./test/e2e/fgctl enable-gates A          # helm upgrade with a gate preset: A, B, C, or vfio
go run ./test/e2e/fgctl -y fm-mode 1            # NVFM_CONFIG_FABRIC_MODE=1, wait for the driver
GROUP=A make test-e2e-fm-partitioning           # preflight, then every workload spec
make test-e2e-fm-partitioning E2E_FM_LABEL_FILTER=partition-2
go run ./test/e2e/fgctl restore-gates           # back to the gates saved by enable-gates

go run ./test/e2e/fgctl enable-gates vfio
make test-e2e-fm-vfio
make test-e2e-fm-vfio E2E_FM_LABEL_FILTER=mode-switch
```

`fgctl list-partitions` shows the node's GPUs, partitions, and Fabric Manager
state. `fgctl cleanup` deletes the test workloads of both suites after an
interrupted run.

With an empty `E2E_FM_LABEL_FILTER`, the suites run
`!disruptive && !manual && !extended`: preflight and the workload specs. Select
the other specs by label:

- `disruptive`: changes the Fabric Manager mode or restarts the driver
  container. Run these one at a time, for example
  `E2E_FM_LABEL_FILTER=mode-revert`.
- `manual`: needs a manual step first, for example a node reboot
  (`E2E_FM_LABEL_FILTER=after-reboot`).
- `extended`: long-running cases, for example VMs with 1, 4, or 8 GPUs
  (`E2E_FM_LABEL_FILTER=vm-4`).

The workload specs run in order and share one preflight. If preflight fails,
the first workload spec fails with the preflight errors and the rest are
skipped. Each spec deletes its workloads when it ends, and the suite deletes
every test workload in its namespace at the end.

The targets default to a 24-hour timeout (`E2E_FM_TIMEOUT`). All output goes
to `tests-out` at the repo root, which git ignores. Set `TESTS_OUT` to use
another directory.

| Path | Contents |
|---|---|
| `tests-out/junit-<suite>.xml` | JUnit report of the last `make` run of the suite |
| `tests-out/<suite>/<timestamp>/` | Evidence of one run: topology, manifests, `describe` dumps, `nvidia-smi` and `nvbandwidth` output, plugin logs, and the VM SSH key and guest logs for `fmvfio` |
| `tests-out/fgctl/` | `fgctl` logs, and the gates that `enable-gates` saves for `restore-gates` |

### Settings

All settings are read from the environment.

| Variable | Default | Purpose |
|---|---|---|
| `KUBECONFIG` | `~/.kube/config` | Cluster under test |
| `NODE` | First node with `gpu.nvidia.com` slices | Node under test |
| `GROUP` | `A` | Gates that `fmpartitioning` preflight expects: `A`, `B`, or `C` |
| `DRA_NS`, `DRA_RELEASE` | `dra-driver-nvidia-gpu` | DRA driver namespace and Helm release |
| `DRA_CHART` | `deployments/helm/dra-driver-nvidia-gpu` | Chart for `fgctl enable-gates` and `restore-gates` |
| `DRA_VALUES` | Empty (`helm --reuse-values`) | Values file for `fgctl enable-gates` and `restore-gates` |
| `GATES_STATE` | `$TESTS_OUT/fgctl/gates-before.json` | Where `enable-gates` saves the gates that `restore-gates` restores |
| `GPUOP_NS`, `NVIDIADRIVER`, `CLUSTERPOLICY`, `DRIVER_CONTAINER` | `gpu-operator`, `default`, `cluster-policy`, `nvidia-driver-ctr` | GPU Operator object that sets the driver env, and the driver container |
| `FM_SOCKET`, `FMPM_CMD` | `/run/nvidia-fabricmanager/socket`, `fmpm -l --unix-domain-socket $FM_SOCKET` | Partition listing in the driver container |
| `FM_LOG`, `FM_CFG` | `/var/log/fabricmanager.log`, `/usr/share/nvidia/nvswitch/fabricmanager.cfg` | Fabric Manager log and config in the driver container (`fmvfio`) |
| `FM_RESTART_CMD` | Empty (spec skipped) | Command that restarts Fabric Manager (`fm-restart`) |
| `TEST_NS` | `fm-test`, `fm-vfio-test` | Workload namespace |
| `PULL_SECRET`, `PULL_SECRET_SRC_NS` | `ngc-secret`; `default` or `$DRA_NS` | Pull secret copied into the test namespace |
| `NVBW_IMAGE`, `NVBW_BIN` | `nvcr.io/nvidia/nv-mission-control/nvbandwidth:1.8.0`, `/usr/local/bin/nvbandwidth` | Workload image |
| `POD_TIMEOUT`, `PREPARE_FAIL_TIMEOUT`, `PLUGIN_TIMEOUT`, `DRIVER_TIMEOUT` | `300` (`600` for `fmvfio`), `180`, `600`, `1800` seconds | Wait limits, in seconds or as a Go duration such as `10m` |
| `TESTS_OUT` | `tests-out` at the repo root | Output directory of the suites and `fgctl` |
| `OUT_DIR` | `$TESTS_OUT/<suite>/<timestamp>` | Evidence directory of one run |

`fmvfio` also reads these VM settings:

| Variable | Default | Purpose |
|---|---|---|
| `KUBEVIRT_NS` | `kubevirt` | KubeVirt namespace |
| `VM_IMAGE` | `quay.io/containerdisks/fedora:44` | VM container disk |
| `VM_MEMORY`, `VM_CPUS`, `VM_DATA_DISK` | `64Gi`, `16`, `100Gi` | VM resources |
| `VM_FIRMWARE` | `bios` | `bios` or `efi` |
| `GUEST_MODE` | `full` | `full` installs the guest driver and runs `nvbandwidth`; `lspci` only counts the GPUs |
| `GUEST_DRIVER_VERSION` | Host driver version | Guest driver package version |
| `GUEST_NVBW_IMAGE` | `docker.io/gilbertfl/nvbandwidth:latest` | `nvbandwidth` image in the guest |
| `PARTITION_ID` | First partition of the size | Partition for the `vfio-pod` and `vm` specs |
| `RELEASE_TIMEOUT`, `VM_BOOT_TIMEOUT`, `GUEST_SETUP_TIMEOUT` | `300`, `900`, `2700` seconds | Wait limits |

## Layout

```
test/e2e/
├── README.md
├── suite_test.go              # Ginkgo bootstrap + GPU detection
├── gpu_allocation_test.go     # 8 It() specs
├── fmpartitioning/            # FabricManagerPartitioning full-GPU suite (not in CI)
├── fmvfio/                    # FabricManagerPartitioning VFIO and KubeVirt suite (not in CI)
├── fgctl/                     # cluster setup CLI for the FabricManagerPartitioning suites
└── framework/
    ├── client.go              # k8s client factory
    ├── gpu.go                 # ResourceSlice -> GPUDetails
    ├── manifests.go           # embed + render specs/*.tmpl
    ├── wait.go                # pod/claim polling helpers
    ├── cluster.go, config.go, # FabricManagerPartitioning suites: cluster access, settings,
    │   claims.go, ...         #   claim builders, topology, GPU Operator driver control
    └── specs/                 # embedded YAML templates
        ├── consumable-shares-memory.yaml.tmpl
        ├── consumable-shares-unlimited.yaml.tmpl
        ├── driver-version.yaml.tmpl
        ├── error-handling.yaml.tmpl
        ├── memory-size.yaml.tmpl
        ├── product-type.yaml.tmpl
        └── timeslicing.yaml.tmpl
```
