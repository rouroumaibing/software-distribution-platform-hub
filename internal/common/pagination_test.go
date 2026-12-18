package common

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestParsePaginationClamps(t *testing.T) {
	cases := []struct {
		query      string
		wantPage   int
		wantSize20 int // ParsePagination
		wantLog    int // ParseLogPagination
	}{
		{"", 1, 20, 20},
		{"page=2&pageSize=50", 2, 50, 50},
		{"page=0&pageSize=0", 1, 20, 20},
		{"page=-1&pageSize=-5", 1, 20, 20},
		{"page=abc&pageSize=xyz", 1, 20, 20},
		{"pageSize=500", 1, 100, 500},
		{"pageSize=1000", 1, 100, 1000},
		{"pageSize=5000", 1, 100, 1000},
	}
	for _, tc := range cases {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/?"+tc.query, nil)
		if got := ParsePagination(c); got.Page != tc.wantPage || got.PageSize != tc.wantSize20 {
			t.Errorf("ParsePagination(%q) = %+v, want page %d size %d", tc.query, got, tc.wantPage, tc.wantSize20)
		}
		if got := ParseLogPagination(c); got.Page != tc.wantPage || got.PageSize != tc.wantLog {
			t.Errorf("ParseLogPagination(%q) = %+v, want page %d size %d", tc.query, got, tc.wantPage, tc.wantLog)
		}
	}
}
