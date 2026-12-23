package main

import (
	"encoding/json"

	"github.com/google/uuid"

	componentmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	componentrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
	componentsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/service"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// runVarSource adapts the environment config + variable-group services to
// the run service's VarSource interface (ui-12 §5.3 / N-26). It supplies
// the two lower tiers of the trigger-time param resolution:
//
//	declared defaults < group vars < environment overrides < run inputs
//
// The environment tier is the per-environment values document's override
// set (dotted paths flattened to ${KEY} names). Secret references are
// excluded — secrets reach tasks as Kubernetes Secrets via secretKeyRef,
// never as plaintext run params.
type runVarSource struct {
	envConfigRepo  *componentrepo.EnvConfigRepository
	variableGroups *componentsvc.VariableGroupService
}

// EnvironmentParams flattens the environment's override keys into trigger
// params. A scope with no document yields no params (chart defaults are
// not injected as ${KEY} — they live in the chart, not the run).
func (a runVarSource) EnvironmentParams(componentID, environmentID uuid.UUID) []runnerapi.Param {
	row, err := a.envConfigRepo.Latest(componentID, environmentID)
	if err != nil || row == nil {
		return nil
	}
	ov, err := componentmodels.DecodeValues(row.Overrides)
	if err != nil {
		return nil
	}
	flat := componentmodels.FlattenValues(ov)
	out := make([]runnerapi.Param, 0, len(flat))
	for k, v := range flat {
		out = append(out, runnerapi.Param{Name: k, Value: v})
	}
	return out
}

// EnvironmentHelmValues returns the override document of one pinned config
// version as raw JSON for the release task's -f values file. Nil when the
// snapshot is unknown or empty, so a run without a config contributes no
// HelmValues and the chart's own defaults stand.
func (a runVarSource) EnvironmentHelmValues(configSnapshotID uuid.UUID) json.RawMessage {
	if configSnapshotID == uuid.Nil {
		return nil
	}
	row, err := a.envConfigRepo.GetByID(configSnapshotID)
	if err != nil || row == nil {
		return nil
	}
	return nonEmptyOverrides(row.Overrides)
}

// LatestHelmValues is the trigger-time counterpart of EnvironmentHelmValues:
// the override document of the environment's newest config version.
func (a runVarSource) LatestHelmValues(componentID, environmentID uuid.UUID) json.RawMessage {
	if environmentID == uuid.Nil {
		return nil
	}
	row, err := a.envConfigRepo.Latest(componentID, environmentID)
	if err != nil || row == nil {
		return nil
	}
	return nonEmptyOverrides(row.Overrides)
}

func nonEmptyOverrides(raw []byte) json.RawMessage {
	if len(raw) == 0 || string(raw) == "{}" {
		return nil
	}
	return json.RawMessage(raw)
}

// GroupParams flattens the component's bound variable groups (ascending
// priority) into trigger params.
func (a runVarSource) GroupParams(componentID uuid.UUID) []runnerapi.Param {
	entries, err := a.variableGroups.ComponentGroupParams(componentID)
	if err != nil {
		return nil
	}
	out := make([]runnerapi.Param, 0, len(entries))
	for _, e := range entries {
		out = append(out, runnerapi.Param{Name: e.Key, Value: e.Value})
	}
	return out
}

// PinConfig resolves the environment's current config version for a run being
// created; ok=false when the environment has no config document yet.
func (a runVarSource) PinConfig(componentID, environmentID uuid.UUID) (uuid.UUID, bool) {
	return a.latestConfigID(componentID, environmentID)
}

// LatestConfig is the rerun-with-latest counterpart of PinConfig: the version
// a rerun should re-pin the run to.
func (a runVarSource) LatestConfig(componentID, environmentID uuid.UUID) (uuid.UUID, bool) {
	return a.latestConfigID(componentID, environmentID)
}

func (a runVarSource) latestConfigID(componentID, environmentID uuid.UUID) (uuid.UUID, bool) {
	row, err := a.envConfigRepo.Latest(componentID, environmentID)
	if err != nil || row == nil {
		return uuid.Nil, false
	}
	return row.ID, true
}
