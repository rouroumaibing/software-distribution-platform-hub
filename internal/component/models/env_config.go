package models

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// ComponentEnvConfig is one environment's values document for a component:
// the per-environment configuration a deployment consumes, versioned as an
// append-only sequence (monotonic per component+environment, mirroring
// PipelineVersion). A run pins the version it was launched with.
//
// Two bodies live on each row:
//
//   - Overrides: the keys the user explicitly set for this environment.
//     Only these are sent to the deployment (as a values file); keys the
//     user never set fall back to the chart's own defaults. Removing a key
//     from Overrides therefore means "use the chart default again", not
//     "remove the key from the deployment".
//   - BaseChartValues: a snapshot of the component's chart defaults
//     (ComponentChartValues.Values) taken when this version was saved. It is
//     the baseline the console compares the current defaults against to mark
//     keys the chart has gained ("new") since the user last saved.
//
// Secret values are never stored here. A key whose value must be secret is
// carried as a reference under SecretRefs; the referenced Kubernetes Secret
// pre-exists in the target cluster and the chart consumes it via secretKeyRef.
type ComponentEnvConfig struct {
	ID            uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	ComponentID   uuid.UUID `gorm:"type:uuid;not null;uniqueIndex:idx_component_env_configs_scope_version" json:"componentId"`
	EnvironmentID uuid.UUID `gorm:"type:uuid;not null;uniqueIndex:idx_component_env_configs_scope_version" json:"environmentId"`
	Version       int       `gorm:"not null;uniqueIndex:idx_component_env_configs_scope_version" json:"version"`
	Comment       string    `gorm:"size:512" json:"comment,omitempty"`

	Overrides       datatypes.JSON `gorm:"not null" json:"overrides"`
	BaseChartValues datatypes.JSON `gorm:"not null" json:"baseChartValues"`
	// SecretRefs maps a values key to the credential reference that supplies
	// it: {"db.password": {"ref": "<credential id>", "secret": "<k8s secret name>", "key": "<secret data key>"}}.
	SecretRefs datatypes.JSON `gorm:"not null" json:"secretRefs"`

	CreatedBy *string   `gorm:"size:128" json:"createdBy,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

func (ComponentEnvConfig) TableName() string { return "component_env_configs" }

// ComponentChartValues is a component's current chart defaults: the
// values.yaml of the version package its latest successful Build produced.
// One row per component, overwritten on every successful build. It is
// component-scoped (not per environment) because the defaults belong to the
// package, and every environment of the component renders against the same
// document; environments differ only in their overrides.
type ComponentChartValues struct {
	ComponentID uuid.UUID `gorm:"type:uuid;primaryKey" json:"componentId"`
	// Values is the decoded values.yaml as a nested document.
	Values datatypes.JSON `gorm:"not null" json:"values"`
	// Source records where this document came from: the run and the chart
	// package it was extracted from.
	Source       string     `gorm:"size:512" json:"source,omitempty"`
	ChartName    string     `gorm:"size:128" json:"chartName,omitempty"`
	ChartVersion string     `gorm:"size:64" json:"chartVersion,omitempty"`
	LastRunID    *uuid.UUID `gorm:"type:uuid" json:"lastRunId,omitempty"`
	UpdatedAt    time.Time  `json:"updatedAt"`
}

func (ComponentChartValues) TableName() string { return "component_chart_values" }

// SecretRef is one values key's credential reference. Ref points at the hub
// credential store entry; Secret/Key name the Kubernetes Secret the deploy
// step materializes so the chart can consume it with secretKeyRef.
type SecretRef struct {
	Ref    string `json:"ref"`
	Secret string `json:"secret"`
	Key    string `json:"key"`
}

// ValuesDoc is a decoded values document: nested string-keyed maps with
// scalar leaves. Values arrive from YAML and leave as YAML, so the decode is
// deliberately permissive (leaves stay whatever the YAML parser produced).
type ValuesDoc map[string]any

// DecodeValues parses a stored values body. An empty body is an empty doc,
// not an error — a fresh environment has no values yet.
func DecodeValues(raw datatypes.JSON) (ValuesDoc, error) {
	out := ValuesDoc{}
	if len(raw) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode values: %w", err)
	}
	return out, nil
}

// EncodeValues serializes a values document. A nil doc encodes as an empty
// object so the NOT NULL column always carries a valid document.
func EncodeValues(doc ValuesDoc) (datatypes.JSON, error) {
	if doc == nil {
		doc = ValuesDoc{}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("encode values: %w", err)
	}
	return datatypes.JSON(raw), nil
}

// DecodeSecretRefs parses the secret-reference map. Empty → empty map.
func DecodeSecretRefs(raw datatypes.JSON) (map[string]SecretRef, error) {
	out := map[string]SecretRef{}
	if len(raw) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode secret refs: %w", err)
	}
	return out, nil
}

// EncodeSecretRefs serializes the secret-reference map (nil → "{}").
func EncodeSecretRefs(refs map[string]SecretRef) (datatypes.JSON, error) {
	if refs == nil {
		refs = map[string]SecretRef{}
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, fmt.Errorf("encode secret refs: %w", err)
	}
	return datatypes.JSON(raw), nil
}

// ---------- merge（纯函数：默认值 ⊕ 覆盖值） ----------

// MergeValues overlays overrides onto defaults and returns the effective
// document plus the dotted paths that came from overrides. Merge is deep
// for nested maps: an override that sets image.tag keeps image.repository
// from defaults. A nil leaf in overrides removes the key from the result
// (explicit removal, distinct from "not overridden").
//
// Pure — no DB, no clock — so the merge contract is unit-testable on its
// own. Both inputs are left untouched (nested maps are copied on write).
func MergeValues(defaults, overrides ValuesDoc) (merged ValuesDoc, overriddenPaths []string) {
	merged = deepCopy(defaults)
	paths := make([]string, 0)
	for k, v := range overrides {
		applyOverride(merged, k, v, "", &paths)
	}
	return merged, paths
}

// applyOverride writes one override entry into dst at path prefix+k. Nested
// maps merge key by key; a nil value deletes the key; anything else replaces.
func applyOverride(dst ValuesDoc, k string, v any, prefix string, paths *[]string) {
	full := k
	if prefix != "" {
		full = prefix + "." + k
	}
	if v == nil {
		delete(dst, k)
		*paths = append(*paths, full)
		return
	}
	if sub, ok := v.(map[string]any); ok {
		next, ok := dst[k].(map[string]any)
		if !ok || next == nil {
			next = map[string]any{}
			dst[k] = next
		}
		for sk, sv := range sub {
			applyOverride(next, sk, sv, full, paths)
		}
		// A nested map override is itself a user intent at the parent path.
		*paths = append(*paths, full)
		return
	}
	dst[k] = v
	*paths = append(*paths, full)
}

func deepCopy(src ValuesDoc) ValuesDoc {
	out := ValuesDoc{}
	for k, v := range src {
		if m, ok := v.(map[string]any); ok {
			out[k] = map[string]any(deepCopy(m))
			continue
		}
		out[k] = v
	}
	return out
}

// FlattenValues renders a values document as dotted-path → scalar string
// pairs, the shape the trigger-time ${KEY} substitution and the run params
// consume. Nested maps are walked; non-scalar leaves (lists) are skipped —
// they cannot be expressed as a single substitution value.
func FlattenValues(doc ValuesDoc) map[string]string {
	out := map[string]string{}
	flattenInto(doc, "", out)
	return out
}

func flattenInto(doc ValuesDoc, prefix string, out map[string]string) {
	for k, v := range doc {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		switch t := v.(type) {
		case map[string]any:
			flattenInto(t, path, out)
		case string:
			out[path] = t
		case bool, int, int64, float64:
			out[path] = fmt.Sprint(t)
		}
	}
}

// ---------- keys relative to the component's chart defaults ----------

// leafPaths returns every dotted path of doc that is a scalar leaf (lists
// count as leaves: they are addressable by one path even though
// FlattenValues skips them as substitution sources).
func leafPaths(doc ValuesDoc) map[string]struct{} {
	out := map[string]struct{}{}
	var walk func(prefix string, d ValuesDoc)
	walk = func(prefix string, d ValuesDoc) {
		for k, v := range d {
			path := k
			if prefix != "" {
				path = prefix + "." + k
			}
			if sub, ok := v.(map[string]any); ok {
				walk(path, sub)
				continue
			}
			out[path] = struct{}{}
		}
	}
	walk("", doc)
	return out
}

// UnknownKeys lists the override paths that the chart's defaults do not
// declare. Such keys would be silently ignored by helm, so Save rejects
// them. A nil override (explicit deletion) is also checked: deleting a key
// the chart does not have is equally a no-op.
//
// An override path is known when it names a chart leaf exactly, or when it
// is an ancestor of chart leaves — the latter is how a nil override removes
// a whole subtree ({"resources": null} against resources.limits.cpu), which
// MergeValues treats as a legal explicit deletion and must not be rejected
// here. A path *below* a leaf (resources.limits.cpu.units) stays unknown:
// the chart declares no such nesting.
func UnknownKeys(chartValues, overrides ValuesDoc) []string {
	known := leafPaths(chartValues)
	var out []string
	for path := range leafPaths(overrides) {
		if _, ok := known[path]; ok {
			continue
		}
		if hasDescendant(known, path) {
			continue
		}
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

// hasDescendant reports whether any path in known sits below prefix.
func hasDescendant(known map[string]struct{}, prefix string) bool {
	p := prefix + "."
	for k := range known {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

// NewKeys lists the default paths the chart gained since base was
// snapshotted (present in current, absent in base).
func NewKeys(base, current ValuesDoc) []string {
	b := leafPaths(base)
	var out []string
	for path := range leafPaths(current) {
		if _, ok := b[path]; !ok {
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out
}

// StaleKeys lists the override paths the chart no longer declares — the
// user's override outlived the key it targeted.
func StaleKeys(chartValues, overrides ValuesDoc) []string {
	return UnknownKeys(chartValues, overrides)
}

// ---------- diff（键为扁平化点路径，secret 按 ref 比较） ----------

// ConfigChangeType enumerates how one values key differs between versions.
type ConfigChangeType string

const (
	ConfigChangeAdded    ConfigChangeType = "added"
	ConfigChangeRemoved  ConfigChangeType = "removed"
	ConfigChangeModified ConfigChangeType = "modified"
)

// ConfigKeyDiff is one key-level difference between two versions' merged
// views, rendered as strings so the console prints a diff row without
// extra type knowledge. Secret-bearing keys show "<secret> <ref>" — the
// credential reference, never a resolved value.
type ConfigKeyDiff struct {
	Key       string           `json:"key"`
	Change    ConfigChangeType `json:"change"`
	FromValue string           `json:"from,omitempty"`
	ToValue   string           `json:"to,omitempty"`
}
