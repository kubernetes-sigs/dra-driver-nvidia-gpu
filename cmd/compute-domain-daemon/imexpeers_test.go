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

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	nvapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/v1beta1"
)

const imexCtlLegend = `Connectivity Table Legend:
I - Invalid - Node wasn't reachable, no connection status available
N - Never Connected
R - Recovering - Connection was lost, but clean up has not yet been triggered.
D - Disconnected - Connection was lost, and clean up has been triggreed.
A - Authenticating - If GSSAPI enabled, client has initiated mutual authentication.
!V! - Version mismatch, communication disabled.
!M! - Node map mismatch, communication disabled.
!A! - Authentication error, communication disabled.
C - Connected - Ready for operation

`

// Healthy 4-node domain, as printed by `nvidia-imex-ctl -N`.
const imexCtlHealthy = imexCtlLegend + `3/18/2025 19:17:50.187
Nodes:
Node #0   - 10.76.179.115      - READY                - Version: 580.178.04
Node #1   * 10.76.183.30 *     - READY                - Version: 580.178.04
Node #2   - 10.76.184.132      - READY                - Version: 580.178.04
Node #3   - 10.76.186.255      - READY                - Version: 580.178.04

 Nodes From\To  0   1   2   3
       0        C   C   C   C
       1        C   C   C   C
       2        C   C   C   C
       3        C   C   C   C
Domain State: UP
`

// Nodes 2 and 3 still run the old driver: both halves block each other, and
// every node still reports READY.
const imexCtlVersionSplit = imexCtlLegend + `11/3/2026 10:02:11.004
Nodes:
Node #0   * 10.76.179.115 *    - READY                - Version: 580.178.04
Node #1   - 10.76.183.30       - READY                - Version: 580.178.04
Node #2   - 10.76.184.132      - READY                - Version: 580.173.02
Node #3   - 10.76.186.255      - READY                - Version: 580.173.02

 Nodes From\To  0   1   2   3
       0        C   C  !V! !V!
       1        C   C  !V! !V!
       2       !V! !V!  C   C
       3       !V! !V!  C   C
Domain State: UP
`

func TestEvaluateIMEXPeerStatus(t *testing.T) {
	tests := []struct {
		name         string
		output       string
		inconclusive bool
		wantMessage  []string
	}{
		{
			name:   "all peers connected",
			output: imexCtlHealthy,
		},
		{
			name:   "version mismatch with two peers",
			output: imexCtlVersionSplit,
			wantMessage: []string{
				"IMEX daemon (version 580.178.04) has disabled communication with 2 peer(s)",
				"node 2 (10.76.184.132): version mismatch, peer version 580.173.02",
				"node 3 (10.76.186.255): version mismatch, peer version 580.173.02",
			},
		},
		{
			name:   "same split seen from an old node",
			output: strings.Replace(strings.Replace(imexCtlVersionSplit, "* 10.76.179.115 *", "- 10.76.179.115  ", 1), "- 10.76.186.255  ", "* 10.76.186.255 *", 1),
			wantMessage: []string{
				"IMEX daemon (version 580.173.02) has disabled communication with 2 peer(s)",
				"node 0 (10.76.179.115): version mismatch, peer version 580.178.04",
				"node 1 (10.76.183.30): version mismatch, peer version 580.178.04",
			},
		},
		{
			name: "only the peer blocked the local node",
			output: imexCtlLegend + `Nodes:
Node #0   * 10.0.0.1 *         - READY                - Version: 580.178.04
Node #1   - 10.0.0.2           - READY                - Version: 580.178.04

 Nodes From\To  0   1
       0        C   C
       1       !M!  C
Domain State: UP
`,
			wantMessage: []string{"node 1 (10.0.0.2): node map mismatch"},
		},
		{
			name: "broken link between two other nodes does not affect the local node",
			output: imexCtlLegend + `Nodes:
Node #0   * 10.0.0.1 *         - READY                - Version: 580.178.04
Node #1   - 10.0.0.2           - READY                - Version: 580.178.04
Node #2   - 10.0.0.3           - READY                - Version: 580.178.04

 Nodes From\To  0   1   2
       0        C   C   C
       1        C   C  !A!
       2        C  !A!  C
Domain State: UP
`,
		},
		{
			name: "transient states during startup do not fail",
			output: imexCtlLegend + `Nodes:
Node #0   * 10.0.0.1 *         - READY                - Version: 580.178.04
Node #1   - 10.0.0.2           - UNAVAILABLE          - Version:
Node #2   - 127.0.0.2          - UNAVAILABLE          - Version:
Node #3   - 10.0.0.4           - READY                - Version: 580.178.04

 Nodes From\To  0   1   2   3
       0        C   N   N   A
       1        I   I   I   I
       2        I   I   I   I
       3        R   I   I   C
Domain State: DEGRADED
`,
		},
		{
			name: "monitoring mode markers and hostnames are tolerated, last snapshot wins",
			output: imexCtlLegend + `Nodes:
Node #0   * 10.0.0.1 *         - READY                - Version: 580.178.04    - Hostname: a
Node #1   - 10.0.0.2           - READY                - Version: 580.178.04    - Hostname: b

 Nodes From\To  0   1
       0        C   C
       1        C   C
Domain State: UP

Nodes:
Node #0   * 10.0.0.1 *         - READY                - Version: 580.178.04    - Hostname: a
Node #1   - 10.0.0.2           - *READY*              - Version: 580.173.02    - Hostname: b

 Nodes From\To  0   1
       0        C  *!V!*
       1       *!V!* C
Domain State: UP
`,
			wantMessage: []string{"node 1 (10.0.0.2): version mismatch, peer version 580.173.02"},
		},
		{
			name:         "local node not marked is inconclusive",
			inconclusive: true,
			output: imexCtlLegend + `Nodes:
Node #0   - 10.0.0.1           - READY                - Version: 580.178.04
Node #1   - 10.0.0.2           - READY                - Version: 580.173.02

 Nodes From\To  0   1
       0        C  !V!
       1       !V!  C
Domain State: UP
`,
		},
		{
			name:         "unexpected output is inconclusive",
			inconclusive: true,
			output:       "READY\n",
		},
		{
			name:         "malformed table is inconclusive",
			inconclusive: true,
			output: `Nodes:
Node #0   * 10.0.0.1 *         - READY                - Version: 580.178.04
Node #1   - 10.0.0.2           - READY                - Version: 580.173.02

 Nodes From\To  0   1
       0        C
Domain State: UP
`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := evaluateIMEXPeerStatus(tc.output)
			if tc.inconclusive {
				assert.False(t, ok)
				return
			}
			require.True(t, ok)
			if len(tc.wantMessage) == 0 {
				assert.Equal(t, imexPeerStatus{status: nvapi.ComputeDomainPeerStatusConnected}, got)
				return
			}
			assert.Equal(t, nvapi.ComputeDomainPeerStatusPeersDisabled, got.status)
			for _, want := range tc.wantMessage {
				assert.Contains(t, got.message, want)
			}
		})
	}
}

func TestEvaluateIMEXPeerStatusCapsMessage(t *testing.T) {
	var nodes, header, rows strings.Builder
	const n = 72
	for i := range n {
		local, version := "-", "580.173.02"
		if i == 0 {
			local, version = "*", "580.178.04"
		}
		fmt.Fprintf(&nodes, "Node #%d   %s 10.0.%d.%d %s    - READY    - Version: %s\n", i, local, i/250, i%250+1, local, version)
		fmt.Fprintf(&header, " %d", i)
	}
	for i := range n {
		fmt.Fprintf(&rows, "%d", i)
		for j := range n {
			cell := "C"
			if (i == 0) != (j == 0) {
				cell = "!V!"
			}
			rows.WriteString(" " + cell)
		}
		rows.WriteString("\n")
	}
	output := "Nodes:\n" + nodes.String() + "\n Nodes From\\To" + header.String() + "\n" + rows.String() + "Domain State: UP\n"

	got, ok := evaluateIMEXPeerStatus(output)
	require.True(t, ok)
	assert.Equal(t, nvapi.ComputeDomainPeerStatusPeersDisabled, got.status)
	assert.Len(t, got.message, imexPeerStatusMessageMaxLen)
	assert.True(t, strings.HasPrefix(got.message, "IMEX daemon (version 580.178.04) has disabled communication with 71 peer(s): node 1 "))
	assert.True(t, strings.HasSuffix(got.message, "..."))
}

func TestParseIMEXDomainStatus(t *testing.T) {
	status, err := parseIMEXDomainStatus(imexCtlVersionSplit)
	require.NoError(t, err)
	assert.Equal(t, 0, status.local)
	assert.Len(t, status.nodes, 4)
	assert.Equal(t, "580.173.02", status.nodes[2].version)
	assert.Equal(t, "!V!", status.links[2][0])
	assert.Equal(t, "C", status.links[3][3])
}

// installFakeIMEXCtl puts an nvidia-imex-ctl on PATH that answers `-q` with
// READY and `-N` with domainOutput (or fails if domainOutput is empty).
func installFakeIMEXCtl(t *testing.T, domainOutput string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "domain.txt"), []byte(domainOutput), 0o644))
	script := `#!/bin/sh
for arg in "$@"; do
	case "$arg" in
	-q) echo READY; exit 0 ;;
	-N) [ -s "` + dir + `/domain.txt" ] || { echo "connection refused" >&2; exit 1; }
	    cat "` + dir + `/domain.txt"; exit 0 ;;
	esac
done
exit 2
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, imexCtlBinaryName), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestQueryIMEXPeerStatus(t *testing.T) {
	tests := []struct {
		name         string
		domainOutput string
		want         imexPeerStatus
		wantOK       bool
	}{
		{
			name:         "healthy domain is connected",
			domainOutput: imexCtlHealthy,
			want:         imexPeerStatus{status: nvapi.ComputeDomainPeerStatusConnected},
			wantOK:       true,
		},
		{
			name:         "version mismatch disables peers",
			domainOutput: imexCtlVersionSplit,
			want: imexPeerStatus{
				status:  nvapi.ComputeDomainPeerStatusPeersDisabled,
				message: "IMEX daemon (version 580.178.04) has disabled communication with 2 peer(s): node 2 (10.76.184.132): version mismatch, peer version 580.173.02; node 3 (10.76.186.255): version mismatch, peer version 580.173.02",
			},
			wantOK: true,
		},
		{
			name: "failed domain query is inconclusive",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			installFakeIMEXCtl(t, tc.domainOutput)
			got, ok := queryIMEXPeerStatus(t.Context())
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

// The readiness probe only checks the local IMEX daemon: a peer that the
// daemon has disabled communication with must not make it unready.
func TestCheckIgnoresDisabledPeers(t *testing.T) {
	installFakeIMEXCtl(t, imexCtlVersionSplit)
	require.NoError(t, check(t.Context(), func() {}, &Flags{cliqueID: "test-clique"}))
}

func TestIMEXPeerStatusLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	results := []struct {
		status imexPeerStatus
		ok     bool
	}{
		{ok: false},
		{status: imexPeerStatus{status: nvapi.ComputeDomainPeerStatusPeersDisabled, message: "node 1: version mismatch"}, ok: true},
		{status: imexPeerStatus{status: nvapi.ComputeDomainPeerStatusConnected}, ok: true},
		{status: imexPeerStatus{status: nvapi.ComputeDomainPeerStatusConnected}, ok: true},
	}
	queries := 0
	query := func(context.Context) (imexPeerStatus, bool) {
		if queries >= len(results) {
			// A tick can race with the cancellation below.
			return imexPeerStatus{}, false
		}
		r := results[queries]
		queries++
		return r.status, r.ok
	}

	var updates []imexPeerStatus
	update := func(_ context.Context, status, message string) error {
		updates = append(updates, imexPeerStatus{status: status, message: message})
		if len(updates) == 2 {
			// The node is not listed yet: retried on the next tick.
			return errors.New("node not yet listed in CD (waiting for insertion)")
		}
		if len(updates) == 3 {
			cancel()
		}
		return nil
	}

	done := make(chan struct{})
	go func() {
		IMEXPeerStatusLoop(ctx, time.Millisecond, query, update)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("IMEXPeerStatusLoop did not return after its context was cancelled")
	}

	assert.GreaterOrEqual(t, queries, len(results))
	assert.Equal(t, []imexPeerStatus{
		{status: nvapi.ComputeDomainPeerStatusPeersDisabled, message: "node 1: version mismatch"},
		{status: nvapi.ComputeDomainPeerStatusConnected},
		{status: nvapi.ComputeDomainPeerStatusConnected},
	}, updates, "an inconclusive query is skipped and a failed update is retried")
}
