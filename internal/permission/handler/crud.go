package handler

import (
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// This file holds the small helpers the permission handlers share: parse the
// path id (400 on failure), call the service, map the error, write the
// envelope. The handler files keep only what is specific to them (which
// service method, which model).
//
// fail is always failPermission for this package; it is passed in so the
// helpers stay free of package-level policy and remain easy to test in
// isolation.

// parseID reads the :id path parameter as a UUID. On failure it writes the
// 400 itself and reports false.
func parseID(c *gin.Context) (uuid.UUID, bool) { return common.ParseID(c, "id") }

// respondOne serves "GET /<resource>/:id". Thin wrapper over
// common.RespondOne so this package's handlers read the same as before
// the helpers were promoted (#86).
func respondOne[T any](c *gin.Context, get func(uuid.UUID) (T, error), fail func(*gin.Context, error)) {
	common.RespondOne[T](c, get, fail)
}

// createOne serves "POST /<resource>".
func createOne[T any](c *gin.Context, create func(*T) error, fail func(*gin.Context, error)) {
	common.CreateOne[T](c, create, fail)
}

// updateOne serves "PUT /<resource>/:id" and re-reads the row.
func updateOne[T any](c *gin.Context, update func(uuid.UUID, *T) error, get func(uuid.UUID) (*T, error), fail func(*gin.Context, error)) {
	common.UpdateOne[T](c, update, get, fail)
}

// deleteOne serves "DELETE /<resource>/:id".
func deleteOne(c *gin.Context, del func(uuid.UUID) error, fail func(*gin.Context, error)) {
	common.DeleteOne(c, del, fail)
}
