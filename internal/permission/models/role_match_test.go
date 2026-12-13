package models

import (
	"strings"
	"testing"
)

// MatchAction 的通配语义（词表见 docs plans/PERMISSION-ACTION-VOCABULARY）：
// 精确匹配、段级 `*`、整体 `*`；段数不齐一律拒绝——通配只在授权期解释，
// 绝不物化成具体行。
func TestMatchAction(t *testing.T) {
	cases := []struct {
		name    string
		granted string
		request string
		want    bool
	}{
		{"精确相等", "component:component:read", "component:component:read", true},
		{"动作段不同拒绝", "component:component:read", "component:component:update", false},
		{"服务段不同拒绝", "pipeline:pipeline:read", "component:component:read", false},
		{"动作段通配", "component:component:*", "component:component:delete", true},
		{"动作段通配不跨资源", "component:component:*", "component:config:read", false},
		{"资源段通配", "component:*:read", "component:config:read", true},
		{"服务段通配", "component:*:*", "component:artifact:download", true},
		{"整体通配", "*", "iam:user:manage", true},
		{"段数不齐拒绝", "component:*", "component:component:read", false},
		{"三段请求对两段授予", "component:component", "component:component:read", false},
		{"空授予拒绝", "", "component:component:read", false},
		{"通配不反向", "component:component:read", "component:component:*", false},
	}
	for _, c := range cases {
		if got := MatchAction(c.granted, c.request); got != c.want {
			t.Errorf("%s: MatchAction(%q, %q) = %v, want %v", c.name, c.granted, c.request, got, c.want)
		}
	}
}

// 词表里的常量值必须是合法三段式——格式约束属于词表本身，写进测试防手滑。
func TestActionConstantsAreWellFormed(t *testing.T) {
	consts := map[string]string{
		"ActionComponentRead":     ActionComponentRead,
		"ActionComponentUpdate":   ActionComponentUpdate,
		"ActionComponentDelete":   ActionComponentDelete,
		"ActionComponentCreate":   ActionComponentCreate,
		"ActionComponentManage":   ActionComponentManage,
		"ActionPipelineRead":      ActionPipelineRead,
		"ActionPipelineTrigger":   ActionPipelineTrigger,
		"ActionPipelineCreate":    ActionPipelineCreate,
		"ActionPipelineUpdate":    ActionPipelineUpdate,
		"ActionPipelineDelete":    ActionPipelineDelete,
		"ActionApprovalApprove":   ActionApprovalApprove,
		"ActionConfigRead":        ActionConfigRead,
		"ActionConfigUpdate":      ActionConfigUpdate,
		"ActionArtifactRead":      ActionArtifactRead,
		"ActionArtifactDownload":  ActionArtifactDownload,
		"ActionPageOverviewView":  ActionPageOverviewView,
		ActionPageServicetreeView: ActionPageServicetreeView,
		ActionPageSettingsView:    ActionPageSettingsView,
		ActionOrgManage:           ActionOrgManage,
		ActionUserManage:          ActionUserManage,
		ActionOpsManage:           ActionOpsManage,
		ActionEnvironmentCreate:   ActionEnvironmentCreate,
	}
	for name, v := range consts {
		if segs := strings.Split(v, ":"); len(segs) != 3 || segs[0] == "" || segs[1] == "" || segs[2] == "" {
			t.Errorf("%s = %q 不是合法三段式 service:resource:action", name, v)
		}
	}
}
