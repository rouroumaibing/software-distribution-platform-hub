package keycloak

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDirectory is a self-contained in-memory Keycloak Admin API for the
// directory proxy tests: users (create/update/reset-password), groups
// (create/get/members). Independent of fakeKeycloak so the provisioning tests
// keep their exact semantics.
type fakeDirectory struct {
	mu           sync.Mutex
	users        map[string]map[string]any // id -> representation
	groups       map[string]Group          // id -> group
	members      map[string]map[string]bool
	seq          int
	conflictUser bool // POST /users returns 409
	// strictReplace 让 PUT /users/{id} 按真实 Keycloak 的语义工作：**整体替换**，
	// 请求体里没出现的顶层字段会被清空。默认 false（merge）以保持既有用例行为不变；
	// UpdateUserProfile 的测试必须把它打开——否则 attributes 被清空这个缺陷永远测不出来。
	strictReplace bool
}

func newFakeDirectory() *fakeDirectory {
	return &fakeDirectory{
		users:   map[string]map[string]any{},
		groups:  map[string]Group{},
		members: map[string]map[string]bool{},
	}
}

func (f *fakeDirectory) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/protocol/openid-connect/token"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(tokenResp{AccessToken: "test-token", ExpiresIn: 300})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/users/u-"):
			// 单个用户读取（GET /users/{id}）：UpdateUserProfile 的 read-merge-write 依赖它。
			f.mu.Lock()
			defer f.mu.Unlock()
			id := strings.TrimPrefix(r.URL.Path, "/admin/realms/sdp/users/")
			rep, ok := f.users[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(rep)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/users"):
			f.mu.Lock()
			defer f.mu.Unlock()
			out := []User{}
			search := r.URL.Query().Get("search")
			for _, rep := range f.users {
				u := User{Username: rep["username"].(string), Enabled: rep["enabled"].(bool)}
				out = append(out, u)
			}
			if search != "" {
				filtered := out[:0]
				for _, u := range out {
					if strings.Contains(u.Username, search) {
						filtered = append(filtered, u)
					}
				}
				out = filtered
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/users"):
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.conflictUser {
				w.WriteHeader(http.StatusConflict)
				return
			}
			var rep map[string]any
			_ = json.NewDecoder(r.Body).Decode(&rep)
			f.seq++
			id := "u-" + itoa(f.seq)
			rep["id"] = id
			f.users[id] = rep
			w.Header().Set("Location", "/admin/realms/sdp/users/"+id)
			w.WriteHeader(http.StatusCreated)
		case strings.Contains(r.URL.Path, "/reset-password"):
			f.mu.Lock()
			defer f.mu.Unlock()
			parts := strings.Split(r.URL.Path, "/")
			if _, ok := f.users[parts[len(parts)-2]]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/users/") && strings.Contains(r.URL.Path, "/groups/"):
			f.handleUserGroups(w, r)
		case strings.HasPrefix(strings.TrimPrefix(r.URL.Path, "/admin/realms/sdp/users/"), "u-"):
			f.mu.Lock()
			defer f.mu.Unlock()
			id := strings.TrimPrefix(r.URL.Path, "/admin/realms/sdp/users/")
			if _, ok := f.users[id]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var rep map[string]any
			_ = json.NewDecoder(r.Body).Decode(&rep)
			if f.strictReplace {
				// 真实 Keycloak：PUT 是整体替换。保留 id（KC 自管，不在 body 里）。
				rep["id"] = f.users[id]["id"]
				f.users[id] = rep
			} else {
				for k, v := range rep {
					f.users[id][k] = v
				}
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/groups"):
			f.mu.Lock()
			defer f.mu.Unlock()
			out := []Group{}
			for _, g := range f.groups {
				out = append(out, g)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/groups"):
			f.mu.Lock()
			defer f.mu.Unlock()
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, g := range f.groups {
				if g.Path == body["path"] {
					w.WriteHeader(http.StatusConflict)
					return
				}
			}
			f.seq++
			id := "g-" + itoa(f.seq)
			f.groups[id] = Group{ID: id, Name: body["name"], Path: body["path"]}
			w.Header().Set("Location", "/admin/realms/sdp/groups/"+id)
			w.WriteHeader(http.StatusCreated)
		case strings.Contains(r.URL.Path, "/groups/g-") && strings.Contains(r.URL.Path, "/members"):
			f.handleMembers(w, r)
		case strings.HasPrefix(strings.TrimPrefix(r.URL.Path, "/admin/realms/sdp/groups/"), "g-"):
			f.mu.Lock()
			defer f.mu.Unlock()
			id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/realms/sdp/groups/"), "/")
			g, ok := f.groups[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(g)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func (f *fakeDirectory) handleMembers(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rest := strings.TrimPrefix(r.URL.Path, "/admin/realms/sdp/groups/")
	parts := strings.Split(strings.Trim(rest, "/"), "/") // [gid, "members", uid?]
	gid := parts[0]
	if _, ok := f.groups[gid]; !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if len(parts) < 3 {
		out := []User{}
		for uid := range f.members[gid] {
			if rep, ok := f.users[uid]; ok {
				out = append(out, User{ID: uid, Username: rep["username"].(string)})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	uid := parts[2]
	switch r.Method {
	case http.MethodPut:
		if _, ok := f.users[uid]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if f.members[gid] == nil {
			f.members[gid] = map[string]bool{}
		}
		f.members[gid][uid] = true
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		if !f.members[gid][uid] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(f.members[gid], uid)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fakeDirectory) handleUserGroups(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rest := strings.TrimPrefix(r.URL.Path, "/admin/realms/sdp/users/")
	parts := strings.Split(strings.Trim(rest, "/"), "/") // [uid, "groups", gid?]
	uid := parts[0]
	if _, ok := f.users[uid]; !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if len(parts) < 3 {
		out := []Group{}
		for gid, members := range f.members {
			if members[uid] {
				out = append(out, f.groups[gid])
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	gid := parts[2]
	if _, ok := f.groups[gid]; !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if f.members[gid] == nil {
			f.members[gid] = map[string]bool{}
		}
		f.members[gid][uid] = true
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		if !f.members[gid][uid] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(f.members[gid], uid)
		w.WriteHeader(http.StatusNoContent)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func newDirectoryClient(f *fakeDirectory) (*Client, *httptest.Server) {
	srv := httptest.NewServer(f.handler())
	c := &Client{
		AdminBaseURL: srv.URL + "/admin/realms/sdp",
		TokenURL:     srv.URL + "/realms/sdp/protocol/openid-connect/token",
		ClientID:     "sdp-backend",
		ClientSecret: "secret",
		HTTP:         &http.Client{Timeout: 5 * time.Second},
	}
	return c, srv
}

func TestCreateUser_ReturnsIDFromLocation(t *testing.T) {
	f := newFakeDirectory()
	c, srv := newDirectoryClient(f)
	defer srv.Close()

	id, err := c.CreateUser(context.Background(), NewUser{Username: "alice", Enabled: true, RequiredActions: []string{"UPDATE_PASSWORD"}})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if id == "" {
		t.Fatalf("expected non-empty user id")
	}
	if _, ok := f.users[id]; !ok {
		t.Fatalf("user %s not recorded in fake", id)
	}
	if f.users[id]["email"] != "alice@placeholder.invalid" ||
		f.users[id]["firstName"] != "alice" || f.users[id]["lastName"] != "alice" {
		t.Fatalf("expected sparse-profile fallback, got %+v", f.users[id])
	}
}

func TestCreateUser_Conflict(t *testing.T) {
	f := newFakeDirectory()
	f.conflictUser = true
	c, srv := newDirectoryClient(f)
	defer srv.Close()

	if _, err := c.CreateUser(context.Background(), NewUser{Username: "bob"}); err != ErrConflict {
		t.Fatalf("expected ErrConflict, got %v", err)
	}
}

func TestCreateUser_EmptyUsername(t *testing.T) {
	c, srv := newDirectoryClient(newFakeDirectory())
	defer srv.Close()
	if _, err := c.CreateUser(context.Background(), NewUser{}); err == nil {
		t.Fatalf("expected error for empty username")
	}
}

func TestListUsers_Search(t *testing.T) {
	f := newFakeDirectory()
	c, srv := newDirectoryClient(f)
	defer srv.Close()
	if _, err := c.CreateUser(context.Background(), NewUser{Username: "alice"}); err != nil {
		t.Fatalf("seed alice: %v", err)
	}
	if _, err := c.CreateUser(context.Background(), NewUser{Username: "carol"}); err != nil {
		t.Fatalf("seed carol: %v", err)
	}

	users, err := c.ListUsers(context.Background(), "ali", 0, 0)
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	if len(users) != 1 || users[0].Username != "alice" {
		t.Fatalf("expected only alice, got %+v", users)
	}
	all, err := c.ListUsers(context.Background(), "", 0, 0)
	if err != nil {
		t.Fatalf("ListUsers all: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("expected 2 users, got %d", len(all))
	}
}

func TestUpdateUser_AndResetPassword(t *testing.T) {
	f := newFakeDirectory()
	c, srv := newDirectoryClient(f)
	defer srv.Close()
	id, _ := c.CreateUser(context.Background(), NewUser{Username: "dave", Enabled: true})

	enabled := false
	if err := c.UpdateUser(context.Background(), id, UserPatch{Enabled: &enabled}); err != nil {
		t.Fatalf("UpdateUser: %v", err)
	}
	if f.users[id]["enabled"].(bool) {
		t.Fatalf("expected enabled=false after patch")
	}

	if err := c.ResetPassword(context.Background(), id, "temp-pass-1", true); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	// 404 mapping
	if err := c.ResetPassword(context.Background(), "u-999", "x", true); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound for reset on missing user, got %v", err)
	}
	if err := c.UpdateUser(context.Background(), "u-999", UserPatch{Enabled: &enabled}); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound for update on missing user, got %v", err)
	}
}

// TestUpdateUserProfile_PreservesAttributesUnderStrictReplace 是 /me/profile 的
// 核心安全断言。真实 Keycloak 的 PUT /users/{id} 是整体替换：朴素 UpdateUser({Email})
// 会把不在 body 里的 attributes 清掉，而 attributes 正是 org_admin（L2）的载体——
// 用户改一次邮箱就会丢组织管理员权限。
//
// 测试在 strictReplace fake 上同时断言两件事：
//  1. UpdateUserProfile 保住 attributes（修复有效）；
//  2. 朴素 UpdateUser 在同一 fake 上会清空 attributes（校验器真能抓住缺陷，
//     不是假绿——如果 fake 退回 merge 语义，第 2 条立刻红）。
func TestUpdateUserProfile_PreservesAttributesUnderStrictReplace(t *testing.T) {
	f := newFakeDirectory()
	f.strictReplace = true
	c, srv := newDirectoryClient(f)
	defer srv.Close()

	id, err := c.CreateUser(context.Background(), NewUser{Username: "erin", Enabled: true})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	// 模拟 org provisioning 写入的 org_admin 载体属性。
	f.mu.Lock()
	f.users[id]["attributes"] = map[string]any{"org_admin": []any{"team-a"}}
	f.mu.Unlock()

	email := "erin@corp.com"
	first := "Erin"
	if err := c.UpdateUserProfile(context.Background(), id, UserPatch{Email: &email, FirstName: &first}); err != nil {
		t.Fatalf("UpdateUserProfile: %v", err)
	}
	f.mu.Lock()
	gotAttrs, hasAttrs := f.users[id]["attributes"].(map[string]any)
	gotEmail := f.users[id]["email"]
	gotFirst := f.users[id]["firstName"]
	enabled, okEnabled := f.users[id]["enabled"].(bool)
	f.mu.Unlock()
	if !hasAttrs {
		t.Fatalf("UpdateUserProfile wiped attributes (full-replacement PUT must round-trip them)")
	}
	if orgs, _ := gotAttrs["org_admin"].([]any); len(orgs) != 1 || orgs[0] != "team-a" {
		t.Fatalf("org_admin attribute lost: %+v", gotAttrs)
	}
	if gotEmail != email || gotFirst != first {
		t.Fatalf("profile fields not written: email=%v firstName=%v", gotEmail, gotFirst)
	}
	if !okEnabled || !enabled {
		t.Fatalf("UpdateUserProfile must round-trip enabled=true, got %v", f.users[id]["enabled"])
	}

	// 对照：同一 fake 上朴素 UpdateUser 必然清空 attributes —— 证明校验器有牙齿。
	id2, _ := c.CreateUser(context.Background(), NewUser{Username: "frank", Enabled: true})
	f.mu.Lock()
	f.users[id2]["attributes"] = map[string]any{"org_admin": []any{"team-b"}}
	f.mu.Unlock()
	newEmail := "frank@corp.com"
	if err := c.UpdateUser(context.Background(), id2, UserPatch{Email: &newEmail}); err != nil {
		t.Fatalf("UpdateUser (control): %v", err)
	}
	f.mu.Lock()
	_, stillThere := f.users[id2]["attributes"]
	f.mu.Unlock()
	if stillThere {
		t.Fatalf("control failed: plain UpdateUser unexpectedly preserved attributes — strictReplace fake is not modelling real Keycloak, the guard above is a false green")
	}

	// 404 映射
	if err := c.UpdateUserProfile(context.Background(), "u-999", UserPatch{Email: &email}); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound for profile update on missing user, got %v", err)
	}
}

func TestGroupLifecycle(t *testing.T) {
	f := newFakeDirectory()
	c, srv := newDirectoryClient(f)
	defer srv.Close()

	gid, err := c.CreateGroup(context.Background(), "release-managers")
	if err != nil || gid == "" {
		t.Fatalf("CreateGroup: id=%q err=%v", gid, err)
	}
	if _, err := c.CreateGroup(context.Background(), "release-managers"); err != ErrConflict {
		t.Fatalf("expected ErrConflict on duplicate group, got %v", err)
	}

	g, err := c.GetGroup(context.Background(), gid)
	if err != nil {
		t.Fatalf("GetGroup: %v", err)
	}
	if g.Path != "/release-managers" {
		t.Fatalf("unexpected path %q", g.Path)
	}
	if _, err := c.GetGroup(context.Background(), "g-999"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	uid, _ := c.CreateUser(context.Background(), NewUser{Username: "erin", Enabled: true})
	if err := c.AddGroupMember(context.Background(), gid, uid); err != nil {
		t.Fatalf("AddGroupMember: %v", err)
	}
	members, err := c.ListGroupMembers(context.Background(), gid, 0, 0)
	if err != nil {
		t.Fatalf("ListGroupMembers: %v", err)
	}
	if len(members) != 1 || members[0].ID != uid {
		t.Fatalf("expected erin as member, got %+v", members)
	}
	if err := c.AddGroupMember(context.Background(), gid, "u-999"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound adding missing user, got %v", err)
	}
	if err := c.RemoveGroupMember(context.Background(), gid, uid); err != nil {
		t.Fatalf("RemoveGroupMember: %v", err)
	}
	if err := c.RemoveGroupMember(context.Background(), gid, uid); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound removing absent member, got %v", err)
	}
}

func TestEnsureGroup_StillTreatsConflictAsSuccess(t *testing.T) {
	// Guard the refactor: doCreateGroup must keep EnsureGroup's 409-as-success
	// contract even though directory CreateGroup surfaces ErrConflict.
	f := newFakeDirectory()
	c, srv := newDirectoryClient(f)
	defer srv.Close()
	f.groups["g-x"] = Group{ID: "g-x", Name: "org:team-a", Path: "/org:team-a"}
	if err := c.EnsureGroup(context.Background(), "/org:team-a"); err != nil {
		t.Fatalf("EnsureGroup on existing group should succeed, got %v", err)
	}
}
