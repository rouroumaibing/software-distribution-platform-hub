package models

import (
	"encoding/json"
	"fmt"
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
//   - ChartValues: the chart's default values (the output of reading the
//     chart's values.yaml) as observed at the last deployment. Read-only
//     bookkeeping so the console can render the full effective document
//     (defaults merged with overrides) and mark which keys are overridden.
//
// Secret values are never stored here. A key whose value must be secret is
// carried as a reference under SecretRefs and resolved into a Kubernetes
// Secret at deploy time; the chart consumes it via secretKeyRef.
type ComponentEnvConfig struct {
	ID            uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	ComponentID   uuid.UUID `gorm:"type:uuid;not null;uniqueIndex:idx_component_env_configs_scope_version" json:"componentId"`
	EnvironmentID uuid.UUID `gorm:"type:uuid;not null;uniqueIndex:idx_component_env_configs_scope_version" json:"environmentId"`
	Version       int       `gorm:"not null;uniqueIndex:idx_component_env_configs_scope_version" json:"version"`
	Comment       string    `gorm:"size:512" json:"comment,omitempty"`

	Overrides   datatypes.JSON `gorm:"not null" json:"overrides"`
	ChartValues datatypes.JSON `gorm:"not null" json:"chartValues"`
	// SecretRefs maps a values key to the credential reference that supplies
	// it: {"db.password": {"ref": "<credential id>", "secret": "<k8s secret name>", "key": "<secret data key>"}}.
	SecretRefs datatypes.JSON `gorm:"not null" json:"secretRefs"`

	CreatedBy *string   `gorm:"size:128" json:"createdBy,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

func (ComponentEnvConfig) TableName() string { return "component_env_configs" }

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
