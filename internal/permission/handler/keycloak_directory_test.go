package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/keycloak"
)

// stubDirectory is a minimal in-memory KeycloakDirectory for handler tests.
type stubDirectory struct {
	users    []keycloak.User
	groups   map[string]keycloak.Group
	members  map[string][]keycloak.User
	createID string
}

func newStubDirectory() *stubDirectory {
	return &stubDirectory{
		groups:  map[string]keycloak.Group{},
		members: map[string][]keycloak.User{},
	}
}

func (s *stubDirectory) ListUsers(_ context.Context, _ string, _, _ int) ([]keycloak.User, error) {
	return s.users, nil
}

func (s *stubDirectory) CreateUser(_ context.Context, in keycloak.NewUser) (string, error) {
	s.createID = "u-1"
	return s.createID, nil
}

func (s *stubDirectory) UpdateUser(_ context.Context, _ string, _ keycloak.UserPatch) error {
	return nil
}

func (s *stubDirectory) ResetPassword(_ context.Context, id, _ string, _ bool) error {
	if id == "missing" {
		return keycloak.ErrNotFound
	}
	return nil
}

func (s *stubDirectory) ListGroups(_ context.Context, _ string) ([]keycloak.Group, error) {
	out := []keycloak.Group{}
	for _, g := range s.groups {
		out = append(out, g)
	}
	return out, nil
}

func (s *stubDirectory) CreateGroup(_ context.Context, name string) (string, error) {
	if name == "dup" {
		return "", keycloak.ErrConflict
	}
	s.groups["g-1"] = keycloak.Group{ID: "g-1", Name: name, Path: "/" + name}
	return "g-1", nil
}

func (s *stubDirectory) GetGroup(_ context.Context, id string) (keycloak.Group, error) {
	g, ok := s.groups[id]
	if !ok {
		return keycloak.Group{}, keycloak.ErrNotFound
	}
	return g, nil
}

func (s *stubDirectory) ListGroupMembers(_ context.Context, groupID string, _, _ int) ([]keycloak.User, error) {
	if _, ok := s.groups[groupID]; !ok {
		return nil, keycloak.ErrNotFound
	}
	return s.members[groupID], nil
}

func (s *stubDirectory) AddGroupMember(_ context.Context, groupID, userID string) error {
	g, ok := s.groups[groupID]
	if !ok {
		return keycloak.ErrNotFound
	}
	if strings.HasPrefix(g.Path, "/org:") {
		return errors.New("stub: guard must run before the client call")
	}
	s.members[groupID] = append(s.members[groupID], keycloak.User{ID: userID})
	return nil
}

func (s *stubDirectory) RemoveGroupMember(_ context.Context, groupID, userID string) error {
	if _, ok := s.groups[groupID]; !ok {
		return keycloak.ErrNotFound
	}
	return nil
}

func (s *stubDirectory) CreateSubGroup(_ context.Context, parentPath, name string) (string, error) {
	id := "g-sub-" + name
	s.groups[id] = keycloak.Group{ID: id, Name: name, Path: parentPath + "/" + name}
	return id, nil
}

func (s *stubDirectory) DeleteGroup(_ context.Context, id string) error {
	if _, ok := s.groups[id]; !ok {
		return keycloak.ErrNotFound
	}
	delete(s.groups, id)
	return nil
}

func (s *stubDirectory) DeleteUser(_ context.Context, id string) error {
	if id == "missing" {
		return keycloak.ErrNotFound
	}
	return nil
}

func directoryRouter(t *testing.T) (*gin.Engine, *stubDirectory) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	stub := newStubDirectory()
	r := gin.New()
	NewKeycloakDirectoryHandler(stub).RegisterRoutes(r.Group("/api/v1"))
	return r, stub
}

// 端点契约钉死（同 platform_routes_test.go 的理由：文档与 console 引用路径，
// 拼错一个字符编译不报错，只会静默 404）。
func TestKeycloakDirectoryRoutesAreRegistered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	NewKeycloakDirectoryHandler(nil).RegisterRoutes(r.Group("/api/v1"))

	got := map[string]bool{}
	for _, ri := range r.Routes() {
		got[ri.Method+" "+ri.Path] = true
	}
	want := []string{
		"GET /api/v1/keycloak/users",
		"POST /api/v1/keycloak/users",
		"PUT /api/v1/keycloak/users/:id",
		"PUT /api/v1/keycloak/users/:id/password",
		"DELETE /api/v1/keycloak/users/:id",
		"GET /api/v1/keycloak/groups",
		"POST /api/v1/keycloak/groups",
		"GET /api/v1/keycloak/groups/:id",
		"DELETE /api/v1/keycloak/groups/:id",
		"GET /api/v1/keycloak/groups/:id/members",
		"PUT /api/v1/keycloak/groups/:id/members/:userId",
		"DELETE /api/v1/keycloak/groups/:id/members/:userId",
		// Org-scoped user/group management (ACCESS-CONTROL §4/§5):
		// mounted on the same platform group → /api/v1/users, /api/v1/organizations/...
		"POST /api/v1/users",
		"DELETE /api/v1/users/:id",
		"POST /api/v1/organizations/:org/groups",
		"POST /api/v1/organizations/:org/groups/:group/users/:userId",
		"DELETE /api/v1/organizations/:org/groups/:group/users/:userId",
		"DELETE /api/v1/organizations/:org/groups/:group",
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("缺少目录代理路由 %s", w)
		}
	}
}

func TestCreateUser_ReturnsTemporaryPasswordOnce(t *testing.T) {
	r, _ := directoryRouter(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/keycloak/users",
		strings.NewReader(`{"username":"alice","email":"a@x.dev"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data createUserResp `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Data.TemporaryPassword == "" {
		t.Fatalf("expected temporaryPassword in the create response")
	}
	if !PasswordClassSatisfied(resp.Data.TemporaryPassword) {
		t.Fatalf("temporary password %q lacks required classes", resp.Data.TemporaryPassword)
	}
	if len(resp.Data.RequiredActions) != 1 || resp.Data.RequiredActions[0] != "UPDATE_PASSWORD" {
		t.Fatalf("expected UPDATE_PASSWORD required action, got %v", resp.Data.RequiredActions)
	}
}

func TestCreateUser_RejectsShortExplicitPassword(t *testing.T) {
	r, _ := directoryRouter(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/keycloak/users",
		strings.NewReader(`{"username":"alice","initialPassword":"short"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for short password, got %d", w.Code)
	}
}

func TestCreateUser_RejectsEmptyUsername(t *testing.T) {
	r, _ := directoryRouter(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/keycloak/users", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty username, got %d", w.Code)
	}
}

func TestResetPassword_MapsNotFound(t *testing.T) {
	r, _ := directoryRouter(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/keycloak/users/missing/password", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestCreateGroup_ConflictAndOrgGuards(t *testing.T) {
	r, _ := directoryRouter(t)

	// 409 from the client sentinel
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/keycloak/groups", strings.NewReader(`{"name":"dup"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate group, got %d", w.Code)
	}

	// org: 前缀名拒绝 —— 组是 orgsvc 专属资源
	for _, name := range []string{"org", "org:team-a"} {
		w = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/api/v1/keycloak/groups",
			strings.NewReader(`{"name":"`+name+`"}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for group name %q, got %d", name, w.Code)
		}
	}

	// 嵌套路径拒绝
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/keycloak/groups",
		strings.NewReader(`{"name":"parent/child"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for nested group name, got %d", w.Code)
	}
}

// /org: 组对目录代理只读 —— 管理面侧（hub）强制，不依赖 UI 自觉。
func TestOrgCarrierGroupMembershipIsForbidden(t *testing.T) {
	r, stub := directoryRouter(t)
	stub.groups["g-org"] = keycloak.Group{ID: "g-org", Name: "org:team-a", Path: "/org:team-a"}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/keycloak/groups/g-org/members/u-9", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 adding member to org group, got %d", w.Code)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/keycloak/groups/g-org/members/u-9", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 removing member from org group, got %d", w.Code)
	}

	// 只读侧放行：GET 成员允许（选择器要展示组员）
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/keycloak/groups/g-org/members", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 listing org group members, got %d", w.Code)
	}
}

// 默认 admin 组（/admin）是 bootstrap 身份锚点：移出/加入成员与删组一样被 403
// 挡在 KC 调用之前。只读列表仍放行，供成员弹窗展示。
func TestDefaultAdminGroup_MembershipIsImmutable(t *testing.T) {
	r, stub := directoryRouter(t)
	stub.groups["g-admin"] = keycloak.Group{ID: "g-admin", Name: "admin", Path: "/admin"}
	stub.members["g-admin"] = []keycloak.User{{ID: "u-admin", Username: "admin"}}

	for _, method := range []string{http.MethodDelete, http.MethodPut} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/v1/keycloak/groups/g-admin/members/u-admin", nil)
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s member of /admin: expected 403, got %d", method, w.Code)
		}
		var env common.Envelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("%s member of /admin: decode body: %v", method, err)
		}
		if env.ErrorCode != "ERR.10403038" {
			t.Fatalf("%s member of /admin: errorCode = %q, want ERR.10403038", method, env.ErrorCode)
		}
	}
	if len(stub.members["g-admin"]) != 1 {
		t.Fatalf("member must stay in /admin after blocked mutations")
	}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/keycloak/groups/g-admin/members", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 listing /admin members, got %d", w.Code)
	}
}

// 删除用户：/keycloak/users/:id 与 /users/:id 共用 DeleteOrgUser，二者行为一致。
// 无级联依赖时（directoryRouter 不注入 repo）删除仍 204 —— cascade 是 best-effort。
func TestDeleteUser_NoCascadeStillSucceeds(t *testing.T) {
	for _, path := range []string{
		"/api/v1/keycloak/users/u-1",
		"/api/v1/users/u-1",
	} {
		r, _ := directoryRouter(t)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, path, nil))
		if w.Code != http.StatusNoContent {
			t.Errorf("%s: expected 204, got %d: %s", path, w.Code, w.Body.String())
		}
	}
}

func TestDeleteUser_MapsNotFound(t *testing.T) {
	r, _ := directoryRouter(t)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/keycloak/users/missing", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

// 删除组：成功 204、不存在的组 404、/org: 载体组 403（且 KC 删除不得发生）。
func TestDeleteGroup_SuccessAndGuards(t *testing.T) {
	r, stub := directoryRouter(t)
	stub.groups["g-del"] = keycloak.Group{ID: "g-del", Name: "team-a", Path: "/team-a"}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/keycloak/groups/g-del", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", w.Code, w.Body.String())
	}
	if _, ok := stub.groups["g-del"]; ok {
		t.Fatalf("group should be removed from the directory stub")
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/keycloak/groups/missing", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing group, got %d", w.Code)
	}

	stub.groups["g-org"] = keycloak.Group{ID: "g-org", Name: "org:team-a", Path: "/org:team-a"}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/keycloak/groups/g-org", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for org carrier group, got %d", w.Code)
	}
	if _, ok := stub.groups["g-org"]; !ok {
		t.Fatalf("org carrier group must not be deleted")
	}

	// 默认 admin 组（/admin）不可删：删掉会让 bootstrap 身份失去主组。
	stub.groups["g-admin"] = keycloak.Group{ID: "g-admin", Name: "admin", Path: "/admin"}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/keycloak/groups/g-admin", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for default admin group, got %d: %s", w.Code, w.Body.String())
	}
	if _, ok := stub.groups["g-admin"]; !ok {
		t.Fatalf("default admin group must not be deleted")
	}
}

func TestUpdateUser_NoEmptyPatch(t *testing.T) {
	r, _ := directoryRouter(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/keycloak/users/u-1", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty patch, got %d", w.Code)
	}
}

func TestGenerateTemporaryPassword_IsRandomEnough(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		pw := GenerateTemporaryPassword()
		if len(pw) != 16 {
			t.Fatalf("expected 16-char password, got %d", len(pw))
		}
		if !PasswordClassSatisfied(pw) {
			t.Fatalf("password %q lacks required classes", pw)
		}
		if seen[pw] {
			t.Fatalf("password repeated across draws: %q", pw)
		}
		seen[pw] = true
	}
}

// 防呆：未知错误走 failPermission 的既有契约 —— 500 + 信封（error 文本，
// 无 ErrorCode；只有服务层构造的 *APIError 才带稳定码）。
func TestFailDirectory_UnknownErrorIsInternal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	failDirectory(c, errors.New("boom"))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for unknown error, got %d", w.Code)
	}
	var env common.Envelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("body is not an API envelope: %v", err)
	}
	if env.Error == "" {
		t.Fatalf("expected error text in envelope")
	}
}

// ------------------------------------------------------------ 级联清理单测（抽接口正解）
// WithCascade 的三个 repo 此前是具体类型，无 sqlite 先例无法注入 fake；
// 抽窄接口后 fake 可直接注入，级联行为成为真单测断言（PLANS #37 正解）。

// fakeBindingRepo records both cascade calls; concrete *repository types
// satisfy the same narrow interface in production.
type fakeBindingRepo struct {
	calls     [][2]string
	kcIDCalls []string
}

func (f *fakeBindingRepo) DeleteBySubject(subjectType, subjectID string) (int64, error) {
	f.calls = append(f.calls, [2]string{subjectType, subjectID})
	return 1, nil
}

func (f *fakeBindingRepo) DeleteBindingsByGroupKCID(_ context.Context, kcGroupID string) (int64, error) {
	f.kcIDCalls = append(f.kcIDCalls, kcGroupID)
	return 1, nil
}

type fakeSessionRepo struct {
	calls []string
}

func (f *fakeSessionRepo) DeleteBySubject(_ context.Context, subjectID string) error {
	f.calls = append(f.calls, subjectID)
	return nil
}

// 用户删除级联：DELETE /keycloak/users/:id 先清平台绑定 + 组件绑定 + 活动会话
// （subjectType=user, subjectId=KC id），再调 KC 删除；KC 404 时级联**已经发生**
// （先清后删的顺序契约，坑2：孤儿授权先于主体删除被清）。
func TestDeleteOrgUser_CascadesBindingsAndSessions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := newStubDirectory()
	platform := &fakeBindingRepo{}
	component := &fakeBindingRepo{}
	sessions := &fakeSessionRepo{}
	// WithCascade 收具体 repo 类型指针（生产调用方不变）；fake 经接口字段
	// 直接注入 —— 这正是抽接口正解的验收点。
	h := NewKeycloakDirectoryHandler(stub)
	h.platformBindingRepo = platform
	h.componentBindingRepo = component
	h.sessionRepo = sessions
	r := gin.New()
	h.RegisterRoutes(r.Group("/api/v1"))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/keycloak/users/u-9", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", w.Code, w.Body.String())
	}
	if len(platform.calls) != 1 || platform.calls[0] != [2]string{"user", "u-9"} {
		t.Fatalf("platform binding cascade missing/wrong: %v", platform.calls)
	}
	if len(component.calls) != 1 || component.calls[0] != [2]string{"user", "u-9"} {
		t.Fatalf("component binding cascade missing/wrong: %v", component.calls)
	}
	if len(sessions.calls) != 1 || sessions.calls[0] != "u-9" {
		t.Fatalf("session cascade missing/wrong: %v", sessions.calls)
	}
}

// 组删除级联：绑定按 KC 组 id 清（绑定表 id 键，路径不是绑定键——同名重建
// 的新组拿的是新 id，旧行按路径清既多余又会误伤新组）；org_members 按路径
// 键（seeded /admin 成员与 org 载体路径），所以路径这一遍只为它而跑。
func TestDeleteGroup_CascadesBindingsByKCIDOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := newStubDirectory()
	stub.groups["g-path"] = keycloak.Group{ID: "g-path", Name: "team-x", Path: "/team-x"}
	platform := &fakeBindingRepo{}
	component := &fakeBindingRepo{}
	sessions := &fakeSessionRepo{}
	h := NewKeycloakDirectoryHandler(stub)
	h.platformBindingRepo = platform
	h.componentBindingRepo = component
	h.sessionRepo = sessions
	r := gin.New()
	h.RegisterRoutes(r.Group("/api/v1"))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/keycloak/groups/g-path", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", w.Code, w.Body.String())
	}
	// 绑定表：只按 id 清，且只清一次。
	if len(platform.kcIDCalls) != 1 || platform.kcIDCalls[0] != "g-path" {
		t.Fatalf("platform bindings must be cleared exactly once by KC id: %v", platform.kcIDCalls)
	}
	if len(component.kcIDCalls) != 1 || component.kcIDCalls[0] != "g-path" {
		t.Fatalf("component bindings must be cleared exactly once by KC id: %v", component.kcIDCalls)
	}
	if len(platform.calls) != 0 || len(component.calls) != 0 {
		t.Fatalf("group cascade must not clear bindings by path: platform=%v component=%v", platform.calls, component.calls)
	}
	// 会话只在 id 遍尝试一次（组路径不是任何 session 的 subject）。
	if len(sessions.calls) != 1 || sessions.calls[0] != "g-path" {
		t.Fatalf("session cascade must run once, keyed on the group id: %v", sessions.calls)
	}
}

// CreateOrgUser 的 org 参数是信任边界：保留组（/admin、org:* 载体）与不存在
// 的 org 组一律挡在 KC 写入之前，否则 ?org=admin 会把新用户直接放进
// bootstrap 管理组。
func TestCreateOrgUser_RejectsReservedAndUnknownOrg(t *testing.T) {
	r, stub := directoryRouter(t)
	stub.groups["g-org"] = keycloak.Group{ID: "g-org", Name: "acme", Path: "/acme"}
	stub.groups["g-admin"] = keycloak.Group{ID: "g-admin", Name: "admin", Path: "/admin"}

	cases := []struct {
		org  string
		want int
	}{
		{"admin", http.StatusForbidden},      // bootstrap 管理组
		{"org:acme", http.StatusForbidden},   // 载体组命名空间
		{"a%2Fb", http.StatusBadRequest},     // 路径分隔符 → 嵌套组
		{"no-such-org", http.StatusNotFound}, // 目录中无对应顶层组
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/users?org="+tc.org,
			strings.NewReader(`{"username":"alice"}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("org=%q: expected %d, got %d: %s", tc.org, tc.want, w.Code, w.Body.String())
		}
	}
}

func TestCreateOrgUser_AcceptsProvisionedOrg(t *testing.T) {
	r, stub := directoryRouter(t)
	stub.groups["g-org"] = keycloak.Group{ID: "g-org", Name: "acme", Path: "/acme"}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/users?org=acme",
		strings.NewReader(`{"username":"alice","initialPassword":"longenough123"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
}
