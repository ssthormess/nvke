// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedWaitScript is the script under test, relative to this package.
var seedWaitScript = func() string {
	abs, err := filepath.Abs(filepath.Join("..", "cloud-init-seed-wait.sh"))
	if err != nil {
		panic(err)
	}
	return abs
}()

// seedWaitFixture describes the node the script boots on.
type seedWaitFixture struct {
	cmdline      string // /proc/cmdline content
	probeCodes   []int  // exit code of each probe; the last one repeats
	maxWait      string // test override; "" uses the script's default
	probeEvery   string // test override; "" uses the script's default
	probeTimeout string // test override; "" uses the script's default
}

// runSeedWait runs cloud-init-seed-wait.sh against f. Fake python3, cloud-init
// and systemctl binaries sit in a private bin directory and append every
// invocation to the returned call logs, so a test can never touch the real
// host or wait out a real probe interval.
func runSeedWait(t *testing.T, f seedWaitFixture) (stdout, stderr string, probes, cloudInitCalls, systemctlCalls []string, err error) {
	t.Helper()
	root := t.TempDir()

	bin := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))

	cmdline := filepath.Join(root, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte(f.cmdline), 0o644))

	codes := filepath.Join(root, "codes")
	var lines []string
	for _, code := range f.probeCodes {
		lines = append(lines, fmt.Sprintf("%d", code))
	}
	require.NoError(t, os.WriteFile(codes, []byte(strings.Join(lines, "\n")+"\n"), 0o644))

	probeLog := filepath.Join(root, "probes.log")
	cloudInitLog := filepath.Join(root, "cloud-init.log")
	systemctlLog := filepath.Join(root, "systemctl.log")

	writeFake(t, bin, "python3", `#!/usr/bin/env bash
printf '%s\n' "$*" >> "${PROBE_LOG}"
count="$(cat "${PROBE_COUNT}" 2>/dev/null || printf '0')"
count=$((count + 1))
printf '%s\n' "${count}" > "${PROBE_COUNT}"
code="$(sed -n "${count}p" "${PROBE_CODES}")"
if [[ -z "${code}" ]]; then
  code="$(tail -n 1 "${PROBE_CODES}")"
fi
exit "${code:-1}"
`)
	writeFake(t, bin, "cloud-init", `#!/usr/bin/env bash
printf '%s\n' "$*" >> "${CLOUD_INIT_LOG}"
exit 0
`)
	writeFake(t, bin, "systemctl", `#!/usr/bin/env bash
printf '%s\n' "$*" >> "${SYSTEMCTL_LOG}"
exit 0
`)

	cmd := exec.CommandContext(t.Context(), "bash", seedWaitScript)
	cmd.Env = append(os.Environ(),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"NVKE_SEEDWAIT_TEST_CMDLINE="+cmdline,
		"NVKE_SEEDWAIT_TEST_PYTHON="+filepath.Join(bin, "python3"),
		"NVKE_SEEDWAIT_TEST_MAX_WAIT_SECONDS="+f.maxWait,
		"NVKE_SEEDWAIT_TEST_INTERVAL_SECONDS="+f.probeEvery,
		"NVKE_SEEDWAIT_TEST_PROBE_TIMEOUT_SECONDS="+f.probeTimeout,
		"PROBE_LOG="+probeLog,
		"PROBE_COUNT="+filepath.Join(root, "probe-count"),
		"PROBE_CODES="+codes,
		"CLOUD_INIT_LOG="+cloudInitLog,
		"SYSTEMCTL_LOG="+systemctlLog,
	)
	var out, errOut strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	runErr := cmd.Run()
	return out.String(), errOut.String(), readCalls(t, probeLog), readCalls(t, cloudInitLog), readCalls(t, systemctlLog), runErr
}

// writeFake installs an executable fake binary named name into dir.
func writeFake(t *testing.T, dir, name, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755))
}

// readCalls returns the lines a fake binary logged, or nil when it never ran.
func readCalls(t *testing.T, path string) []string {
	t.Helper()
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimRight(string(content), "\n"), "\n")
}

// seededWaitCmdline is the kernel command line a production node boots with.
const seededWaitCmdline = "BOOT_IMAGE=/vmlinuz root=LABEL=cloudimg-rootfs ds=nocloud-net;s=http://carbide-pxe.forge/api/v0/cloud-init/ console=ttyS0,115200"

// TestSeedWaitSkipsSeedsItCannotProbe asserts that a command line with no
// http(s) NoCloud seed exits at once without probing or touching cloud-init.
func TestSeedWaitSkipsSeedsItCannotProbe(t *testing.T) {
	for _, cmdline := range []string{
		"BOOT_IMAGE=/vmlinuz root=LABEL=root ro",
		"ds=nocloud-net;s= ro",
		"ds=nocloud-net;s=ftp://seed.example/nocloud ro",
		"ds=nocloud;s=file:///cidata ro",
		"ds=nocloud;s=/cidata ro",
		"ds=nocloud;s=seed://local ro",
	} {
		t.Run(cmdline, func(t *testing.T) {
			stdout, stderr, probes, cloudInitCalls, systemctlCalls, err := runSeedWait(t, seedWaitFixture{cmdline: cmdline})
			require.NoError(t, err, stderr)
			assert.Empty(t, probes)
			assert.Empty(t, cloudInitCalls)
			assert.Empty(t, systemctlCalls)
			assert.Contains(t, stdout, "nothing to wait for")
		})
	}
}

// TestSeedWaitProbesSeedOnce asserts that a healthy node pays exactly one
// request for <seed>/meta-data and proceeds.
func TestSeedWaitProbesSeedOnce(t *testing.T) {
	for _, seed := range []string{
		"http://seed.example/nocloud/",
		"https://seed.example/nocloud/",
	} {
		t.Run(seed, func(t *testing.T) {
			stdout, stderr, probes, cloudInitCalls, _, err := runSeedWait(t, seedWaitFixture{
				cmdline:    "ds=nocloud-net;s=" + seed + " ro",
				probeCodes: []int{0},
			})
			require.NoError(t, err, stderr)
			require.Len(t, probes, 1)
			assert.Equal(t, "- "+strings.TrimSuffix(seed, "/")+"/meta-data 5", probes[0])
			assert.Contains(t, stdout, "answered on attempt 1")
			assert.Empty(t, cloudInitCalls)
		})
	}
}

// TestSeedWaitJoinsMetaDataURL asserts how s= becomes the probe URL: the
// trailing slash is normalized, a query or fragment is stripped, the port
// survives, and both ds=nocloud spellings and grub's escaped separator work.
func TestSeedWaitJoinsMetaDataURL(t *testing.T) {
	for cmdline, wantURL := range map[string]string{
		"ds=nocloud-net;s=http://seed.example/nocloud ro":                 "http://seed.example/nocloud/meta-data",
		"ds=nocloud-net;s=http://seed.example/nocloud/ ro":                "http://seed.example/nocloud/meta-data",
		"ds=nocloud-net;s=http://seed.example/nocloud?token=abc ro":       "http://seed.example/nocloud/meta-data",
		"ds=nocloud-net;s=http://seed.example/nocloud#frag ro":            "http://seed.example/nocloud/meta-data",
		"ds=nocloud-net;s=http://seed.example/nocloud/?tok=1#frag ro":     "http://seed.example/nocloud/meta-data",
		"ds=nocloud-net;s=http://seed.example:8443/nocloud/?a=b&c=d ro":   "http://seed.example:8443/nocloud/meta-data",
		"ds=nocloud;s=http://seed.example/nocloud/ ro":                    "http://seed.example/nocloud/meta-data",
		"ds=nocloud-net\\;s=http://seed.example/nocloud/ ro":              "http://seed.example/nocloud/meta-data",
		"BOOT_IMAGE=/vmlinuz ds=nocloud-net;s=http://seed.example/n ro":   "http://seed.example/n/meta-data",
		"ds=nocloud-net;s=http://seed.example/a/b/?tok=1#frag ds=nocloud": "http://seed.example/a/b/meta-data",
	} {
		t.Run(cmdline, func(t *testing.T) {
			_, stderr, probes, _, _, err := runSeedWait(t, seedWaitFixture{
				cmdline:    cmdline,
				probeCodes: []int{0},
			})
			require.NoError(t, err, stderr)
			require.Len(t, probes, 1)
			assert.Equal(t, "- "+wantURL+" 5", probes[0])
		})
	}
}

// TestSeedWaitRetriesUntilSeedAnswers asserts the bounded loop keeps probing
// and proceeds as soon as an attempt succeeds.
func TestSeedWaitRetriesUntilSeedAnswers(t *testing.T) {
	stdout, stderr, probes, cloudInitCalls, _, err := runSeedWait(t, seedWaitFixture{
		cmdline:    seededWaitCmdline,
		probeCodes: []int{1, 1, 0},
		maxWait:    "30",
		probeEvery: "0",
	})
	require.NoError(t, err, stderr)
	require.Len(t, probes, 3)
	assert.Equal(t, "- http://carbide-pxe.forge/api/v0/cloud-init/meta-data 5", probes[0])
	assert.Contains(t, stdout, "answered on attempt 3")
	assert.Empty(t, cloudInitCalls)
}

// TestSeedWaitBoundExpiryProceeds asserts that an unreachable seed exits 0
// after the first probe once the bound is spent: the node then boots exactly
// like today instead of the unit failing or blocking indefinitely.
func TestSeedWaitBoundExpiryProceeds(t *testing.T) {
	for _, code := range []int{1, 22, 127} {
		t.Run(fmt.Sprintf("probe exits %d", code), func(t *testing.T) {
			stdout, stderr, probes, cloudInitCalls, systemctlCalls, err := runSeedWait(t, seedWaitFixture{
				cmdline:    seededWaitCmdline,
				probeCodes: []int{code},
				maxWait:    "0",
				probeEvery: "0",
			})
			require.NoError(t, err, stderr)
			require.Len(t, probes, 1)
			assert.Contains(t, stdout, "did not answer within 0s (1 attempts)")
			assert.Contains(t, stdout, "letting cloud-init continue")
			assert.Empty(t, cloudInitCalls)
			assert.Empty(t, systemctlCalls)
		})
	}
}

// TestSeedWaitProbeTimeoutOverride asserts the probe timeout is passed to
// python and that a malformed override falls back to the production default.
func TestSeedWaitProbeTimeoutOverride(t *testing.T) {
	for value, want := range map[string]string{
		"2":     "2",
		"bogus": "5",
		"-1":    "5",
		"0":     "0",
	} {
		t.Run(value, func(t *testing.T) {
			_, stderr, probes, _, _, err := runSeedWait(t, seedWaitFixture{
				cmdline:      seededWaitCmdline,
				probeCodes:   []int{0},
				probeTimeout: value,
			})
			require.NoError(t, err, stderr)
			require.Len(t, probes, 1)
			assert.True(t, strings.HasSuffix(probes[0], " "+want), probes[0])
		})
	}
}

// TestSeedWaitEmptyCmdlineIsNotAnError asserts an unreadable or empty seed
// source behaves like no seed: exit 0 without a probe.
func TestSeedWaitEmptyCmdlineIsNotAnError(t *testing.T) {
	stdout, stderr, probes, _, _, err := runSeedWait(t, seedWaitFixture{})
	require.NoError(t, err, stderr)
	assert.Empty(t, probes)
	assert.Contains(t, stdout, "nothing to wait for")
}

// TestSeedWaitServiceOrdering pins the ordering that makes the unit useful and
// safe: before cloud-init's network stage, not after network-online.target
// (which that stage itself precedes on Ubuntu, so ordering after it would be a
// cycle), and enabled through cloud-init.target so it only runs with cloud-init.
func TestSeedWaitServiceOrdering(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "nvke-cloud-init-seed-wait.service"))
	require.NoError(t, err)
	unit := string(content)

	for _, want := range []string{
		"DefaultDependencies=no",
		"Before=cloud-init.service cloud-init-network.service",
		"ExecStart=-/usr/lib/nvke/cloud-init-seed-wait.sh",
		"TimeoutStartSec=16min",
		"WantedBy=cloud-init.target",
	} {
		assert.Contains(t, unit, want)
	}
	assert.NotContains(t, unit, "\nAfter=network-online.target")
	assert.NotContains(t, unit, "\nWants=network-online.target")
}
