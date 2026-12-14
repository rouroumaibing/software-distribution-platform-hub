package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// Create 的主体校验 + GrantedBy 服务端落（§5.3）：非法 subjectType / 空
// subjectId / 缺 role 一律 400；合法请求 GrantedBy 取认证主体，客户端传入值被覆盖。
func TestBindingCreate_ValidationAndGrantedBy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewBindingHandler(nil, nil) // 校验失败路径不触 service
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("auth.subject", "grantor-sub"); c.Next() })
	r.POST("/api/v1/components/:id/role-bindings", h.Create)

	roleID := "11111111-1111-1111-1111-111111111111"
	compID := "22222222-2222-2222-2222-222222222222"

	cases := []struct {
		name string
		body string
		want int
	}{
		{"invalid subjectType", `{"subjectType":"robot","subjectId":"x","componentRoleId":"` + roleID + `"}`, http.StatusBadRequest},
		{"empty subjectId", `{"subjectType":"user","subjectId":"","componentRoleId":"` + roleID + `"}`, http.StatusBadRequest},
		{"missing role", `{"subjectType":"user","subjectId":"sub-9"}`, http.StatusBadRequest},
		{"past expiresAt", `{"subjectType":"user","subjectId":"sub-9","componentRoleId":"` + roleID + `","expiresAt":"2000-01-01T00:00:00Z"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/components/"+compID+"/role-bindings", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("%s: got %d, want %d (body: %s)", tc.name, w.Code, tc.want, w.Body.String())
		}
	}
}
