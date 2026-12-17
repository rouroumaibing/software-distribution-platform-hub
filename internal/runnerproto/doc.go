// Package runnerproto is a hub-side replica of the hub<->exec-Job wire-protocol
// types defined in the in-repo exec closure's api/v1alpha1 package.
//
// Source of truth: internal/runnerexec/api/v1alpha1 (migrated from the
// runner repository in issue #38; the standalone repo is retired).
//
// This package is a derived snapshot, NOT a second source of truth. The
// consistency check is intra-repo: go run ./hack/protocol-contract.
//
// Consistency rules (see shared/ADR-dispatch-durable-queue.md §10):
//   - internal/runnerexec/api/v1alpha1 remains the single source of truth;
//   - when the wire protocol changes, update the source FIRST, then mirror the
//     change here (copy JSON tags and constant values verbatim, keep the
//     transitive closure complete);
//   - compatibility policy: add-only, never change an enum string value
//     (values are persisted in hub DB columns); breaking changes go through a
//     new versioned package.
//
// Do not add business logic here. Types are pure value containers for
// (de)serialization over the gateway connection.
package runnerproto
