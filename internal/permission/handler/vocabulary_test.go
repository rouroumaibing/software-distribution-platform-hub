package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

func TestActionVocabulary_ListsEveryKnownAction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	NewActionVocabularyHandler().RegisterRoutes(r.Group("/api/v1"))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/permissions/actions", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}

	var env struct {
		Data []ActionVocabularyItem `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	known := models.KnownActions()
	scopes := models.KnownActionScopes()
	if len(env.Data) != len(known) {
		t.Fatalf("want %d actions, got %d", len(known), len(env.Data))
	}
	seen := map[string]bool{}
	for _, it := range env.Data {
		if _, ok := known[it.Action]; !ok {
			t.Fatalf("vocabulary returned an unknown action %q", it.Action)
		}
		seen[it.Action] = true
		if !it.Wildcard {
			t.Fatalf("%s: scope %q should accept wildcard", it.Action, it.Scope)
		}
		if _, ok := scopes[it.Scope]; !ok {
			t.Fatalf("%s: scope %q not in KnownActionScopes", it.Action, it.Scope)
		}
	}
	for i := 1; i < len(env.Data); i++ {
		if env.Data[i-1].Action > env.Data[i].Action {
			t.Fatalf("not sorted: %q before %q", env.Data[i-1].Action, env.Data[i].Action)
		}
	}
	// console#6: the role form suggested `platform:role:*`, which the validator
	// rejects. The vocabulary must not pretend that action exists.
	if seen["platform:role:create"] {
		t.Fatalf("platform:role:create must not be in the vocabulary (it is not an enforced action)")
	}
}
