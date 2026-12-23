package common

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// This file holds the per-request helpers behind the CRUD skeleton every
// domain handler repeats: read the :id path parameter, call one service
// method, map the error, write the envelope (#86). They are deliberately
// small and take the domain's error mapper as a value, because each
// domain maps service errors differently (permission maps *APIError to
// its own status; artifact treats every miss as 404). RegisterCRUD above
// is the full-route version for services that fit CRUDService exactly.

// ParseID reads a path parameter as a UUID. On failure it writes the 400
// itself and reports false, so callers can `id, ok := ParseID(...)` and
// return.
func ParseID(c *gin.Context, param string) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param(param))
	if err != nil {
		Fail(c, http.StatusBadRequest, err)
		return uuid.Nil, false
	}
	return id, true
}

// FailFunc is the per-domain error mapper the One-helpers call when the
// service returns an error. It owns the status code decision.
type FailFunc func(*gin.Context, error)

// RespondOne serves "GET /<resource>/:id": parse the id, call get, write
// the item.
func RespondOne[T any](c *gin.Context, get func(uuid.UUID) (T, error), fail FailFunc) {
	id, ok := ParseID(c, "id")
	if !ok {
		return
	}
	item, err := get(id)
	if err != nil {
		fail(c, err)
		return
	}
	OK(c, item)
}

// CreateOne serves "POST /<resource>": bind the JSON body into a new T,
// call create with it, and echo it back with 201. A bind failure is 400.
// Services that normalize fields on create should use EchoCreated
// instead so the client receives the committed row, not the bound body.
func CreateOne[T any](c *gin.Context, create func(*T) error, fail FailFunc) {
	var in T
	if err := c.ShouldBindJSON(&in); err != nil {
		Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := create(&in); err != nil {
		fail(c, err)
		return
	}
	Created(c, in)
}

// UpdateOne serves "PUT /<resource>/:id": parse the id, bind the body,
// call update, then re-read the row so the response carries the stored
// state rather than the request body. get returns a pointer because the
// generated services do; T is the model. A bad id or body is 400.
func UpdateOne[T any](c *gin.Context, update func(uuid.UUID, *T) error, get func(uuid.UUID) (*T, error), fail FailFunc) {
	id, ok := ParseID(c, "id")
	if !ok {
		return
	}
	var in T
	if err := c.ShouldBindJSON(&in); err != nil {
		Fail(c, http.StatusBadRequest, err)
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
	OK(c, updated)
}

// DeleteOne serves "DELETE /<resource>/:id": parse the id, call del,
// return 204.
func DeleteOne(c *gin.Context, del func(uuid.UUID) error, fail FailFunc) {
	id, ok := ParseID(c, "id")
	if !ok {
		return
	}
	if err := del(id); err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// AbortWithError is the FailFunc for domains whose services return
// *APIError (or wrap one) and want the common status mapping.
func AbortFail(c *gin.Context, err error) { AbortWithError(c, err) }
