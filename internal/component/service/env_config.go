package service

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
)

// EnvConfigService owns the per-environment values document: the effective
// view the console renders (component chart defaults ⊕ user overrides, with
// every overridden path marked), the append-only save that produces a new
// version, and the key-level diff between two versions. Chart defaults
// themselves are component-scoped (ComponentChartValues) and are written by
// the Build task through UpsertChartValues.
type EnvConfigService struct {
	repo      *repository.EnvConfigRepository
	chartRepo *repository.ChartValuesRepository
}

func NewEnvConfigService(repo *repository.EnvConfigRepository, chartRepo *repository.ChartValuesRepository) *EnvConfigService {
	return &EnvConfigService{repo: repo, chartRepo: chartRepo}
}

// EffectiveConfig is the read model the console renders: the merged
// document, the raw override set, the chart defaults, and the dotted paths
// that came from overrides so the editor can mark overridden lines. NewKeys
// / StaleKeys are relative to the component's *current* chart defaults:
// NewKeys = defaults the chart gained since this version was saved,
// StaleKeys = overrides whose key the chart no longer declares.
type EffectiveConfig struct {
	Version     int                         `json:"version"`
	Merged      models.ValuesDoc            `json:"merged"`
	Overrides   models.ValuesDoc            `json:"overrides"`
	ChartValues models.ValuesDoc            `json:"chartValues"`
	SecretRefs  map[string]models.SecretRef `json:"secretRefs"`
	Overridden  []string                    `json:"overridden"`
	NewKeys     []string                    `json:"newKeys"`
	StaleKeys   []string                    `json:"staleKeys"`
	Comment     string                      `json:"comment,omitempty"`
	CreatedBy   *string                     `json:"createdBy,omitempty"`
	CreatedAt   string                      `json:"createdAt,omitempty"`
}

// Get resolves the latest effective config for the scope. A scope with no
// document yet returns the component's chart defaults with an empty override
// set (version 0) so the console can render the defaults rather than a 404.
func (s *EnvConfigService) Get(componentID, environmentID uuid.UUID) (*EffectiveConfig, error) {
	chartValues, err := s.chartValues(componentID)
	if err != nil {
		return nil, err
	}
	row, err := s.repo.Latest(componentID, environmentID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		merged, _ := models.MergeValues(chartValues, models.ValuesDoc{})
		return &EffectiveConfig{Version: 0, Merged: merged, Overrides: models.ValuesDoc{},
			ChartValues: chartValues, SecretRefs: map[string]models.SecretRef{}, Overridden: []string{},
			NewKeys: []string{}, StaleKeys: []string{}}, nil
	}
	return s.toEffective(row, chartValues)
}

// GetVersion resolves one pinned version (what a run launched with). The
// merged view is rendered against the component's current chart defaults so
// the console can show how that version looks today; the stored
// BaseChartValues snapshot is what NewKeys are computed from.
func (s *EnvConfigService) GetVersion(componentID, environmentID uuid.UUID, version int) (*EffectiveConfig, error) {
	chartValues, err := s.chartValues(componentID)
	if err != nil {
		return nil, err
	}
	row, err := s.repo.GetVersion(s.repo.Tx(), componentID, environmentID, version)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, common.ErrNotFound.WithError(fmt.Errorf("环境配置 v%d 不存在", version))
	}
	return s.toEffective(row, chartValues)
}

// GetByID resolves one row by primary key (the config_snapshot_id a run pins).
func (s *EnvConfigService) GetByID(id uuid.UUID) (*EffectiveConfig, error) {
	row, err := s.repo.GetByID(id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, common.ErrNotFound.WithError(fmt.Errorf("环境配置 %s 不存在", id))
	}
	chartValues, err := s.chartValues(row.ComponentID)
	if err != nil {
		return nil, err
	}
	return s.toEffective(row, chartValues)
}

// ChartValues returns the component's current chart defaults (the console's
// "defaults" column). A component whose package has never been built yields
// an empty document, not an error.
func (s *EnvConfigService) ChartValues(componentID uuid.UUID) (models.ValuesDoc, error) {
	return s.chartValues(componentID)
}

// ChartValuesRecord returns the component's chart defaults together with
// the package identity they were extracted from, or nil when the component's
// package has never been built.
func (s *EnvConfigService) ChartValuesRecord(componentID uuid.UUID) (*models.ComponentChartValues, error) {
	return s.chartRepo.Get(componentID)
}

func (s *EnvConfigService) chartValues(componentID uuid.UUID) (models.ValuesDoc, error) {
	row, err := s.chartRepo.Get(componentID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return models.ValuesDoc{}, nil
	}
	return models.DecodeValues(row.Values)
}

// toEffective decodes a row and computes the merged view plus the new/stale
// key marks relative to the component's current chart defaults.
func (s *EnvConfigService) toEffective(row *models.ComponentEnvConfig, chartValues models.ValuesDoc) (*EffectiveConfig, error) {
	overrides, err := models.DecodeValues(row.Overrides)
	if err != nil {
		return nil, err
	}
	refs, err := models.DecodeSecretRefs(row.SecretRefs)
	if err != nil {
		return nil, err
	}
	base, err := models.DecodeValues(row.BaseChartValues)
	if err != nil {
		return nil, err
	}
	merged, overridden := models.MergeValues(chartValues, overrides)
	return &EffectiveConfig{
		Version:     row.Version,
		Merged:      merged,
		Overrides:   overrides,
		ChartValues: chartValues,
		SecretRefs:  refs,
		Overridden:  overridden,
		NewKeys:     models.NewKeys(base, chartValues),
		StaleKeys:   models.StaleKeys(chartValues, overrides),
		Comment:     row.Comment,
		CreatedBy:   row.CreatedBy,
		CreatedAt:   row.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}, nil
}

// Save appends a new version carrying the given overrides (and secret refs).
// Every override key must exist in the component's current chart defaults —
// a key the chart does not declare would be silently ignored by helm, so it
// is rejected here with the offending keys listed (a component with no
// recorded defaults skips the check: nothing to validate against). The
// current defaults are snapshotted onto the row as BaseChartValues so later
// builds can mark keys the chart gained. A save whose overrides + refs are
// byte-identical to the latest version is a no-op.
func (s *EnvConfigService) Save(componentID, environmentID uuid.UUID, overrides, secretRefs json.RawMessage, comment string, by *string) (*EffectiveConfig, error) {
	ov, err := decodeDocOrEmpty(overrides)
	if err != nil {
		return nil, common.ErrBadRequest.WithError(fmt.Errorf("overrides 不是合法的 values 文档: %w", err))
	}
	refs, err := decodeRefsOrEmpty(secretRefs)
	if err != nil {
		return nil, common.ErrBadRequest.WithError(fmt.Errorf("secretRefs 不是合法的引用表: %w", err))
	}
	chartValues, err := s.chartValues(componentID)
	if err != nil {
		return nil, err
	}
	if len(chartValues) > 0 {
		if unknown := models.UnknownKeys(chartValues, ov); len(unknown) > 0 {
			return nil, common.DomainErrorWithReasons(common.KindComponent, 400, 4,
				"Unknown values keys",
				fmt.Sprintf("以下键不在组件当前版本的 values.yaml 中：%v", unknown))
		}
	}
	cvJSON, err := models.EncodeValues(chartValues)
	if err != nil {
		return nil, err
	}

	ovJSON, e1 := models.EncodeValues(ov)
	refJSON, e2 := models.EncodeSecretRefs(refs)
	if e1 != nil || e2 != nil {
		return nil, fmt.Errorf("encode env config: %v %v", e1, e2)
	}

	var created *models.ComponentEnvConfig
	err = s.repo.Tx().Transaction(func(tx *gorm.DB) error {
		latest, lerr := s.repo.LockLatest(tx, componentID, environmentID)
		if lerr != nil {
			return lerr
		}
		if latest > 0 {
			prev, perr := s.repo.GetVersion(tx, componentID, environmentID, latest)
			if perr != nil {
				return perr
			}
			if prev != nil {
				// Dedup: semantically identical overrides + refs → no new version.
				// Compare decoded documents, not raw bytes: the columns are jsonb,
				// and PostgreSQL re-renders them on read (spaces after ':' and ',',
				// keys reordered), so a byte comparison against the freshly
				// marshalled input never matches and every save appends a version.
				if sameValuesDoc(prev.Overrides, ovJSON) && sameValuesDoc(prev.SecretRefs, refJSON) {
					created = prev
					return nil
				}
			}
		}
		row := &models.ComponentEnvConfig{
			ComponentID:     componentID,
			EnvironmentID:   environmentID,
			Comment:         comment,
			Overrides:       ovJSON,
			BaseChartValues: cvJSON,
			SecretRefs:      refJSON,
			CreatedBy:       by,
		}
		if aerr := s.repo.Append(tx, row); aerr != nil {
			return aerr
		}
		created = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.toEffective(created, chartValues)
}

// UpsertChartValues stores the chart defaults extracted from a version
// package's values.yaml, replacing the component's previous defaults. Called
// by the Build task's chart-values endpoint; source identifies the package.
func (s *EnvConfigService) UpsertChartValues(componentID uuid.UUID, values json.RawMessage, source, chartName, chartVersion string, runID *uuid.UUID) error {
	doc, err := decodeDocOrEmpty(values)
	if err != nil {
		return common.ErrBadRequest.WithError(fmt.Errorf("values 不是合法的 values 文档: %w", err))
	}
	vJSON, err := models.EncodeValues(doc)
	if err != nil {
		return err
	}
	return s.chartRepo.Upsert(&models.ComponentChartValues{
		ComponentID:  componentID,
		Values:       vJSON,
		Source:       source,
		ChartName:    chartName,
		ChartVersion: chartVersion,
		LastRunID:    runID,
	})
}

// ValuesDiff is a key-level comparison of two versions' merged views.
type ValuesDiff struct {
	FromVersion int                    `json:"fromVersion"`
	ToVersion   int                    `json:"toVersion"`
	Keys        []models.ConfigKeyDiff `json:"keys"`
	Summary     struct {
		Added    int `json:"added"`
		Removed  int `json:"removed"`
		Modified int `json:"modified"`
	} `json:"summary"`
	Identical bool `json:"identical"`
}

// Diff compares the merged view of two versions of the scope. Comparison
// is at the flattened dotted-path level so nested leaves are diffed
// individually; secret refs are compared by ref (never by resolved value).
func (s *EnvConfigService) Diff(componentID, environmentID uuid.UUID, from, to int) (*ValuesDiff, error) {
	a, err := s.GetVersion(componentID, environmentID, from)
	if err != nil {
		return nil, err
	}
	b, err := s.GetVersion(componentID, environmentID, to)
	if err != nil {
		return nil, err
	}
	fa, fb := models.FlattenValues(a.Merged), models.FlattenValues(b.Merged)
	d := &ValuesDiff{FromVersion: from, ToVersion: to, Keys: []models.ConfigKeyDiff{}}
	for k, v := range fb {
		pv, ok := fa[k]
		switch {
		case !ok:
			d.Keys = append(d.Keys, models.ConfigKeyDiff{Key: k, Change: models.ConfigChangeAdded, ToValue: v})
			d.Summary.Added++
		case pv != v:
			d.Keys = append(d.Keys, models.ConfigKeyDiff{Key: k, Change: models.ConfigChangeModified, FromValue: pv, ToValue: v})
			d.Summary.Modified++
		}
	}
	for k, v := range fa {
		if _, ok := fb[k]; !ok {
			d.Keys = append(d.Keys, models.ConfigKeyDiff{Key: k, Change: models.ConfigChangeRemoved, FromValue: v})
			d.Summary.Removed++
		}
	}
	// Secret refs: compare by ref identity, mask the value.
	for k, r := range b.SecretRefs {
		pv, ok := a.SecretRefs[k]
		switch {
		case !ok:
			d.Keys = append(d.Keys, models.ConfigKeyDiff{Key: k, Change: models.ConfigChangeAdded, ToValue: "<secret> " + r.Ref})
			d.Summary.Added++
		case pv.Ref != r.Ref:
			d.Keys = append(d.Keys, models.ConfigKeyDiff{Key: k, Change: models.ConfigChangeModified, FromValue: "<secret> " + pv.Ref, ToValue: "<secret> " + r.Ref})
			d.Summary.Modified++
		}
	}
	for k, r := range a.SecretRefs {
		if _, ok := b.SecretRefs[k]; !ok {
			d.Keys = append(d.Keys, models.ConfigKeyDiff{Key: k, Change: models.ConfigChangeRemoved, FromValue: "<secret> " + r.Ref})
			d.Summary.Removed++
		}
	}
	sort.SliceStable(d.Keys, func(i, j int) bool { return d.Keys[i].Key < d.Keys[j].Key })
	d.Identical = len(d.Keys) == 0
	return d, nil
}

// ListVersions returns the scope's version meta rows (history drawer).
func (s *EnvConfigService) ListVersions(componentID, environmentID uuid.UUID, limit int) ([]models.ComponentEnvConfig, error) {
	return s.repo.ListVersions(componentID, environmentID, limit)
}

// LatestOverrides returns the flattened dotted-path overrides of the newest
// version — the shape the trigger-time ${KEY} substitution consumes. A
// scope with no document yields nil.
func (s *EnvConfigService) LatestOverrides(componentID, environmentID uuid.UUID) map[string]string {
	row, err := s.repo.Latest(componentID, environmentID)
	if err != nil || row == nil {
		return nil
	}
	ov, err := models.DecodeValues(row.Overrides)
	if err != nil {
		return nil
	}
	return models.FlattenValues(ov)
}

// sameValuesDoc reports whether two JSON documents are semantically equal.
// Both sides are decoded to any (maps → map[string]any, numbers → float64)
// and compared with reflect.DeepEqual, so whitespace and key order — which
// PostgreSQL's jsonb type normalises on read — do not affect the result.
// An undecodable side is never equal.
func sameValuesDoc(a, b []byte) bool {
	var da, db any
	if json.Unmarshal(a, &da) != nil || json.Unmarshal(b, &db) != nil {
		return false
	}
	return reflect.DeepEqual(da, db)
}

func decodeDocOrEmpty(raw json.RawMessage) (models.ValuesDoc, error) {
	if len(raw) == 0 {
		return models.ValuesDoc{}, nil
	}
	var doc models.ValuesDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc == nil {
		doc = models.ValuesDoc{}
	}
	return doc, nil
}

func decodeRefsOrEmpty(raw json.RawMessage) (map[string]models.SecretRef, error) {
	if len(raw) == 0 {
		return map[string]models.SecretRef{}, nil
	}
	var refs map[string]models.SecretRef
	if err := json.Unmarshal(raw, &refs); nil != err {
		return nil, err
	}
	if refs == nil {
		refs = map[string]models.SecretRef{}
	}
	return refs, nil
}
