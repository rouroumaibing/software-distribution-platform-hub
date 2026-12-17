// Command runner is the in-job task executor image entrypoint (issue #38,
// RUNNER-INHUB-EXECUTOR-2026-12-17). The hub-side executor launches one
// disposable Job per dispatch row with this binary as the image ENTRYPOINT
// (no command/args override — k8s_driver.go buildJob relies on it). The Job
// reads the task-level conn Secret, executes the DAG, reports progress via
// the HTTPS exec-callback channel and exits non-zero on failure.
//
// This is the exec closure only. The resident-mode surface of the retired
// standalone runner repo (controller-runtime manager, WS connector, enroll,
// upgrade ops) is intentionally gone: D-S5-1 made exec the only execution
// channel, so this binary runs exactly one job and exits.
package main

import (
	"os"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerexec/execmode"
)

// runnerVersion / buildDate are injected at build time via -ldflags
// "-X main.runnerVersion=... -X main.buildDate=..." (build/runner/build.sh).
// The image tag (SemVer.stamp) is the version identity the version matrix and
// upgrade reconciliation compare against — keep the ldflags contract intact.
var (
	runnerVersion = "dev"
	buildDate     = "dev"
)

func main() {
	_ = runnerVersion // reported via callback identity frames
	_ = buildDate
	os.Exit(execmode.Run())
}
