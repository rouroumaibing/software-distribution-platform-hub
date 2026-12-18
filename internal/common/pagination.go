package common

import (
	"strconv"

	"github.com/gin-gonic/gin"
)

// Pagination holds parsed page/pageSize query params, shared by every
// module's List handler so pagination behaves identically across the API.
type Pagination struct {
	Page     int
	PageSize int
}

func (p Pagination) Offset() int { return (p.Page - 1) * p.PageSize }
func (p Pagination) Limit() int  { return p.PageSize }

// ParsePagination reads ?page=&pageSize= from the request, applying sane
// defaults and an upper bound so a client can't request an unbounded page.
// maxPageSize is the upper bound for regular list endpoints.
const maxPageSize = 100

// MaxLogPageSize is the upper bound for log chunk endpoints. A log chunk is a
// single streamed line batch, so a run of a few minutes easily holds several
// hundred chunks; capping at maxPageSize would truncate the console's initial
// load to the first 100 lines of a task with no way to notice.
const MaxLogPageSize = 1000

func ParsePagination(c *gin.Context) Pagination {
	return parsePagination(c, maxPageSize)
}

// ParseLogPagination reads ?page=&pageSize= with the log-chunk upper bound.
func ParseLogPagination(c *gin.Context) Pagination {
	return parsePagination(c, MaxLogPageSize)
}

func parsePagination(c *gin.Context, maxSize int) Pagination {
	page, err := strconv.Atoi(c.Query("page"))
	if err != nil || page < 1 {
		page = 1
	}
	pageSize, err := strconv.Atoi(c.Query("pageSize"))
	if err != nil || pageSize < 1 {
		pageSize = 20
	}
	if pageSize > maxSize {
		pageSize = maxSize
	}
	return Pagination{Page: page, PageSize: pageSize}
}
