#!/usr/bin/env bash
# wire-boundary.sh — enforce the hub<->exec protocol package boundaries.
#
# hub and exec both import internal/runner/exec/api/v1 directly. A shared
# package cannot express the dependency direction on its own, so this script
# pins it:
#
#   1. The hub binary must not depend on the exec body's implementation
#      packages (execmode / jobbuild / config). Those pull in golang.org/x/crypto
#      and target-cluster client code the hub has no business shipping.
#   2. The protocol package must stay a leaf: it may import only the standard
#      library and the two Kubernetes value packages its types embed. Any
#      project-internal import here would silently drag exec (or hub) code into
#      the other binary.
#
# Usage: ./hack/wire-boundary.sh   (exit 0 = clean, exit 1 = violation)
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

MODULE="github.com/rouroumaibing/software-distribution-platform-hub"
PROTOCOL_PKG="${MODULE}/internal/runner/exec/api/v1"
HUB_BIN="./cmd/hub"
EXEC_BODY_PKGS_RE="${MODULE}/internal/runner/exec/(execmode|jobbuild|config)$"
# Everything the protocol package is allowed to import. stdlib is detected by
# the absence of a dot in the first path segment.
PROTOCOL_ALLOWLIST_RE='^(encoding/json|k8s\.io/api/core/v1|k8s\.io/apimachinery/pkg/apis/meta/v1)$'

fail=0

# --- 1. hub binary must not reach the exec body -------------------------------
if ! deps="$(go list -deps "${HUB_BIN}")"; then
	echo "wire-boundary: go list -deps ${HUB_BIN} failed (import cycle or broken build)" >&2
	exit 1
fi
# grep exit codes: 0 = match, 1 = no match (fine), >=2 = grep itself failed
# (bad regex, unreadable input). Only 1 is allowed to fall through.
set +e
violations="$(echo "${deps}" | grep -E "${EXEC_BODY_PKGS_RE}")"
rc=$?
set -e
if [ "${rc}" -ge 2 ]; then
	echo "wire-boundary: grep on hub deps failed (rc=${rc})" >&2
	exit 1
fi
if [ -n "${violations}" ]; then
	echo "wire-boundary: hub binary depends on exec body packages:" >&2
	echo "${violations}" | sed 's/^/  /' >&2
	fail=1
fi

# --- 2. protocol package must stay a leaf --------------------------------------
# go list itself failing (import cycle, missing package) is a violation: a
# cycle through the protocol package is exactly the drift this gate exists for.
if ! proto_imports="$(go list -f '{{join .Imports "\n"}}' "${PROTOCOL_PKG}")"; then
	echo "wire-boundary: go list ${PROTOCOL_PKG} failed (import cycle or broken build)" >&2
	exit 1
fi
while IFS= read -r imp; do
	[ -z "${imp}" ] && continue
	case "${imp}" in
	*.*) ;; # has a dot in first segment -> external or project import
	*) continue ;;
	esac
	if [ "${imp}" = "${PROTOCOL_PKG}" ]; then
		continue
	fi
	if ! echo "${imp}" | grep -Eq "${PROTOCOL_ALLOWLIST_RE}"; then
		echo "wire-boundary: protocol package imports non-allowlisted package: ${imp}" >&2
		fail=1
	fi
done <<< "${proto_imports}"

# --- 3. no stale imports of the retired snapshot path -------------------------
set +e
stale="$(grep -rl 'internal/runner/hub"' --include='*.go' . 2>/dev/null)"
rc=$?
set -e
if [ "${rc}" -ge 2 ]; then
	echo "wire-boundary: stale-path grep failed (rc=${rc})" >&2
	exit 1
fi
if [ -n "${stale}" ]; then
	echo "wire-boundary: stale import of retired internal/runner/hub snapshot:" >&2
	echo "${stale}" | sed 's/^/  /' >&2
	fail=1
fi

if [ "${fail}" -ne 0 ]; then
	exit 1
fi
echo "wire-boundary: ok"
