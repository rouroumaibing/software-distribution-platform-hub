package common

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// APIVersionV1 is the API version stamped on every structured response/error,
// matching the legacy go-devops-gin response contract.
const APIVersionV1 = "v1"

// Status mirrors the legacy response status field.
type Status string

const (
	StatusSuccess Status = "Success"
	StatusFailure Status = "Failure"
)

// Kind namespaces an error to a resource domain. The two-digit module number
// derived from Kind forms the first part of an ErrorCode.
type Kind string

const (
	KindBase       Kind = "Base"
	KindAuth       Kind = "Auth"
	KindOrg        Kind = "Org"
	KindCatalog    Kind = "Catalog"
	KindService    Kind = "Service"
	KindComponent  Kind = "Component"
	KindTarget     Kind = "Target"
	KindEnv        Kind = "Environment"
	KindPipeline   Kind = "Pipeline"
	KindRun        Kind = "Run"
	KindPermission Kind = "Permission"
	KindArtifact   Kind = "Artifact"
	KindCredential Kind = "Credential"
)

// kindModule maps each Kind to its two-digit module number in the ErrorCode
// scheme (ERR.<mod><http><seq>). Catalog and Service share module 04 because
// the catalog is the service registry in this platform.
var kindModule = map[Kind]string{
	KindBase:       "01",
	KindAuth:       "02",
	KindOrg:        "03",
	KindCatalog:    "04",
	KindService:    "04",
	KindComponent:  "05",
	KindTarget:     "06",
	KindEnv:        "07",
	KindPipeline:   "08",
	KindRun:        "09",
	KindPermission: "10",
	KindArtifact:   "11",
	KindCredential: "12",
}

// APIError is a coded error carrying a stable ErrorCode (e.g. ERR.01400001),
// an HTTP status, and a human-facing message. It implements error and is the
// value the hub's shared plumbing (RegisterCRUD, AbortWithError) returns,
// ported from the legacy go-devops-gin response contract.
type APIError struct {
	Kind         Kind   `json:"kind"`
	APIVersion   string `json:"apiVersion"`
	Status       Status `json:"status"`
	Code         int    `json:"code"`
	ErrorCode    string `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
	Message      string `json:"message"`
	// Reasons carries a structured, human-readable list of *why* an operation
	// was rejected — e.g. the residual child resources blocking a delete. It is
	// omitted from the JSON body when empty, so existing single-message
	// responses keep their shape (DELETE-CONTRACT §2.2).
	Reasons []string `json:"reasons,omitempty"`
}

// Error implements the error interface.
func (e *APIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.ErrorMessage
}

// WithMessage overrides the human-facing message and returns e for chaining.
func (e *APIError) WithMessage(msg string) *APIError {
	e.Message = msg
	return e
}

// WithError folds an underlying error's message into Message (for debugging)
// and returns e for chaining.
// WithError returns an APIError carrying err.Error() as the message. It
// returns a copy: these singletons sit on request hot paths (every
// toAPIError fallthrough hits one), so mutating them in place would let one
// request's error message leak into another's response and race the write.
// The copy's Reasons slice is detached as well, so later WithReasons calls
// on the copy never append into the singleton's backing array.
func (e *APIError) WithError(err error) *APIError {
	if err == nil {
		return e
	}
	clone := *e
	clone.Message = err.Error()
	clone.Reasons = append([]string(nil), clone.Reasons...)
	return &clone
}

// WithReasons appends to the structured reasons list and returns e for chaining.
func (e *APIError) WithReasons(reasons ...string) *APIError {
	if len(reasons) > 0 {
		e.Reasons = append(e.Reasons, reasons...)
	}
	return e
}

// NewAPIError builds a coded error. seq is a 1-based counter within the
// (kind, httpCode) bucket so multiple distinct errors can share a code family
// (e.g. ERR.08400001, ERR.08400002 for two different pipeline 400s).
func NewAPIError(kind Kind, httpCode, seq int, msg string) *APIError {
	mod, ok := kindModule[kind]
	if !ok {
		mod = "01"
	}
	errorCode := fmt.Sprintf("ERR.%s%03d%03d", mod, httpCode, seq)
	return &APIError{
		Kind:         kind,
		APIVersion:   APIVersionV1,
		Status:       StatusFailure,
		Code:         httpCode,
		ErrorCode:    errorCode,
		ErrorMessage: msg,
	}
}

// Predefined base errors (ERR.01 series). Modules extend these with
// domain-specific constructors below.
var (
	ErrInternal     = NewAPIError(KindBase, http.StatusInternalServerError, 1, "Internal Server Error")
	ErrBadRequest   = NewAPIError(KindBase, http.StatusBadRequest, 1, "Invalid Parameter")
	ErrForbidden    = NewAPIError(KindBase, http.StatusForbidden, 1, "Forbidden")
	ErrUnauthorized = NewAPIError(KindBase, http.StatusUnauthorized, 1, "Unauthorized")
	ErrNotFound     = NewAPIError(KindBase, http.StatusNotFound, 1, "Not Found")
)

// DomainError is a convenience constructor for module-specific errors that
// follow the same family as the base errors. Example:
//
//	var ErrPipelineNotFound = DomainError(KindPipeline, http.StatusNotFound, 1, "Pipeline Not Found")
func DomainError(kind Kind, httpCode, seq int, msg string) *APIError {
	return NewAPIError(kind, httpCode, seq, msg)
}

// DomainErrorWithReasons builds a coded error that also carries a structured
// reasons list. Used by the deletion contract: a 409 whose body is
// { "reasons": ["...", "..."] } (DELETE-CONTRACT §2.2).
func DomainErrorWithReasons(kind Kind, httpCode, seq int, msg string, reasons ...string) *APIError {
	ae := NewAPIError(kind, httpCode, seq, msg)
	if len(reasons) > 0 {
		ae.Reasons = reasons
	}
	return ae
}

// toAPIError normalizes any error into an *APIError. *APIError passes through;
// gorm.ErrRecordNotFound maps to ErrNotFound; everything else becomes
// ErrInternal so no raw stack trace leaks to the client.
func toAPIError(err error) *APIError {
	if err == nil {
		return nil
	}
	if ae, ok := err.(*APIError); ok {
		return ae
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound.WithError(err)
	}
	return ErrInternal.WithError(err)
}

// AbortWithError writes a structured error envelope and aborts the Gin chain.
// Use it for service/repository errors so clients get a stable ErrorCode.
func AbortWithError(c *gin.Context, err error) {
	ae := toAPIError(err)
	c.AbortWithStatusJSON(ae.Code, Envelope{ErrorCode: ae.ErrorCode, Error: ae.Error(), Reasons: ae.Reasons})
}

// ErrResourceNotFound is a plain sentinel — deliberately NOT an *APIError.
// The authorization middleware maps it to 404 when a route's path parameter
// names a pipeline/run that doesn't exist, and it is compared with errors.Is
// only. It stays a bare error so it carries no mutable package-level state:
// the *APIError singletons (ErrNotFound, ErrBadRequest, ...) get rewritten
// in place by WithError, which is unsafe under concurrent requests, and a
// hot-path middleware should not touch them.
var ErrResourceNotFound = errors.New("resource not found")
