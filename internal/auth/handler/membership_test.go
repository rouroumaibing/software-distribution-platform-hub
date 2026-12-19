package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/keycloak"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/session"
)

// newKCStub stands up a Keycloak Admin API with only the surface
// resolveMembership touches: the client_credentials token endpoint, the
// user's direct groups, and the realm group index.
func newKCStub(t *testing.T, userGroups, index string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/protocol/openid-connect/token"):
			_, _ = w.Write([]byte(`{"access_token":"stub","expires_in":300}`))
		case strings.HasSuffix(r.URL.Path, "/users/sub-1/groups"):
			_, _ = w.Write([]byte(userGroups))
		case strings.HasSuffix(r.URL.Path, "/groups"):
			_, _ = w.Write([]byte(index))
		default:
			http.NotFound(w, r)
		}
	}))
}

func newHandlerFor(kc *keycloak.Client) *AuthHandler {
	return &AuthHandler{kc: kc}
}

// 成功路径：直接组被展开为继承视图（祖先路径 + KC 组 id），会话从此带上 id。
func TestResolveMembership_ExpandsToPathsAndIDs(t *testing.T) {
	srv := newKCStub(t,
		`[{"id":"g-admin","name":"admin","path":"/admin","subGroupCount":0}]`,
		`[{"id":"g-admin","name":"admin","path":"/admin","subGroupCount":0,"subGroups":[]}]`)
	defer srv.Close()

	h := newHandlerFor(&keycloak.Client{
		AdminBaseURL: srv.URL + "/admin/realms/sdp",
		TokenURL:     srv.URL + "/realms/sdp/protocol/openid-connect/token",
		ClientID:     "sdp-backend",
		ClientSecret: "x",
		HTTP:         srv.Client(),
	})

	paths, ids := h.resolveMembership(context.Background(), "sub-1", []string{"/admin"})
	if len(paths) != 1 || paths[0] != "/admin" {
		t.Fatalf("paths: want [/admin], got %v", paths)
	}
	if len(ids) != 1 || ids[0] != "g-admin" {
		t.Fatalf("ids: want [g-admin], got %v", ids)
	}
}

// 降级路径：目录不可达时不得阻断登录——回退为 token 路径、id 留空，
// 交给 per-request refresh 兜底（refresh.go 的 fail-open 契约）。
func TestResolveMembership_FallsBackToTokenPathsWhenDirectoryUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Token endpoint works; every directory call fails.
		if strings.HasSuffix(r.URL.Path, "/protocol/openid-connect/token") {
			_, _ = w.Write([]byte(`{"access_token":"stub","expires_in":300}`))
			return
		}
		http.Error(w, `{"error":"down"}`, http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	h := newHandlerFor(&keycloak.Client{
		AdminBaseURL: srv.URL + "/admin/realms/sdp",
		TokenURL:     srv.URL + "/realms/sdp/protocol/openid-connect/token",
		ClientID:     "sdp-backend",
		ClientSecret: "x",
		HTTP:         srv.Client(),
	})

	paths, ids := h.resolveMembership(context.Background(), "sub-1", []string{"/admin", "/team-a"})
	if len(ids) != 0 {
		t.Fatalf("ids must stay empty on directory failure, got %v", ids)
	}
	if len(paths) != 2 || paths[0] != "/admin" || paths[1] != "/team-a" {
		t.Fatalf("paths must fall back to the token view, got %v", paths)
	}
}

// 编码契约：MarshalStrings 的输出必须能被 session 的两个解码器读回。
// establishSession 写入与 RefreshIfNeeded 回填共用这一形状，任何一边漂移
// 都会让组成员静默读成空。
func TestMarshalStrings_RoundTripsThroughSessionDecoders(t *testing.T) {
	s := &session.Session{
		Groups:   session.MarshalStrings([]string{"/admin"}),
		GroupIDs: session.MarshalStrings([]string{"g-admin"}),
	}
	if got := s.GroupsList(); len(got) != 1 || got[0] != "/admin" {
		t.Fatalf("GroupsList round-trip failed: %v", got)
	}
	if got := s.GroupIDsList(); len(got) != 1 || got[0] != "g-admin" {
		t.Fatalf("GroupIDsList round-trip failed: %v", got)
	}
}
