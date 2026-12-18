// Package runnerproto is a hub-side replica of the hub<->exec-Job wire-protocol
// types defined in the in-repo exec closure's api/v1alpha1 package.
//
// Source of truth: internal/runnerexec/api/v1alpha1 (migrated from the
// runner repository in issue #38; the standalone repo is retired).
//
// What it is: the set of wire types that hub code (run service, executor,
// handlers) imports so it can serialise and decode frames without depending
// on the exec body's package tree. Import alias in hub code: runnerapi.
//
// What it is NOT: it is not internal/runnerexec, the exec body itself, and it
// is not a second source of truth. It is a derived, read-only snapshot; the
// consistency check is intra-repo: go run ./hack/protocol-contract.
//
// Consistency rules (see shared/ADR-dispatch-durable-queue.md §8):
//   - internal/runnerexec/api/v1alpha1 remains the single source of truth;
//   - when the wire protocol changes, update the source FIRST, then mirror the
//     change here (copy JSON tags and constant values verbatim, keep the
//     transitive closure complete);
//   - compatibility policy: add-only, never change an enum string value
//     (values are persisted in hub DB columns); breaking changes go through a
//     new versioned package.
//
// Do not add business logic here. Types are pure value containers for
// (de)serialization over the exec callback channel.
package runnerproto
