#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Holds cloud-init's network datasource stage until the NoCloud seed answers.
#
# Production nodes boot with `ds=nocloud-net;s=<seed-url>` on the kernel
# command line (the iPXE `cloud-init-ds` variable). If the network is down at
# that moment -- a DPU or HBN wedge -- cloud-init tries the seed once, gives
# up, and pins the instance to DataSourceNone for good: no user-data, no
# capiPreKubeadmCommands, no nvke-agent. Nothing later in boot re-attempts the
# fetch. See https://github.com/dsx-ai-factory/nvke/issues/609.
#
# nvke-cloud-init-seed-wait.service runs this script before cloud-init's
# network stage. It parses `s=` from the kernel command line, exits at once
# unless that is an http(s) URL, then GETs <seed>/meta-data -- the same object
# cloud-init is about to fetch -- every PROBE_INTERVAL seconds for up to
# MAX_WAIT seconds. The first answer finishes the unit and cloud-init proceeds.
# When the bound expires the script still exits 0: the node then boots exactly
# as it would without this unit and lands on DataSourceNone.
#
# Nothing is written, deleted or remembered: no sentinel, no counter, no
# `cloud-init clean`, nothing under /var/lib/cloud. A healthy node pays one
# HTTP request that cloud-init was about to make anyway.
#
# The NVKE_SEEDWAIT_TEST_* overrides exist for the test suite; production
# always uses the defaults.

set -euo pipefail

CMDLINE="${NVKE_SEEDWAIT_TEST_CMDLINE:-/proc/cmdline}"
PYTHON="${NVKE_SEEDWAIT_TEST_PYTHON:-python3}"

readonly DEFAULT_MAX_WAIT_SECONDS=900
readonly DEFAULT_PROBE_INTERVAL_SECONDS=15
readonly DEFAULT_PROBE_TIMEOUT_SECONDS=5

log() {
  echo "cloud-init-seed-wait: $*"
}

# number_or_default prints value when it is a non-negative integer and
# fallback otherwise, so a malformed test override cannot turn the bound into
# an arithmetic error or a negative sleep.
number_or_default() {
  local value="$1" fallback="$2"
  if [[ "${value}" =~ ^[0-9]+$ ]]; then
    printf '%s' "${value}"
  else
    printf '%s' "${fallback}"
  fi
}

MAX_WAIT_SECONDS="$(number_or_default "${NVKE_SEEDWAIT_TEST_MAX_WAIT_SECONDS:-}" "${DEFAULT_MAX_WAIT_SECONDS}")"
PROBE_INTERVAL_SECONDS="$(number_or_default "${NVKE_SEEDWAIT_TEST_INTERVAL_SECONDS:-}" "${DEFAULT_PROBE_INTERVAL_SECONDS}")"
PROBE_TIMEOUT_SECONDS="$(number_or_default "${NVKE_SEEDWAIT_TEST_PROBE_TIMEOUT_SECONDS:-}" "${DEFAULT_PROBE_TIMEOUT_SECONDS}")"

# seed_from_cmdline prints the s= value of the ds=nocloud[-net] kernel
# argument, if any. The iPXE chain writes `ds=nocloud-net;s=<url>`; cloud-init
# also treats `ds=nocloud` with an http(s) seed as a network datasource, so
# both spellings count. grub escapes the separator as `\;` and /proc/cmdline
# can keep that spelling, so normalize it before splitting the token.
seed_from_cmdline() {
  local tok rest pair pairs toks=()
  read -ra toks <"${CMDLINE}" 2>/dev/null || true
  for tok in "${toks[@]}"; do
    tok="${tok//\\;/;}"
    case "${tok}" in
      ds=nocloud|ds=nocloud\;*|ds=nocloud-net|ds=nocloud-net\;*)
        rest="${tok#ds=}"
        local IFS=';'
        read -ra pairs <<<"${rest}"
        for pair in "${pairs[@]}"; do
          case "${pair}" in
            s=*) printf '%s' "${pair#s=}"; return 0 ;;
          esac
        done
        ;;
    esac
  done
  return 0
}

# seed_answers checks that the seed URL serves meta-data. python3 is baked
# into the image; curl and wget are not, so the probe is a stdlib urllib call.
# Any status outside 2xx/3xx counts as not ready, the same as a connection
# failure: cloud-init would fail to use that response too.
seed_answers() {
  local url="$1"
  "${PYTHON}" - "${url}" "${PROBE_TIMEOUT_SECONDS}" <<'PYEOF' >/dev/null 2>&1
import sys
import urllib.request

url = sys.argv[1]
timeout = float(sys.argv[2])
try:
    with urllib.request.urlopen(url, timeout=timeout) as response:
        sys.exit(0 if 200 <= response.status < 400 else 1)
except Exception:
    sys.exit(1)
PYEOF
}

main() {
  local seed
  seed="$(seed_from_cmdline)"
  case "${seed}" in
    http://*|https://*)
      ;;
    "")
      log "no s= seed URL on the kernel command line; nothing to wait for"
      exit 0
      ;;
    *)
      # /cidata, file:// and other local seeds have nothing the network probe
      # can wait for: either cloud-init already used them or retrying will
      # never help.
      log "seed '${seed}' is not an http(s) URL; nothing to wait for"
      exit 0
      ;;
  esac

  # cloud-init joins the seed prefix and the file name with a forward slash. A
  # query or fragment in s= is not part of that prefix; strip both so the
  # probe URL stays well-formed, then drop a trailing slash before joining.
  local base="${seed%%#*}"
  base="${base%%\?*}"
  local url="${base%/}/meta-data"

  SECONDS=0
  local attempt=0
  while :; do
    attempt=$((attempt + 1))
    if seed_answers "${url}"; then
      log "${url} answered on attempt ${attempt}; letting cloud-init continue"
      exit 0
    fi
    if (( attempt == 1 && MAX_WAIT_SECONDS > 0 )); then
      log "${url} is not reachable yet; probing every ${PROBE_INTERVAL_SECONDS}s for up to ${MAX_WAIT_SECONDS}s"
    fi
    if (( SECONDS >= MAX_WAIT_SECONDS )); then
      log "${url} did not answer within ${MAX_WAIT_SECONDS}s (${attempt} attempts); letting cloud-init continue"
      exit 0
    fi
    local remaining=$((MAX_WAIT_SECONDS - SECONDS))
    if (( remaining < PROBE_INTERVAL_SECONDS )); then
      sleep "${remaining}"
    else
      sleep "${PROBE_INTERVAL_SECONDS}"
    fi
  done
}

main "$@"
