package objectstore

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	artifactstorage "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/storage"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// Handler exposes the platform-admin object-storage switch. Read returns no
// credential material; write stores it encrypted and swaps the live client.
type Handler struct {
	store    Store
	switcher *artifactstorage.Switchable
	cipher   *Cipher
}

func NewHandler(store Store, switcher *artifactstorage.Switchable, cipher *Cipher) *Handler {
	return &Handler{store: store, switcher: switcher, cipher: cipher}
}

// probe verifies connectivity and credentials without side effects. The admin
// switch only produces S3 drivers; a HEAD-bucket request is enough and needs
// less permission than listing the whole bucket.
func probe(ctx context.Context, client artifactstorage.Client) error {
	s3, ok := client.(*artifactstorage.S3)
	if !ok {
		return errors.New("objectstore: driver does not support connectivity probe")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return s3.Check(ctx)
}

// Get godoc
//
//	@Summary	读取当前对象存储配置（凭据不回显）
//	@Produce	json
//	@Success	200	{object}	common.Envelope{data=PublicView}
//	@Router		/platform/settings/object-storage [get]
func (h *Handler) Get(c *gin.Context) {
	s, found, err := Load(h.store)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	if !found {
		common.OK(c, nil)
		return
	}
	common.OK(c, s.Public())
}

// Put godoc
//
//	@Summary	保存并立即生效对象存储配置
//	@Accept		json
//	@Produce	json
//	@Param		body	body	Config	true	"空凭据字段表示沿用已存凭据"
//	@Success	200	{object}	common.Envelope{data=PublicView}
//	@Router		/platform/settings/object-storage [put]
func (h *Handler) Put(c *gin.Context) {
	var in Config
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := Validate(in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	prev, _, err := Load(h.store)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	rev, err := NewRevision()
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	raw, err := Encode(in, &prev, h.cipher, rev)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrNoCipher) {
			status = http.StatusInternalServerError
		}
		common.Fail(c, status, err)
		return
	}
	s, err := Unmarshal(raw)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	client, err := s.Client(h.cipher)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	if err := EnsureBucket(c.Request.Context(), client, s.AutoCreateBucket); err != nil {
		common.Fail(c, http.StatusBadGateway, err)
		return
	}
	if err := probe(c.Request.Context(), client); err != nil {
		common.Fail(c, http.StatusBadGateway, err)
		return
	}
	if err := Save(h.store, raw); err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	h.switcher.Swap(client)
	common.OK(c, s.Public())
}

// Test godoc
//
//	@Summary	校验对象存储连通性（不落库、不切换）
//	@Accept		json
//	@Produce	json
//	@Param		body	body	Config	true	"待校验配置"
//	@Success	200	{object}	common.Envelope
//	@Router		/platform/settings/object-storage/test [post]
func (h *Handler) Test(c *gin.Context) {
	var in Config
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := Validate(in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	prev, _, err := Load(h.store)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	raw, err := Encode(in, &prev, h.cipher, "test")
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	s, err := Unmarshal(raw)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	client, err := s.Client(h.cipher)
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	// Test is read-only: no bucket creation, no persistence, no swap.
	if err := probe(c.Request.Context(), client); err != nil {
		common.Fail(c, http.StatusBadGateway, err)
		return
	}
	common.OK(c, gin.H{"ok": true, "endpoint": s.Endpoint, "bucket": s.Bucket})
}

// Activate builds a client from a stored profile and swaps it in. Used both at
// startup and by the cross-replica watcher.
func (h *Handler) Activate(ctx context.Context, s Stored) error {
	client, err := s.Client(h.cipher)
	if err != nil {
		return err
	}
	if err := EnsureBucket(ctx, client, s.AutoCreateBucket); err != nil {
		return err
	}
	h.switcher.Swap(client)
	return nil
}
