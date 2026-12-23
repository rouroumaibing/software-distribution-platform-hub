// Package exec holds the exec body: the code that runs inside the
// one-shot Job the hub launches (image software-distribution-platform-runner,
// entry cmd/runner). It connects to the target cluster or host itself and
// materialises one execution segment as task Jobs there, then reports
// progress back to the hub over the HTTPS callback channel.
//
// What lives here:
//
//   - api/v1  — wire protocol between hub and exec body. Both binaries
//     import this one package. Dependency direction is enforced by
//     hack/wire-boundary.sh.
//   - execmode      — the exec body's main loop (cmd/runner → execmode.Run),
//     dispatching on SDP_ENV_TYPE (kubernetes | vm).
//   - jobbuild      — constructs the task Job object for a DAG node.
//
// What it is NOT:
//
//   - It is not the hub side. The hub's claim/launch/cleanup logic lives in
//     internal/executor, which never imports this package's loop.
//
// The "runner" in the package and image name is historical: the standalone
// runner repository was retired (issue #38) and its exec closure moved here.
// The image name is kept because EXEC_IMAGE is a deployment contract.
package exec
