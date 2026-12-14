package service

import (
	"github.com/google/uuid"

	artifactmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/models"
	componentmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	envmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/models"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
)

// ExtendedLocator resolves the non-pipeline/run resource ids (stages, task
// templates, artifacts, environments, variable-group bindings) to the
// PipelineRunLocator is the pipeline/run resolution slice, satisfied by
// *ComponentLocator. middleware.ResourceLocator mirrors it (the middleware
// package imports this one, so the interface lives on both sides).
type PipelineRunLocator interface {
	ComponentOfPipeline(uuid.UUID) (uuid.UUID, error)
	ComponentOfRun(uuid.UUID) (uuid.UUID, error)
}

// component that owns them, so the domain write guard can run the same
// component-scoped RBAC check the pipeline/run routes use. Pipeline and run
// resolution is delegated to the embedded base locator — one owner for
// pipeline/run semantics, one for the rest. Each store is a narrow interface
// so tests inject fakes without a DB.
type ExtendedLocator struct {
	PipelineRunLocator
	stages       stageStore
	tasks        taskStore
	artifacts    artifactStore
	environments envStore
	varBindings  varBindingStore
}

type stageStore interface {
	GetByID(uuid.UUID) (*pipelinemodels.PipelineStage, error)
}

type taskStore interface {
	GetByID(uuid.UUID) (*pipelinemodels.PipelineTaskTemplate, error)
}

type artifactStore interface {
	GetByID(uuid.UUID) (*artifactmodels.Artifact, error)
}

type envStore interface {
	GetByID(uuid.UUID) (*envmodels.Environment, error)
}

type varBindingStore interface {
	GetBindingByID(uuid.UUID) (*componentmodels.ComponentVariableGroupBinding, error)
}

func NewExtendedLocator(
	base PipelineRunLocator,
	stages stageStore,
	tasks taskStore,
	artifacts artifactStore,
	environments envStore,
	varBindings varBindingStore,
) *ExtendedLocator {
	return &ExtendedLocator{
		PipelineRunLocator: base,
		stages:             stages,
		tasks:              tasks,
		artifacts:          artifacts,
		environments:       environments,
		varBindings:        varBindings,
	}
}

// ComponentOfStage: stage → pipeline (base locator) → component.
func (l *ExtendedLocator) ComponentOfStage(id uuid.UUID) (uuid.UUID, error) {
	s, err := l.stages.GetByID(id)
	if err != nil {
		return uuid.Nil, err
	}
	return l.ComponentOfPipeline(s.PipelineID)
}

// ComponentOfTask: task template → stage → pipeline → component.
func (l *ExtendedLocator) ComponentOfTask(id uuid.UUID) (uuid.UUID, error) {
	t, err := l.tasks.GetByID(id)
	if err != nil {
		return uuid.Nil, err
	}
	return l.ComponentOfStage(t.StageID)
}

// ComponentOfArtifact: artifact rows carry their owning component directly.
func (l *ExtendedLocator) ComponentOfArtifact(id uuid.UUID) (uuid.UUID, error) {
	a, err := l.artifacts.GetByID(id)
	if err != nil {
		return uuid.Nil, err
	}
	return a.ComponentID, nil
}

// ComponentOfEnvironment: environments are component-scoped (env → component).
func (l *ExtendedLocator) ComponentOfEnvironment(id uuid.UUID) (uuid.UUID, error) {
	e, err := l.environments.GetByID(id)
	if err != nil {
		return uuid.Nil, err
	}
	return e.ComponentID, nil
}

// ComponentOfVariableGroupBinding: bindings carry their component directly.
func (l *ExtendedLocator) ComponentOfVariableGroupBinding(id uuid.UUID) (uuid.UUID, error) {
	b, err := l.varBindings.GetBindingByID(id)
	if err != nil {
		return uuid.Nil, err
	}
	return b.ComponentID, nil
}
