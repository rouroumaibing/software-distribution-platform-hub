package common

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// CRUDService is the minimal interface RegisterCRUD needs from a module's
// service layer; every module's XxxService satisfies this automatically as
// long as its method signatures match — no explicit "implements" needed.
type CRUDService[T any] interface {
	Create(*T) error
	Get(uuid.UUID) (*T, error)
	Update(uuid.UUID, *T) error
	Delete(uuid.UUID) error
}

// Getter is the read half of CRUDService. Echo helpers take only this so a
// service whose Create carries extra parameters (owner stamping, audit
// subject) can still reuse the committed-row echo.
type Getter[T any] interface {
	Get(uuid.UUID) (*T, error)
}

// EchoCreated writes a 201 with the persisted row. The row is re-read from
// the store rather than echoing the bound request body: the body carries a
// zero ID when the client omits it, and any field the service normalizes or
// refuses to change (immutable columns, server-stamped values) would
// otherwise come back as the client sent it rather than as stored.
//
// If the re-read fails the row is already committed, so failing the request
// would make the client retry and create a duplicate. The bound body is
// echoed instead and the re-read error is attached to the request's error
// chain (c.Error) for the logging middleware; the body is the best
// available representation and the client can re-fetch by ID.
func EchoCreated[T any, PT interface {
	*T
	GetID() uuid.UUID
}](c *gin.Context, svc Getter[T], in *T) {
	id := PT(in).GetID()
	created, err := svc.Get(id)
	if err != nil {
		// c.Error attaches to the request's error chain so the logging
		// middleware emits it with the request's own trace context; the
		// common package stays free of a logger dependency.
		_ = c.Error(err)
		Created(c, in)
		return
	}
	Created(c, created)
}

// EchoUpdated is EchoCreated's 200 counterpart for PUT: same re-read, same
// committed-row fallback.
func EchoUpdated[T any](c *gin.Context, svc Getter[T], id uuid.UUID, in *T) {
	updated, err := svc.Get(id)
	if err != nil {
		_ = c.Error(err)
		OK(c, in)
		return
	}
	OK(c, updated)
}

// RegisterCRUD wires up POST/GET/:id/PUT/:id/DELETE/:id for a single-entity
// resource at basePath (e.g. "/orgs"). Parent-scoped listing (almost every
// module needs one, e.g. components under a service) varies too much per
// module to generalize, so each module's handler adds that route itself.
//
// The PT constraint lets the generic read the primary key off T; every model
// embedding Base or BaseNoSoftDelete satisfies it without extra code.
func RegisterCRUD[T any, PT interface {
	*T
	GetID() uuid.UUID
}](rg *gin.RouterGroup, basePath string, svc CRUDService[T]) {
	rg.POST(basePath, func(c *gin.Context) {
		var in T
		if err := c.ShouldBindJSON(&in); err != nil {
			AbortWithError(c, ErrBadRequest.WithError(err))
			return
		}
		if err := svc.Create(&in); err != nil {
			AbortWithError(c, err)
			return
		}
		EchoCreated[T, PT](c, svc, &in)
	})

	rg.GET(basePath+"/:id", func(c *gin.Context) {
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			AbortWithError(c, ErrBadRequest.WithError(err))
			return
		}
		item, err := svc.Get(id)
		if err != nil {
			AbortWithError(c, err)
			return
		}
		OK(c, item)
	})

	rg.PUT(basePath+"/:id", func(c *gin.Context) {
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			AbortWithError(c, ErrBadRequest.WithError(err))
			return
		}
		var in T
		if err := c.ShouldBindJSON(&in); err != nil {
			AbortWithError(c, ErrBadRequest.WithError(err))
			return
		}
		if err := svc.Update(id, &in); err != nil {
			AbortWithError(c, err)
			return
		}
		EchoUpdated[T](c, svc, id, &in)
	})

	rg.DELETE(basePath+"/:id", func(c *gin.Context) {
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			AbortWithError(c, ErrBadRequest.WithError(err))
			return
		}
		if err := svc.Delete(id); err != nil {
			AbortWithError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
}
