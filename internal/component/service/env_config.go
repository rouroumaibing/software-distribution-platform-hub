package service

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
)

// EnvConfigService owns the per-environment values document: the effective
// view the console renders (chart defaults ⊕ user overrides, with every
// overridden path marked), the append-only save that produces a new
// version, the key-level diff between two versions, and the chart-default
// bookkeeping a deployment reports back.
type EnvConfigService struct {
	repo *repository.EnvConfigRepository
}

func NewEnvConfigService(repo *repository.EnvConfigRepository) *EnvConfigService {
	return &EnvConfigService{repo: repo}
}

// EffectiveConfig is the read model the console renders: the merged
// document, the raw override set, the chart defaults, and the dotted paths
// that came from overrides so the editor can mark overridden lines.
type EffectiveConfig struct {
	Version     int                         `json:"version"`
	Merged      models.ValuesDoc            `json:"merged"`
	Overrides   models.ValuesDoc            `json:"overrides"`
	ChartValues models.ValuesDoc            `json:"chartValues"`
	SecretRefs  map[string]models.SecretRef `json:"secretRefs"`
	Overridden  []string                    `json:"overridden"`
	Comment     string                      `json:"comment,omitempty"`
	CreatedBy   *string                     `json:"createdBy,omitempty"`
	CreatedAt   string                      `json:"createdAt,omitempty"`
}

// Get resolves the latest effective config for the scope. A scope with no
// document yet returns an empty EffectiveConfig (version 0) so the console
// can render a blank editor rather than a 404.
func (s *EnvConfigService) Get(componentID, environmentID uuid.UUID) (*EffectiveConfig, error) {
	row, err := s.repo.Latest(componentID, environmentID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return &EffectiveConfig{Version: 0, Merged: models.ValuesDoc{}, Overrides: models.ValuesDoc{},
			ChartValues: models.ValuesDoc{}, SecretRefs: map[string]models.SecretRef{}, Overridden: []string{}}, nil
	}
	return s.toEffective(row)
}

// GetVersion resolves one pinned version (what a run launched with).
func (s *EnvConfigService) GetVersion(componentID, environmentID uuid.UUID, version int) (*EffectiveConfig, error) {
	row, err := s.repo.GetVersion(componentID, environmentID, version)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, common.ErrNotFound.WithError(fmt.Errorf("环境配置 v%d 不存在", version))
	}
	return s.toEffective(row)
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
	return s.toEffective(row)
}

// toEffective decodes a row and computes the merged view.
func (s *EnvConfigService) toEffective(row *models.ComponentEnvConfig) (*EffectiveConfig, error) {
	overrides, err := models.DecodeValues(row.Overrides)
	if err != nil {
		return nil, err
	}
	chartValues, err := models.DecodeValues(row.ChartValues)
	if err != nil {
		return nil, err
	}
	refs, err := models.DecodeSecretRefs(row.SecretRefs)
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
		Comment:     row.Comment,
		CreatedBy:   row.CreatedBy,
		CreatedAt:   row.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}, nil
}

// Save appends a new version carrying the given overrides (and secret refs).
// chart_values are carried over from the previous version — they only
// change when a deployment reports fresh chart defaults. A save whose
// overrides + secret refs are byte-identical to the latest version is a
// no-op (same dedup rule as pipeline versions) so an editor save loop
// cannot flood the version list.
func (s *EnvConfigService) Save(componentID, environmentID uuid.UUID, overrides, secretRefs json.RawMessage, comment string, by *string) (*EffectiveConfig, error) {
	ov, err := decodeDocOrEmpty(overrides)
	if err != nil {
		return nil, common.ErrBadRequest.WithError(fmt.Errorf("overrides 不是合法的 values 文档: %w", err))
	}
	refs, err := decodeRefsOrEmpty(secretRefs)
	if err != nil {
		return nil, common.ErrBadRequest.WithError(fmt.Errorf("secretRefs 不是合法的引用表: %w", err))
	}

	var created *models.ComponentEnvConfig
	err = s.repo.Tx().Transaction(func(tx *gorm.DB) error {
		latest, lerr := s.repo.LockLatest(tx, componentID, environmentID)
		if lerr != nil {
			return lerr
		}
		chartValues := models.ValuesDoc{}
		if latest > 0 {
			prev, perr := s.repo.GetVersion(componentID, environmentID, latest)
			if perr != nil {
				return perr
			}
			if prev != nil {
				if cv, derr := models.DecodeValues(prev.ChartValues); derr == nil {
					chartValues = cv
				}
				// Dedup: identical overrides + refs → no new version.
				ovJSON, _ := models.EncodeValues(ov)
				refJSON, _ := models.EncodeSecretRefs(refs)
				if string(prev.Overrides) == string(ovJSON) && string(prev.SecretRefs) == string(refJSON) {
					created = prev
					return nil
				}
			}
		}
		ovJSON, e1 := models.EncodeValues(ov)
		refJSON, e2 := models.EncodeSecretRefs(refs)
		cvJSON, e3 := models.EncodeValues(chartValues)
		if e1 != nil || e2 != nil || e3 != nil {
			return fmt.Errorf("encode env config: %v %v %v", e1, e2, e3)
		}
		row := &models.ComponentEnvConfig{
			ComponentID:   componentID,
			EnvironmentID: environmentID,
			Comment:       comment,
			Overrides:     ovJSON,
			ChartValues:   cvJSON,
			SecretRefs:    refJSON,
			CreatedBy:     by,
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
	return s.toEffective(created)
}

// RecordChartValues stores the chart defaults a deployment observed (the
// values.yaml of the chart the Release task installed). It appends a new
// version only when the defaults actually changed; the overrides are
// carried over unchanged. Called from the status path after a Release
// task reports back.
func (s *EnvConfigService) RecordChartValues(componentID, environmentID uuid.UUID, chartValues json.RawMessage, by *string) error {
	cv, err := decodeDocOrEmpty(chartValues)
	if err != nil {
		return fmt.Errorf("chart values 不是合法的 values 文档: %w", err)
	}
	return s.repo.Tx().Transaction(func(tx *gorm.DB) error {
		latest, lerr := s.repo.LockLatest(tx, componentID, environmentID)
		if lerr != nil {
			return lerr
		}
		if latest == 0 {
			// No document yet: the first version is chart defaults only.
			cvJSON, e := models.EncodeValues(cv)
			if e != nil {
				return e
			}
			empty, _ := models.EncodeValues(models.ValuesDoc{})
			emptyRefs, _ := models.EncodeSecretRefs(nil)
			row := &models.ComponentEnvConfig{
				ComponentID: componentID, EnvironmentID: environmentID,
				Comment:     "chart defaults (observed at first deploy)",
				Overrides:   empty,
				ChartValues: cvJSON,
				SecretRefs:  emptyRefs,
				CreatedBy:   by,
			}
			return s.repo.Append(tx, row)
		}
		prev, perr := s.repo.GetVersion(componentID, environmentID, latest)
		if perr != nil {
			return perr
		}
		cvJSON, e := models.EncodeValues(cv)
		if e != nil {
			return e
		}
		if prev != nil && string(prev.ChartValues) == string(cvJSON) {
			return nil // defaults unchanged → nothing to record
		}
		row := &models.ComponentEnvConfig{
			ComponentID: componentID, EnvironmentID: environmentID,
			Comment:     "chart defaults updated",
			Overrides:   prev.Overrides,
			ChartValues: cvJSON,
			SecretRefs:  prev.SecretRefs,
			CreatedBy:   by,
		}
		return s.repo.Append(tx, row)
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
