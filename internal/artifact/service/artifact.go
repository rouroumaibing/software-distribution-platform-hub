package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/repository"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/storage"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
)

// ArtifactService has no Update — artifacts are immutable once registered.
// store may be nil (object storage unconfigured): metadata endpoints keep
// working, but URL generation returns storage.ErrNotConfigured.
type ArtifactService struct {
	repo      *repository.ArtifactRepository
	store     storage.Client
	urlExpiry time.Duration
	// runScope / globalScope back the runner-auth.md §4 signing matrix.
	// Unwired = fail-closed (no signing at all).
	runScope    RunKeyScope
	globalScope GlobalKeyScope
}

func NewArtifactService(repo *repository.ArtifactRepository, store storage.Client, urlExpiry time.Duration) *ArtifactService {
	if urlExpiry <= 0 {
		urlExpiry = 15 * time.Minute
	}
	return &ArtifactService{repo: repo, store: store, urlExpiry: urlExpiry}
}

// SetKeyScopes wires the signing authorization matrix (runner-auth.md §4).
// Both adapters come from the run stack; the artifact domain sees only the
// narrow interfaces above.
func (s *ArtifactService) SetKeyScopes(runScope RunKeyScope, globalScope GlobalKeyScope) {
	s.runScope = runScope
	s.globalScope = globalScope
}

// Register is called by the "归档阶段" task's status-sync handler once the
// script finishes uploading to object storage (via PresignUpload URL).
func (s *ArtifactService) Register(a *models.Artifact) error { return s.repo.Create(a) }

// RegisterProduced implements the run service's ArtifactRegistry interface
// (G-2 收口，2026-09-26)：当一个声明了 Produces 的任务 Succeeded 时，由
// ApplyStatus 调用，把每个 storage key 登记成制品行 —— 此前 Register 全仓
// 无调用方，上传成功后前端制品 Tab 恒空。Best-effort：单条失败记日志继续，
// 绝不让登记失败影响运行状态回写。重复 key 幂等跳过（同任务重跑场景）。
func (s *ArtifactService) RegisterProduced(componentID, runID, taskRunID uuid.UUID, taskName, version string, storageKeys []string) {
	for _, key := range storageKeys {
		if key == "" {
			continue
		}
		// G-14 idempotency: the completion hook fires on every Succeeded
		// status update (re-reports, reconcile replays), so skip keys that
		// are already registered for this component instead of piling up
		// duplicate rows. First-write-wins: later runs re-producing the same
		// key keep the original provenance (runID/taskRunID).
		exists, err := s.repo.ExistsByComponentAndKey(componentID, key)
		if err != nil {
			applog.Warnf("artifact: G-2 register produced key=%q run=%s task=%q existence probe failed: %v", key, runID, taskName, err)
		} else if exists {
			continue
		}
		artifactType := classifyArtifact(key)
		a := &models.Artifact{
			ComponentID:   componentID,
			PipelineRunID: &runID,
			TaskRunID:     &taskRunID,
			Version:       version,
			ArtifactType:  artifactType,
			StorageKey:    key,
		}
		if err := s.repo.Create(a); err != nil {
			applog.Warnf("artifact: G-2 register produced key=%q run=%s task=%q failed: %v", key, runID, taskName, err)
		}
	}
}

// classifyArtifact infers the artifact type from the storage key extension.
func classifyArtifact(key string) string {
	switch {
	case strings.HasSuffix(key, ".tgz"), strings.HasSuffix(key, ".tar.gz"), strings.HasSuffix(key, ".tar"):
		return "archive"
	case strings.HasSuffix(key, ".whl"), strings.HasSuffix(key, ".jar"), strings.HasSuffix(key, ".bin"):
		return "binary"
	case strings.HasSuffix(key, ".img"), strings.HasSuffix(key, ".image"):
		return "image"
	default:
		return "generic"
	}
}

// KeyDownloadURL mints a short-lived signed GET URL for an arbitrary storage
// key — no artifact row required. Used by the runner's consume init
// container (G-6) to fetch upstream task outputs, which live in the object
// store but are (deliberately) not necessarily registered as browsable
// artifacts.
func (s *ArtifactService) KeyDownloadURL(key string) (string, error) {
	if s.store == nil {
		return "", storage.ErrNotConfigured
	}
	return s.store.PresignDownload(key, s.urlExpiry)
}

func (s *ArtifactService) Get(id uuid.UUID) (*models.Artifact, error) {
	a, err := s.repo.GetByID(id)
	if err != nil {
		return nil, err
	}
	if a.CleanupState == models.CleanupStatePendingDeletion {
		// Logically deleted (GC retry pending): hidden from every listing,
		// so by-id reads must not resurrect it either.
		return nil, errPendingDeletion()
	}
	return a, nil
}

// errPendingDeletion is the 404 shape for rows in pending_deletion: to the
// caller the artifact no longer exists, only the GC can still see it.
func errPendingDeletion() error {
	return common.DomainErrorWithReasons(common.KindArtifact, http.StatusNotFound, 4,
		"artifact pending deletion", "制品处于待删除状态，不可访问")
}

func (s *ArtifactService) ListByComponent(componentID uuid.UUID, p common.Pagination) ([]models.Artifact, int64, error) {
	return s.repo.FindByComponentID(componentID, p)
}

// Search is the §6.2 跨组件检索。
func (s *ArtifactService) Search(f repository.ArtifactSearchFilter, p common.Pagination) ([]models.Artifact, int64, error) {
	return s.repo.Search(f, p)
}

// ScanResultInput is the POST /artifacts/:id/scan-result body (S-2 双通道的
// 推通道）：扫描器聚合结果，一次全量覆盖。Signed=false 且 Signature 留空 =
// 明确「未签名」回写（不回写 = 字段保持原值）。
type ScanResultInput struct {
	ScanStatus  string `json:"scanStatus"` // scanned（默认）
	Signed      *bool  `json:"signed,omitempty"`
	Signature   string `json:"signature,omitempty"`
	SbomSummary string `json:"sbomSummary,omitempty"`
	SevCritical int    `json:"sevCritical"`
	SevHigh     int    `json:"sevHigh"`
	SevMedium   int    `json:"sevMedium"`
	SevLow      int    `json:"sevLow"`
}

// ApplyScanResult upserts scan fields on one artifact. 幂等、全量覆盖。
func (s *ArtifactService) ApplyScanResult(id uuid.UUID, in ScanResultInput) error {
	if in.ScanStatus == "" {
		in.ScanStatus = models.ScanScanned
	}
	if in.ScanStatus != models.ScanUnscanned && in.ScanStatus != models.ScanScanning && in.ScanStatus != models.ScanScanned {
		return common.DomainErrorWithReasons(common.KindArtifact, http.StatusBadRequest, 1,
			"invalid scan status", "scanStatus 须为 unscanned/scanning/scanned")
	}
	up := map[string]any{
		"scan_status":  in.ScanStatus,
		"sev_critical": in.SevCritical,
		"sev_high":     in.SevHigh,
		"sev_medium":   in.SevMedium,
		"sev_low":      in.SevLow,
	}
	if in.Signed != nil {
		up["signed"] = *in.Signed
	}
	if in.Signature != "" {
		up["signature"] = in.Signature
	}
	if in.SbomSummary != "" {
		up["sbom_summary"] = in.SbomSummary
	}
	return s.repo.ApplyScanResult(id, up)
}

// Delete removes the DB row, then best-effort deletes the underlying object,
// and does not swallow the object error (backlog B-16 源头治理 /
// DELETE-CONTRACT §6.6-4 决策 4 第 1 步).
//
// 顺序与语义:
//   - 元数据行是权威记录，先删它；删成功即本次调用成功。
//   - 对象删除是**事后清理**。失败不会被吞掉，而是记结构化日志（artifact id /
//     component / storage key / 原因）—— 这正是"孤儿对象"的来源，必须可观测。
//   - 不把对象删除失败升级成 API 错误：元数据已经删了，返回失败会让调用方以为
//     行还在并去重试，而重试只会拿到 404 —— 那是在对调用方撒谎。
//   - 行已删、无处保留重试状态，孤儿对象由对账任务兜底：backlog B-16 的
//     "对账（仅报告）"项，清单交运维处理（§6.5 决策 4）。
func (s *ArtifactService) Delete(id uuid.UUID) error {
	a, err := s.repo.GetByID(id)
	if err != nil {
		return err
	}
	if err := s.repo.Delete(id); err != nil {
		return err
	}
	if s.store == nil {
		// 对象存储未配置：没有对象可删，元数据删除已是全部工作。
		return nil
	}
	if err := s.store.Delete(context.Background(), a.StorageKey); err != nil {
		applog.Warnf("artifact: object cleanup failed (orphan object possible) id=%s component=%s key=%s err=%v",
			a.ID, a.ComponentID, a.StorageKey, err)
	}
	return nil
}

// DownloadURL mints a short-lived signed URL against the object store
// (S3 presigned GET, or a hub-served HMAC link with the local driver).
func (s *ArtifactService) DownloadURL(id uuid.UUID) (string, error) {
	if s.store == nil {
		return "", storage.ErrNotConfigured
	}
	a, err := s.repo.GetByID(id)
	if err != nil {
		return "", err
	}
	if a.CleanupState == models.CleanupStatePendingDeletion {
		return "", errPendingDeletion()
	}
	return s.store.PresignDownload(a.StorageKey, s.urlExpiry)
}

// UploadURL mints a short-lived signed PUT URL so archive tasks can push a
// build deliverable straight to the object store without proxying bytes
// through the hub. key conventions live with the caller (e.g.
// "components/<id>/<version>/<name>").
//
// runner-auth.md §4 (#28 收口): signing is scoped. Callers present either a
// per-run token (P3) or a legacy bearer plus optional runId (P2); both
// validate key ∈ the run's declared produces ∪ consumes. The legacy bearer
// WITHOUT runId falls back to the global declared-set bridge (P1,
// deprecated) — arbitrary-key signing is dead either way. nil scopes = not
// wired: fail-closed (no signing).
// The second return reports that authorization went through the deprecated
// global declared-set bridge (legacy bearer with no run identity); the
// handler turns it into a response-level deprecation signal (runner-auth.md
// §4, #29-W). Run-scoped and fail-closed paths always report false.
func (s *ArtifactService) UploadURL(ctx context.Context, key string, runID *uuid.UUID) (string, bool, error) {
	if s.store == nil {
		return "", false, storage.ErrNotConfigured
	}
	legacy, err := s.authorizeKey(ctx, key, runID, "upload")
	if err != nil {
		return "", false, err
	}
	url, err := s.store.PresignUpload(key, s.urlExpiry)
	return url, legacy, err
}

// KeyDownloadURLScoped is the run-scoped variant of KeyDownloadURL used by
// the storage-url endpoint (G-6 consume). Same authorization matrix as
// UploadURL; consumes count as authorization declarations (a consume of an
// upstream produce IS the grant).
func (s *ArtifactService) KeyDownloadURLScoped(ctx context.Context, key string, runID *uuid.UUID) (string, bool, error) {
	if s.store == nil {
		return "", false, storage.ErrNotConfigured
	}
	legacy, err := s.authorizeKey(ctx, key, runID, "download")
	if err != nil {
		return "", false, err
	}
	url, err := s.store.PresignDownload(key, s.urlExpiry)
	return url, legacy, err
}

// authorizeKey enforces the runner-auth.md §4 matrix and reports whether the
// grant came through the deprecated global bridge. runID non-nil ⇒ run-scoped
// check (the run must be live and the key declared by it); runID nil ⇒ global
// declared-set bridge — success carries legacy=true so the caller can surface
// a response-level deprecation signal, on top of the audit log warning.
func (s *ArtifactService) authorizeKey(ctx context.Context, key string, runID *uuid.UUID, op string) (bool, error) {
	if s.runScope != nil && runID != nil {
		declared, err := s.runScope.DeclaredKeys(ctx, *runID)
		if err != nil {
			applog.Warnf("artifact: run-scoped %s authorize run=%s key=%q: %v", op, runID, key, err)
			return false, common.DomainErrorWithReasons(common.KindArtifact, http.StatusForbidden, 5,
				"key not authorized for run", "key 不在该运行声明的产物集内，拒绝签发")
		}
		if !matchDeclaredKey(key, declared) {
			return false, common.DomainErrorWithReasons(common.KindArtifact, http.StatusForbidden, 5,
				"key not authorized for run", "key 不在该运行声明的产物集内，拒绝签发")
		}
		return false, nil
	}
	// Legacy bridge (P1): key must be declared by SOME task template. The
	// placeholder segments (${PARAM}) match any non-slash span.
	if s.globalScope != nil {
		patterns, err := s.globalScope.DeclaredKeyPatterns(ctx)
		if err != nil {
			applog.Warnf("artifact: global %s authorize key=%q: %v", op, key, err)
			return false, common.DomainErrorWithReasons(common.KindArtifact, http.StatusForbidden, 5,
				"key not authorized", "key 不在任何流水线声明的产物集内，拒绝签发")
		}
		if matchDeclaredKey(key, patterns) {
			applog.Warnf("artifact: DEPRECATED legacy signing without run identity (runner-auth.md §4) op=%s key=%q", op, key)
			return true, nil
		}
		return false, common.DomainErrorWithReasons(common.KindArtifact, http.StatusForbidden, 5,
			"key not authorized", "key 不在任何流水线声明的产物集内，拒绝签发")
	}
	applog.Warnf("artifact: %s authorize denied, no key scopes wired (fail-closed) key=%q", op, key)
	return false, common.DomainErrorWithReasons(common.KindArtifact, http.StatusForbidden, 5,
		"key not authorized", "签发端点未装配归属校验面，拒绝签发")
}

// matchDeclaredKey reports whether key matches one of the declared keys.
// Exact match first; then ${PARAM} placeholders in declarations match any
// non-slash span ("payload-${VERSION}.txt" matches "payload-v1.2.txt"),
// mirroring the trigger-time ${KEY} substitution (G-5).
func matchDeclaredKey(key string, declared []string) bool {
	if len(declared) == 0 {
		return false
	}
	for _, d := range declared {
		if d == key {
			return true
		}
		if !strings.Contains(d, "${") {
			continue
		}
		if placeholderRe(d).MatchString(key) {
			return true
		}
	}
	return false
}

// placeholderRe converts one declared key into an anchored regexp: every
// "${...}" span becomes [^/]+, everything else is a literal.
func placeholderRe(declared string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	rest := declared
	for {
		open := strings.Index(rest, "${")
		if open < 0 {
			b.WriteString(regexp.QuoteMeta(rest))
			break
		}
		b.WriteString(regexp.QuoteMeta(rest[:open]))
		close := strings.Index(rest[open:], "}")
		if close < 0 {
			b.WriteString(regexp.QuoteMeta(rest[open:]))
			rest = ""
			break
		}
		b.WriteString("[^/]+")
		rest = rest[open+close+1:]
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

// RunKeyScope resolves the declared artifact keys (produces ∪ consumes,
// trigger-time param-substituted) of one pipeline run. Narrow on purpose:
// the artifact domain must not import the run stack (same stance as
// RunSource).
type RunKeyScope interface {
	// DeclaredKeys errors when the run does not exist or has reached a
	// terminal phase — a finished run must not mint new artifact URLs.
	DeclaredKeys(ctx context.Context, runID uuid.UUID) ([]string, error)
}

// GlobalKeyScope resolves the declared key patterns across ALL task
// templates — the P1 legacy bridge for callers that predate run-scoped
// signing. Patterns keep their ${PARAM} placeholders (matched via
// matchDeclaredKey).
type GlobalKeyScope interface {
	DeclaredKeyPatterns(ctx context.Context) ([]string, error)
}

// URLExpiry exposes the signed-URL lifetime for API responses.
func (s *ArtifactService) URLExpiry() time.Duration { return s.urlExpiry }

// --- Two-phase upload + unified download (object-storage-switch.md §8/§9) ---

// UploadMeta carries the metadata an upload needs beyond the byte stream.
// ComponentID/Version come from server-side resolution (run → pipeline →
// component), never from client input.
type UploadMeta struct {
	ComponentID uuid.UUID
	RunID       *uuid.UUID
	TaskRunID   *uuid.UUID
	Version     string
	// Name is the original file name; only its base segment survives.
	Name string
}

// RunSource resolves a pipeline run to its owning component. Narrow on
// purpose: the upload handler must derive attribution server-side, but the
// artifact domain must not depend on the whole run/pipeline stack.
type RunSource interface {
	// ComponentOfRun returns the owning component and a sensible version
	// label for the run.
	ComponentOfRun(ctx context.Context, runID uuid.UUID) (uuid.UUID, string, error)
}

// keyFromID derives the opaque storage key from the artifact ID: two levels
// of fan-out keep any single directory small (§5 of object-storage-switch.md).
func keyFromID(id uuid.UUID) string {
	hexID := id.String()
	return "artifacts/" + hexID[:2] + "/" + hexID[2:4] + "/" + hexID
}

// UploadStream implements the two-phase upload: insert the row in
// uploading state, stream the body into the store, then flip the row to
// ready with the size/checksum captured by the store. Any failure removes
// the row and best-effort removes the object, so no zombie uploads linger.
func (s *ArtifactService) UploadStream(ctx context.Context, meta UploadMeta, r io.Reader, maxSize int64) (*models.Artifact, error) {
	if s.store == nil {
		return nil, storage.ErrNotConfigured
	}
	st, ok := s.store.(storage.Store)
	if !ok {
		return nil, storage.ErrNotConfigured
	}
	name := path.Base(filepath.FromSlash(strings.Trim(meta.Name, " ")))
	if name == "" || name == "." || name == ".." || name == "/" {
		return nil, common.DomainErrorWithReasons(common.KindArtifact, http.StatusBadRequest, 2,
			"invalid artifact name", "artifact name 不能为空或包含路径段")
	}
	version := meta.Version
	if version == "" {
		version = "unversioned"
	}
	artifactID := uuid.New()
	a := &models.Artifact{
		ID:            artifactID,
		ComponentID:   meta.ComponentID,
		PipelineRunID: meta.RunID,
		TaskRunID:     meta.TaskRunID,
		Version:       version,
		ArtifactType:  classifyArtifact(name),
		Name:          name,
		StorageKey:    keyFromID(artifactID),
		UploadStatus:  models.UploadStatusUploading,
	}
	if err := s.repo.Create(a); err != nil {
		return nil, err
	}
	info, err := st.Put(ctx, a.StorageKey, r, maxSize)
	if err != nil {
		// Roll back both sides best-effort: the store write is atomic (a
		// failed Put never leaves a visible object), the row must not survive
		// as a forever-uploading zombie — the GC stale sweep is the backstop,
		// not the primary path.
		if derr := st.Delete(ctx, a.StorageKey); derr != nil {
			applog.Warnf("artifact: rollback object after failed upload key=%s err=%v", a.StorageKey, derr)
		}
		if derr := s.repo.Delete(a.ID); derr != nil {
			applog.Warnf("artifact: rollback row after failed upload id=%s err=%v", a.ID, derr)
		}
		return nil, err
	}
	if err := s.repo.CompleteUpload(a.ID, info.Size, info.SHA256); err != nil {
		return nil, err
	}
	a.UploadStatus = models.UploadStatusReady
	a.SizeBytes = &info.Size
	a.Checksum = info.SHA256
	return a, nil
}

// DownloadResult is the two response shapes of the unified download entry
// (§9): object-store backends answer 302 to a presigned URL (bytes bypass
// the hub); filesystem backends stream through the hub.
type DownloadResult struct {
	// RedirectURL is set for object-store backends (HTTP 302 target).
	RedirectURL string
	// Reader is set for filesystem backends; the handler serves it with
	// http.ServeContent. Close is the handler's responsibility.
	Reader io.ReadSeekCloser
	Info   storage.ObjectInfo
	// Artifact is the resolved metadata row (Name drives Content-Disposition).
	Artifact *models.Artifact
}

// Download resolves the unified download entry for one artifact.
func (s *ArtifactService) Download(ctx context.Context, id uuid.UUID) (*DownloadResult, error) {
	if s.store == nil {
		return nil, storage.ErrNotConfigured
	}
	st, ok := s.store.(storage.Store)
	if !ok {
		return nil, storage.ErrNotConfigured
	}
	a, err := s.repo.GetByID(id)
	if err != nil {
		return nil, err
	}
	if a.UploadStatus != models.UploadStatusReady {
		return nil, common.DomainErrorWithReasons(common.KindArtifact, http.StatusConflict, 3,
			"upload not finished", "制品仍在上传中，尚未就绪")
	}
	if a.CleanupState == models.CleanupStatePendingDeletion {
		return nil, errPendingDeletion()
	}
	filename := a.Name
	if filename == "" {
		filename = path.Base(a.StorageKey)
	}
	url, err := st.PresignGet(ctx, a.StorageKey, filename, s.urlExpiry)
	if err == nil {
		return &DownloadResult{RedirectURL: url, Artifact: a}, nil
	}
	if !errors.Is(err, storage.ErrUnsupported) {
		return nil, err
	}
	// Filesystem backend: the hub streams the bytes itself.
	rc, info, err := st.Open(ctx, a.StorageKey)
	if err != nil {
		return nil, err
	}
	return &DownloadResult{Reader: rc, Info: info, Artifact: a}, nil
}
