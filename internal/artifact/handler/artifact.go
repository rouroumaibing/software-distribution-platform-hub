package handler

import (
	"errors"
	"mime"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/repository"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/storage"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
)

// ArtifactHandler is hand-written (no common.RegisterCRUD) because there's
// no Update route — artifacts are immutable, and download answers either a
// 302 redirect (object store) or streamed bytes (filesystem).
type ArtifactHandler struct {
	svc     *service.ArtifactService
	runs    service.RunSource // nil = run-scoped upload unavailable (501)
	maxSize int64             // upload body cap; <= 0 = unbounded
}

func NewArtifactHandler(svc *service.ArtifactService, runs service.RunSource, maxSize int64) *ArtifactHandler {
	return &ArtifactHandler{svc: svc, runs: runs, maxSize: maxSize}
}

func (h *ArtifactHandler) RegisterRoutes(rg *gin.RouterGroup) {
	rg.GET("/components/:id/artifacts", h.ListByComponent)
	rg.GET("/artifacts/:id", h.Get)
	rg.GET("/artifacts/:id/download", h.Download)
	// POST (not GET) so it doesn't collide with /artifacts/:id in gin's tree.
	rg.POST("/artifacts/upload-url", h.UploadURL)
	// G-6：按 storage key 签发 GET URL（不要求登记过制品行），runner 的
	// consume init 容器用它在流水线任务间搬运产物。
	rg.POST("/artifacts/storage-url", h.StorageURL)
	// 两阶段上传（object-storage-switch.md §8）：runner 归档任务把产物字节
	// 直接 PUT 给 hub（流式），DB 行先建（uploading）后翻转（ready）。
	// run-scoped：归属由服务端从 run → pipeline → component 解析。
	rg.PUT("/runs/:id/artifacts/:name", h.UploadStream)
	rg.DELETE("/artifacts/:id", h.Delete)
	// §6.2 跨组件检索（服务树第二视图数据源）。
	rg.GET("/artifacts", h.Search)
	// S-2 裁定的双通道「推」端点：外部扫描器回写安全字段。
	rg.POST("/artifacts/:id/scan-result", h.ScanResult)
}

func (h *ArtifactHandler) ListByComponent(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	p := common.ParsePagination(c)
	items, total, err := h.svc.ListByComponent(componentID, p)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OKPaged(c, items, total, p)
}

func (h *ArtifactHandler) Get(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	item, err := h.svc.Get(id)
	if err != nil {
		common.Fail(c, http.StatusNotFound, err)
		return
	}
	common.OK(c, item)
}

// Download is the unified download entry (object-storage-switch.md §9):
// object-store backends answer 302 to a short-lived presigned URL (bytes
// bypass the hub); filesystem backends stream through the hub with
// attachment + nosniff headers so the browser never renders artifact bytes
// inline (stored-XSS guard). The client follows the response directly —
// no "fetch URL then jump" round trip anymore.
func (h *ArtifactHandler) Download(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	res, err := h.svc.Download(c.Request.Context(), id)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrNotConfigured):
			common.Fail(c, http.StatusServiceUnavailable, err)
		case errors.Is(err, storage.ErrNotFound):
			common.Fail(c, http.StatusNotFound, err)
		case errors.Is(err, storage.ErrTooLarge):
			common.Fail(c, http.StatusRequestEntityTooLarge, err)
		default:
			var ae *common.APIError
			if errors.As(err, &ae) {
				common.Fail(c, ae.Code, err)
			} else {
				common.Fail(c, http.StatusInternalServerError, err)
			}
		}
		return
	}
	if res.RedirectURL != "" {
		c.Redirect(http.StatusFound, res.RedirectURL)
		return
	}
	defer res.Reader.Close()
	a := res.Artifact
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": a.Name})
	if disposition == "" {
		disposition = "attachment"
	}
	c.Header("Content-Disposition", disposition)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("ETag", `"`+a.Checksum+`"`)
	c.Header("Content-Type", "application/octet-stream")
	if res.Info.ModTime.IsZero() {
		res.Info.ModTime = a.CreatedAt
	}
	// Range / If-None-Match / If-Modified-Since semantics are the stdlib's.
	http.ServeContent(c.Writer, c.Request, a.Name, res.Info.ModTime, res.Reader)
}

// UploadStream is the two-phase upload endpoint: PUT
// /runs/{runId}/artifacts/{name}. The body is streamed straight into the
// store (no full-body buffering); the DB row is created in uploading state
// and flipped to ready once the bytes are stored and checksummed.
func (h *ArtifactHandler) UploadStream(c *gin.Context) {
	if h.runs == nil {
		common.Fail(c, http.StatusNotImplemented, errors.New("run-scoped artifact upload is not wired"))
		return
	}
	runID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	name := c.Param("name")
	if name == "" {
		common.Fail(c, http.StatusBadRequest, errors.New("artifact name is required"))
		return
	}
	componentID, version, err := h.runs.ComponentOfRun(c.Request.Context(), runID)
	if err != nil {
		common.Fail(c, http.StatusNotFound, err)
		return
	}
	// Cap the body so a runaway uploader cannot fill the disk; the store's
	// Put applies the same limit again as a second line of defense.
	if h.maxSize > 0 {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, h.maxSize)
	}
	a, err := h.svc.UploadStream(c.Request.Context(), service.UploadMeta{
		ComponentID: componentID,
		RunID:       &runID,
		Version:     version,
		Name:        name,
	}, c.Request.Body, h.maxSize)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrNotConfigured):
			common.Fail(c, http.StatusServiceUnavailable, err)
		case errors.Is(err, storage.ErrTooLarge):
			common.Fail(c, http.StatusRequestEntityTooLarge, err)
		default:
			common.Fail(c, http.StatusBadRequest, err)
		}
		return
	}
	common.OK(c, a)
}

// UploadURLRequest asks the hub to mint a signed PUT URL for an archive task
// to push a build deliverable straight into the object store.
type UploadURLRequest struct {
	// Key is the storage key, e.g. "components/<id>/<version>/<name>".
	Key string `json:"key" binding:"required"`
	// RunID (optional) scopes the signing: the key must be declared by this
	// run's produces/consumes (runner-auth.md §4). A per-run token carries
	// its own runID — the body field is then redundant. Legacy callers
	// without either fall back to the deprecated global declared-set bridge.
	RunID string `json:"runId,omitempty"`
}

// resolveRunScope implements the runner-auth.md §4 identity precedence:
// per-run token wins (its runID is authoritative), then an explicit body
// runId, then nil (deprecated global bridge inside the service).
func resolveRunScope(c *gin.Context, req *UploadURLRequest) (*uuid.UUID, error) {
	if rt := middleware.CurrentRunToken(c); rt != nil {
		id, err := uuid.Parse(rt.RunID)
		if err != nil {
			return nil, err
		}
		return &id, nil
	}
	if req.RunID == "" {
		return nil, nil
	}
	id, err := uuid.Parse(req.RunID)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// failSigning maps signing errors by their own semantics (runner-auth.md
// §4): a 403-coded APIError (key outside the authorized declared set) must
// travel as HTTP 403, not collapse into the handler's legacy 400 bucket.
func failSigning(c *gin.Context, err error) {
	var ae *common.APIError
	if errors.As(err, &ae) && ae.Code == http.StatusForbidden {
		common.Fail(c, http.StatusForbidden, err)
		return
	}
	common.Fail(c, http.StatusBadRequest, err)
}

// deprecatedSigningErrorCode marks a legacy-bridge signing success. Scheme is
// ERR.<module 11 = artifact><HTTP 200 bucket><seq 1>: the 200 middle segment
// says "deprecation warning on an otherwise successful response" — a stable,
// self-describing code so template authors see migration pressure in the
// response body itself (runner-auth.md §4, #29-W).
const deprecatedSigningErrorCode = "ERR.11200001"

// stampDeprecatedSigning adds the response-level deprecation signal to a
// successful bridge-path signing response. Fields are additive: callers
// reading url/expiresInSeconds keep working unchanged.
func stampDeprecatedSigning(resp gin.H) {
	resp["deprecated"] = true
	resp["errorCode"] = deprecatedSigningErrorCode
	resp["message"] = "legacy signing without run identity is deprecated; " +
		"migrate to per-run token ($SDP_RUN_TOKEN) + runId ($SDP_RUN_ID)" +
		"（旧版无运行身份签发已弃用，请迁移到 per-run token）"
}

func (h *ArtifactHandler) UploadURL(c *gin.Context) {
	var req UploadURLRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	runID, err := resolveRunScope(c, &req)
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	url, legacy, err := h.svc.UploadURL(c.Request.Context(), req.Key, runID)
	if err != nil {
		if errors.Is(err, storage.ErrNotConfigured) {
			common.Fail(c, http.StatusServiceUnavailable, err)
			return
		}
		failSigning(c, err)
		return
	}
	resp := gin.H{"url": url, "expiresInSeconds": h.expirySeconds()}
	if legacy {
		stampDeprecatedSigning(resp)
	}
	common.OKNoEscape(c, resp)
}

func (h *ArtifactHandler) expirySeconds() int {
	return int(h.svc.URLExpiry().Seconds())
}

// StorageURL mints a signed GET URL for a raw storage key (G-6 consume).
// Unlike Download (by artifact id) this does not require the key to be
// registered — intra-pipeline hand-offs are ephemeral by design. Key-scope
// authorization is identical to UploadURL (runner-auth.md §4).
func (h *ArtifactHandler) StorageURL(c *gin.Context) {
	var req UploadURLRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	runID, err := resolveRunScope(c, &req)
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	url, legacy, err := h.svc.KeyDownloadURLScoped(c.Request.Context(), req.Key, runID)
	if err != nil {
		if errors.Is(err, storage.ErrNotConfigured) {
			common.Fail(c, http.StatusServiceUnavailable, err)
			return
		}
		failSigning(c, err)
		return
	}
	resp := gin.H{"url": url, "expiresInSeconds": h.expirySeconds()}
	if legacy {
		stampDeprecatedSigning(resp)
	}
	common.OKNoEscape(c, resp)
}

func (h *ArtifactHandler) Delete(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := h.svc.Delete(id); err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// Search godoc
//
//	@Summary	跨组件制品检索（§6.2）
//	@Produce	json
//	@Param		version		query	string	false	"版本子串"
//	@Param		name		query	string	false	"storage key 子串"
//	@Param		componentId	query	string	false	"限定组件"
//	@Param		type		query	string	false	"image/binary/archive/generic"
//	@Param		since		query	string	false	"RFC3339 下界"
//	@Param		until		query	string	false	"RFC3339 上界"
//	@Param		scanStatus	query	string	false	"unscanned/scanning/scanned"
//	@Param		signed		query	string	false	"true/false"
//	@Success	200			{object}	common.Envelope
//	@Router		/artifacts [get]
func (h *ArtifactHandler) Search(c *gin.Context) {
	f := repository.ArtifactSearchFilter{}
	f.Version = c.Query("version")
	f.Name = c.Query("name")
	f.ArtifactType = c.Query("type")
	f.ScanStatus = c.Query("scanStatus")
	if v := c.Query("componentId"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			common.Fail(c, http.StatusBadRequest, err)
			return
		}
		f.ComponentID = id
	}
	parseTime := func(key string) (*time.Time, error) {
		v := c.Query(key)
		if v == "" {
			return nil, nil
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return nil, err
		}
		return &t, nil
	}
	var err error
	if f.Since, err = parseTime("since"); err != nil {
		common.Fail(c, http.StatusBadRequest, errors.New("since 须为 RFC3339"))
		return
	}
	if f.Until, err = parseTime("until"); err != nil {
		common.Fail(c, http.StatusBadRequest, errors.New("until 须为 RFC3339"))
		return
	}
	if v := c.Query("signed"); v != "" {
		b := v == "true"
		f.Signed = &b
	}
	p := common.ParsePagination(c)
	items, total, err := h.svc.Search(f, p)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OKPaged(c, items, total, p)
}

// ScanResult godoc
//
//	@Summary	回写制品扫描结果（S-2 双通道推端点）
//	@Accept		json
//	@Produce	json
//	@Param		body	body	service.ScanResultInput	true	"扫描器聚合结果，全量覆盖"
//	@Success	200		{object}	common.Envelope
//	@Router		/artifacts/{id}/scan-result [post]
func (h *ArtifactHandler) ScanResult(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	var in service.ScanResultInput
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := h.svc.ApplyScanResult(id, in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	common.OK(c, gin.H{"updated": true})
}
