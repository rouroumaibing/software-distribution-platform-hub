package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// This file holds the small helpers the permission handlers share. Every
// permission handler used to open with the same seven lines — parse the path
// id, 400 on failure, call the service, map the error, write the envelope —
// and the duplication made "which handlers return 400 on a bad id" a question
// answered by reading each file. The helpers below pin that shape in one
// place; the handler files keep only what is specific to them (which service
// method, which model).
//
// fail is always failPermission for this package; it is passed in so the
// helpers stay free of package-level policy and remain easy to test in
// isolation.

// parseID reads the :id path parameter as a UUID. On failure it writes the
// 400 itself and reports false.
func parseID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return uuid.Nil, false
	}
	return id, true
}

// respondOne serves "GET /<resource>/:id": parse the id, call get, and write
// the item. Any error from get goes through fail.
func respondOne[T any](c *gin.Context, get func(uuid.UUID) (T, error), fail func(*gin.Context, error)) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	item, err := get(id)
	if err != nil {
		fail(c, err)
		return
	}
	common.OK(c, item)
}

// createOne serves "POST /<resource>": bind the JSON body into a new T, call
// create with it, and echo it back with 201. A bind failure is 400.
func createOne[T any](c *gin.Context, create func(*T) error, fail func(*gin.Context, error)) {
	var in T
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := create(&in); err != nil {
		fail(c, err)
		return
	}
	common.Created(c, in)
}

// deleteOne serves "DELETE /<resource>/:id": parse the id, call del, and
// return 204. Any error from del goes through fail.
func deleteOne(c *gin.Context, del func(uuid.UUID) error, fail func(*gin.Context, error)) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	if err := del(id); err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// updateOne serves "PUT /<resource>/:id": parse the id, bind the JSON body
// into a new T, call update, then re-read the row so the response carries the
// stored state rather than the request body. A bad id or body is 400.
// get returns a pointer because the generated services do; T is the model.
func updateOne[T any](c *gin.Context, update func(uuid.UUID, *T) error, get func(uuid.UUID) (*T, error), fail func(*gin.Context, error)) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	var in T
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := update(id, &in); err != nil {
		fail(c, err)
		return
	}
	updated, err := get(id)
	if err != nil {
		fail(c, err)
		return
	}
	common.OK(c, updated)
}
