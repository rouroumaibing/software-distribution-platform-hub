package jobbuild

import (
	"fmt"
	"strings"

	sdpv1alpha1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1alpha1"
)

// Build postflight (release-package-contract.md §3 / §4).
//
// A Build task's user script produces a version package somewhere under the
// workspace. The platform must validate that package against the contract
// and hand its values.yaml back to the hub as the component's chart
// defaults — but it cannot trust the user script to do either (the script
// is per-repo; the contract is platform-wide). So the Build task's main
// command is wrapped: the user script runs first, and only if it exits 0
// does the postflight run. A postflight failure fails the Build with the
// offending contract check named, so the author sees exactly what to fix.
//
// The postflight is a POSIX sh script executed inside the task container
// (same image the user chose). It needs only tar (present in every build
// image). curl is required for the chart-values upload and, when absent,
// the upload is skipped with a warning — validation still ran. The
// values.yaml is uploaded verbatim as YAML; the hub decodes it, so the
// task image needs no YAML tooling.

// buildPostflightScript is the sh source run after a successful user script.
// Env it reads (all injected by mainContainer): SDP_ARTIFACT_DIR,
// SDP_HUB_BASE_URL, SDP_RUN_ID, SDP_RUN_TOKEN.
//
// Contract checks (release-package-contract.md §3):
//  1. exactly one *.tar.gz directly under SDP_ARTIFACT_DIR;
//  2. archive top level holds charts/ and images/;
//  3. charts/ holds exactly one *.tgz;
//  4. that tgz has a single top-level directory containing Chart.yaml + values.yaml;
//  5. images/ holds at least one *.tar.
const buildPostflightScript = `set -e
DIR="${SDP_ARTIFACT_DIR:-/workspace}"
fail() { echo "BUILD POSTFLIGHT: $*" >&2; exit 1; }

# 1. exactly one package
PACKAGES=$(find "$DIR" -maxdepth 1 -name '*.tar.gz' -type f 2>/dev/null)
COUNT=$(printf '%s\n' "$PACKAGES" | grep -c . || true)
[ "$COUNT" -eq 1 ] || fail "expected exactly one *.tar.gz directly under $DIR, found $COUNT"
PKG="$PACKAGES"

# 2. charts/ + images/ at the top level
LISTING=$(tar -tzf "$PKG") || fail "cannot list $PKG (not a gzip tar?)"
printf '%s\n' "$LISTING" | grep -q '^charts/' || fail "$PKG is missing the charts/ directory"
printf '%s\n' "$LISTING" | grep -q '^images/' || fail "$PKG is missing the images/ directory"

# 3. exactly one chart tgz
CHARTS=$(printf '%s\n' "$LISTING" | grep '^charts/[^/]*\.tgz$' || true)
CHART_COUNT=$(printf '%s\n' "$CHARTS" | grep -c . || true)
[ "$CHART_COUNT" -eq 1 ] || fail "charts/ must hold exactly one .tgz, found $CHART_COUNT"
CHART="$CHARTS"

# 4. single top-level dir with Chart.yaml + values.yaml
CHART_LISTING=$(tar -xzOf "$PKG" "$CHART" | tar -tzf -) || fail "cannot list $CHART (not a gzip tar?)"
TOPS=$(printf '%s\n' "$CHART_LISTING" | sed -n 's#^\([^/]*\)/.*#\1#p' | sort -u)
[ "$(printf '%s\n' "$TOPS" | grep -c . || true)" -eq 1 ] || fail "$CHART must have a single top-level directory, found: $TOPS"
TOP=$(printf '%s\n' "$TOPS" | head -1)
printf '%s\n' "$CHART_LISTING" | grep -qx "$TOP/Chart.yaml" || fail "$CHART is missing $TOP/Chart.yaml"
printf '%s\n' "$CHART_LISTING" | grep -qx "$TOP/values.yaml" || fail "$CHART is missing $TOP/values.yaml"

# 5. at least one image tar
IMG_COUNT=$(printf '%s\n' "$LISTING" | grep -c '^images/[^/]*\.tar$' || true)
[ "$IMG_COUNT" -ge 1 ] || fail "images/ must hold at least one .tar"

echo "BUILD POSTFLIGHT: package $PKG satisfies the release package contract"

# chart identity: name from the top-level dir, version from Chart.yaml.
# Chart.yaml / values.yaml live inside the inner chart tgz, so both are read
# by piping the inner tgz out of the package into a second tar.
CHART_VERSION=$(tar -xzOf "$PKG" "$CHART" | tar -xzOf - "$TOP/Chart.yaml" | sed -n 's/^version:[[:space:]]*//p' | head -1 | tr -d '"'"'"' \r')
[ -n "$CHART_VERSION" ] || fail "cannot read version from $TOP/Chart.yaml"

# upload values.yaml verbatim (YAML) as the component's chart defaults
if ! command -v curl >/dev/null 2>&1; then
  echo "BUILD POSTFLIGHT: curl not found in the task image; skipping chart-values upload (validation passed)" >&2
  exit 0
fi
BASE="${SDP_HUB_BASE_URL}"; RUN="${SDP_RUN_ID:-}"; TOKEN="${SDP_RUN_TOKEN:-}"
[ -n "$BASE" ] && [ -n "$RUN" ] && [ -n "$TOKEN" ] || {
  echo "BUILD POSTFLIGHT: hub base/run/token not injected; skipping chart-values upload" >&2
  exit 0
}
VALUES_FILE="$DIR/.sdp-chart-values.yaml"
mkdir -p "$DIR/.sdp" && tar -xzOf "$PKG" "$CHART" | tar -xzOf - "$TOP/values.yaml" > "$VALUES_FILE" || fail "cannot extract $TOP/values.yaml"
HTTP=$(curl -s -o /tmp/sdp-chart-values.out -w '%{http_code}' -X PUT \
  "$BASE/api/v1/runs/$RUN/chart-values?source=$(basename "$PKG")&chartName=$TOP&chartVersion=$CHART_VERSION" \
  -H "Content-Type: application/yaml" -H "Authorization: Bearer $TOKEN" \
  --data-binary "@$VALUES_FILE") || HTTP=000
case "$HTTP" in
  204) echo "BUILD POSTFLIGHT: chart values recorded ($TOP $CHART_VERSION)" ;;
  *)   echo "BUILD POSTFLIGHT: chart-values upload returned HTTP $HTTP: $(cat /tmp/sdp-chart-values.out 2>/dev/null)" >&2 ;;
esac
rm -f "$VALUES_FILE"
exit 0
`

// wrapBuildCommand wraps a Build task's user command so the postflight runs
// after it and the Build fails when the postflight fails. The user script's
// exit code is preserved when it is non-zero (the postflight must not run on
// a failed build, and must not mask the user's own failure).
func wrapBuildCommand(command []string, args []string) []string {
	userCmd := shellQuoteJoin(command, args)
	wrapped := fmt.Sprintf(`%s
rc=$?
[ "$rc" -eq 0 ] || exit "$rc"
%s
`, userCmd, buildPostflightScript)
	return []string{"sh", "-c", wrapped}
}

// shellQuoteJoin renders a command + args as a shell string with every word
// single-quoted, so the user's script path/args are passed through verbatim
// (no expansion, no injection).
func shellQuoteJoin(command []string, args []string) string {
	words := append(append([]string{}, command...), args...)
	parts := make([]string, 0, len(words))
	for _, w := range words {
		parts = append(parts, "'"+strings.ReplaceAll(w, "'", `'\''`)+"'")
	}
	return strings.Join(parts, " ")
}

// buildTaskMainCommand returns the container command of a Build task's main
// container: the user's script wrapped with the postflight. Args are folded
// into the wrapped shell string, so the returned args are always nil.
func buildTaskMainCommand(tr *sdpv1alpha1.TaskRun) (command []string, args []string) {
	command = tr.Spec.Command
	args = tr.Spec.Args
	if tr.Spec.ScriptPath != "" {
		command = []string{"sh", tr.Spec.ScriptPath}
		args = tr.Spec.ScriptArgs
	}
	return wrapBuildCommand(command, args), nil
}

// isBuildTask reports whether the TaskRun is a Build task (the only type
// that carries the postflight).
func isBuildTask(tr *sdpv1alpha1.TaskRun) bool {
	return tr.Spec.Type == sdpv1alpha1.TaskTypeBuild
}

// buildPostflightEnvNames lists the env the postflight depends on; the
// service test asserts each is present on the main container.
func buildPostflightEnvNames() []string {
	return []string{"SDP_ARTIFACT_DIR", "SDP_HUB_BASE_URL", "SDP_RUN_ID", "SDP_RUN_TOKEN"}
}
