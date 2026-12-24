package service

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	uuid "github.com/google/uuid"
	"gorm.io/datatypes"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"

	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
)

// ArtifactRegistry is the G-2 surface the run service uses to register
// artifacts a task declared in its Produces list once the task reaches
// Succeeded. Implemented by the artifact service (wired via
// PipelineRunOptions.ArtifactRegistrationEnabled); nil disables registration
// (tests, and hubs without the artifact subsystem).
type ArtifactRegistry interface {
	RegisterProduced(componentID, runID, taskRunID uuid.UUID, taskName, version string, storageKeys []string)
}

// VarSource supplies the variable tiers of the trigger-time param
// resolution (ui-12 §5.3 / N-26). Implemented by a small adapter over the
// environment-config + variable-group services (wired via
// PipelineRunOptions.VariableTierResolutionEnabled); nil disables the tiers
// (tests, minimal hubs).
type VarSource interface {
	// EnvironmentParams returns the environment's override keys for the
	// component (dotted values paths as ${KEY} names). environmentID is
	// uuid.Nil when the target did not resolve to a bound environment —
	// implementations return no params in that case.
	EnvironmentParams(componentID, environmentID uuid.UUID) []runnerapi.Param
	// EnvironmentHelmValues returns the override document of one pinned
	// config version (the configSnapshotId a run carries) as raw JSON, the
	// nested shape helm consumes via -f. Nil when the snapshot does not
	// exist or carries no overrides. Reading by snapshot id — not by the
	// environment's latest — is what keeps a rerun that reuses its config
	// on the exact values it was launched with.
	EnvironmentHelmValues(configSnapshotID uuid.UUID) json.RawMessage
	// LatestHelmValues is the trigger-time counterpart: the override
	// document of the environment's newest config version (the one the run
	// being created is about to pin). environmentID uuid.Nil yields nil.
	LatestHelmValues(componentID, environmentID uuid.UUID) json.RawMessage
	// GroupParams returns the entries of the component's bound variable
	// groups, ascending priority (the resolver applies them in order, so the
	// last application wins duplicate keys).
	GroupParams(componentID uuid.UUID) []runnerapi.Param
}

// triggerParams resolves the effective run params for a trigger:
//
//	declared defaults < group vars < environment overrides < run inputs
//
// A tier only fills keys no stronger tier provided later (later add() calls
// overwrite earlier ones), so run inputs always win. Pure over its inputs —
// unit-testable without a DB.
func (s *PipelineRunService) triggerParams(p *pipelinemodels.Pipeline, environmentID uuid.UUID, runParams []runnerapi.Param) []runnerapi.Param {
	out := []runnerapi.Param{}
	idx := map[string]int{}
	add := func(name, value string) {
		if name == "" {
			return
		}
		if i, ok := idx[name]; ok {
			out[i].Value = value
			return
		}
		idx[name] = len(out)
		out = append(out, runnerapi.Param{Name: name, Value: value})
	}
	// 1. declared defaults (N-26): seed only when a default is set.
	for _, d := range pipelinemodels.DecodeParamDecls(p.Params) {
		if d.Default != "" {
			add(d.Name, d.Default)
		}
	}
	// 2/3. group vars then environment overrides (environment wins on conflict).
	if s.varSource != nil {
		for _, prm := range s.varSource.GroupParams(p.ComponentID) {
			add(prm.Name, prm.Value)
		}
		if environmentID != uuid.Nil {
			for _, prm := range s.varSource.EnvironmentParams(p.ComponentID, environmentID) {
				add(prm.Name, prm.Value)
			}
		}
	}
	// 4. run inputs (highest priority).
	for _, prm := range runParams {
		add(prm.Name, prm.Value)
	}
	return out
}

// paramSubst is the hub-side half of the G-5 parameter-injection fix: task
// templates are stored as static definitions, so `${KEY}` placeholders in
// command/args/scriptArgs/produces/consumes and inside ReleaseConfig
// (manifest content, chart values, chart version) are expanded here, at
// trigger time, with the run's params. Only the braced form is substituted —
// bare `$KEY` is left alone so shell variables in user scripts are never
// rewritten. The runner-side half (params → container env) covers plain
// `$KEY` shell references.
var paramSubst = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// substituteParams returns s with every ${KEY} replaced by the matching
// param value. Unknown keys are left verbatim (visible in logs instead of
// silently vanishing into empty strings).
func substituteParams(s string, params map[string]string) string {
	if len(params) == 0 || !strings.Contains(s, "${") {
		return s
	}
	return paramSubst.ReplaceAllStringFunc(s, func(m string) string {
		key := m[2 : len(m)-1]
		if v, ok := params[key]; ok {
			return v
		}
		return m
	})
}

func substituteParamsSlice(ss []string, params map[string]string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = substituteParams(s, params)
	}
	return out
}

func paramsMap(params []runnerapi.Param) map[string]string {
	if len(params) == 0 {
		return nil
	}
	m := make(map[string]string, len(params))
	for _, p := range params {
		if p.Name != "" {
			m[p.Name] = p.Value
		}
	}
	return m
}

// substituteReleaseSpec expands ${KEY} in the parts of a ReleaseSpec that
// carry user content: manifest YAML, chart values, chart version, and the
// target namespace override.
func substituteReleaseSpec(rs *runnerapi.ReleaseSpec, params map[string]string) {
	if rs == nil || len(params) == 0 {
		return
	}
	if rs.Manifest != nil {
		rs.Manifest.Content = substituteParams(rs.Manifest.Content, params)
	}
	if rs.Chart != nil {
		rs.Chart.Version = substituteParams(rs.Chart.Version, params)
	}
	for k, v := range rs.Values {
		rs.Values[k] = substituteParams(v, params)
	}
	rs.TargetNamespace = substituteParams(rs.TargetNamespace, params)
}

// registerProducedArtifacts is called from ApplyStatus when a task reaches
// Succeeded: it resolves the task template's Produces keys and hands them to
// the artifact registry (G-2 收口). Best-effort — a registration failure must
// never fail the status update itself.
func (s *PipelineRunService) registerProducedArtifacts(run *runmodels.PipelineRun, ts runnerapi.TaskRunStatusSummary) {
	if s.artifactRegistry == nil || ts.Phase != runnerapi.TaskRunSucceeded {
		return
	}
	tr, err := s.taskRepo.GetByRunAndTaskName(run.ID, ts.Name)
	if err != nil || tr == nil {
		applog.Warnf("run: G-2 artifact registration: task run %q not found for run %s: %v", ts.Name, run.ID, err)
		return
	}
	keys, err := s.producesForTask(run.PipelineID, ts.Name)
	if err != nil {
		applog.Warnf("run: G-2 artifact registration: cannot resolve produces for task %q: %v", ts.Name, err)
		return
	}
	if len(keys) == 0 {
		return
	}
	// 模板里的 Produces 是静态定义，与触发时 buildSpec 相同地做 ${KEY} 替换，
	// 否则登记的 key 与实际上传的 key（已替换）对不上（2026-09-26 实测踩中）。
	var params []runnerapi.Param
	if len(run.Params) > 0 {
		_ = json.Unmarshal(run.Params, &params)
	}
	keys = substituteParamsSlice(keys, paramsMap(params))
	p, err := s.pipelineRepo.GetByID(run.PipelineID)
	if err != nil {
		applog.Warnf("run: G-2 artifact registration: pipeline %s not found: %v", run.PipelineID, err)
		return
	}
	version := runVersion(run)
	s.artifactRegistry.RegisterProduced(p.ComponentID, run.ID, tr.ID, ts.Name, version, keys)
	applog.Infof("run: G-2 registered %d artifact(s) for run %s task %q (version=%s)", len(keys), run.ID, ts.Name, version)
}

// producesForTask looks up the task template by name across the pipeline's
// stages and returns its (already param-substituted at trigger time)
// Produces keys.
func (s *PipelineRunService) producesForTask(pipelineID uuid.UUID, taskName string) ([]string, error) {
	stages, err := s.stageRepo.ListByPipelineID(pipelineID)
	if err != nil {
		return nil, err
	}
	templatesByStage, err := s.taskTemplateRepo.ListByPipelineID(pipelineID)
	if err != nil {
		return nil, err
	}
	for _, stage := range stages {
		templates := templatesByStage[stage.ID]
		for _, tpl := range templates {
			if tpl.Name == taskName {
				var keys []string
				if len(tpl.Produces) > 0 && string(tpl.Produces) != "null" {
					if err := json.Unmarshal(tpl.Produces, &keys); err != nil {
						return nil, fmt.Errorf("task %q produces: %w", taskName, err)
					}
				}
				return keys, nil
			}
		}
	}
	return nil, nil
}

// runVersion derives a display version for artifacts from the run's params:
// a VERSION param wins; otherwise the conventional middle segment of the
// storage key ("components/<cid>/<version>/<name>") is used. Fallback is a
// run-scoped pseudo version.
func runVersion(run *runmodels.PipelineRun) string {
	return RunVersionFromParams(run.Params, run.ID)
}

// RunVersionFromParams is the single version-derivation rule for artifact
// registration (hub#99): a VERSION param wins, otherwise a run-scoped pseudo
// version. Both registration paths — the G-2 callback (registerProducedArtifacts)
// and the runner upload endpoint (runArtifactSource.ComponentOfRun) — must
// resolve to the same string, or the artifact library shows two different
// "versions" for the same run.
func RunVersionFromParams(paramsJSON datatypes.JSON, runID uuid.UUID) string {
	var params []runnerapi.Param
	if len(paramsJSON) > 0 {
		_ = json.Unmarshal(paramsJSON, &params)
	}
	for _, p := range params {
		if p.Name == "VERSION" && p.Value != "" {
			return p.Value
		}
	}
	return "run-" + runID.String()[:8]
}

// --- runner-auth.md §4: signing key scopes ----------------------------------
//
// The artifact signing endpoints authorize a key against the run's declared
// produces ∪ consumes (RunKeyScope) — run-scoped only. The P1 global bridge
// was removed in #29-D: signing without a run identity is 403. The scope is
// consumed through a narrow interface in artifact/service — the artifact
// domain never imports the run stack.

// DeclaredKeysForRun resolves one run's declared artifact keys: every task
// template of the owning pipeline's produces ∪ consumes, param-substituted
// with the run's params (same substitution the G-2 registration uses, so a
// key uploaded by a task matches what was declared). Errors when the run
// does not exist or is terminal — a finished run must not mint new URLs.
func (s *PipelineRunService) DeclaredKeysForRun(ctx context.Context, runID uuid.UUID) ([]string, error) {
	run, err := s.repo.GetByID(runID)
	if err != nil {
		return nil, err
	}
	if isTerminalPhase(run.Phase) {
		return nil, fmt.Errorf("run %s is terminal (%s): run token dead", runID, run.Phase)
	}
	var params []runnerapi.Param
	if len(run.Params) > 0 {
		_ = json.Unmarshal(run.Params, &params)
	}
	keys, err := s.declaredKeysForPipeline(run.PipelineID)
	if err != nil {
		return nil, err
	}
	return substituteParamsSlice(keys, paramsMap(params)), nil
}

// declaredKeysForPipeline walks pipeline → stages → templates and unions the
// raw (placeholder-bearing) Produces + Consumes keys.
func (s *PipelineRunService) declaredKeysForPipeline(pipelineID uuid.UUID) ([]string, error) {
	stages, err := s.stageRepo.ListByPipelineID(pipelineID)
	if err != nil {
		return nil, err
	}
	templatesByStage, err := s.taskTemplateRepo.ListByPipelineID(pipelineID)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, stage := range stages {
		templates := templatesByStage[stage.ID]
		for _, tpl := range templates {
			keys = append(keys, templateKeys(tpl.Produces)...)
			keys = append(keys, templateKeys(tpl.Consumes)...)
		}
	}
	return keys, nil
}

// templateKeys unmarshals one jsonb produces/consumes column; null/empty → nil.
func templateKeys(col datatypes.JSON) []string {
	if len(col) == 0 || string(col) == "null" {
		return nil
	}
	var keys []string
	if err := json.Unmarshal(col, &keys); err != nil {
		return nil
	}
	return keys
}
