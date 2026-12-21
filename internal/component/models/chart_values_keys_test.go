package models

import (
	"reflect"
	"testing"
)

// chartDefaults 是跨用例共享的 chart 默认值：嵌套 map、list、标量各一，
// 覆盖 leafPaths 会遇到的三种节点形态。
func chartDefaults() ValuesDoc {
	return ValuesDoc{
		"image":     map[string]any{"repository": "hub", "tag": "1.0"},
		"replicas":  float64(2),
		"resources": map[string]any{"limits": map[string]any{"cpu": "1", "memory": "1Gi"}},
		"hosts":     []any{"a.example.com"},
	}
}

func TestUnknownKeys_AcceptsExactLeafAndListAndSubtreeRemoval(t *testing.T) {
	overrides := ValuesDoc{
		"image":     map[string]any{"tag": "2.0"},
		"replicas":  float64(4),
		"hosts":     []any{"b.example.com"},
		"resources": nil, // 删除整棵子树：MergeValues 允许，这里必须放行
	}
	if got := UnknownKeys(chartDefaults(), overrides); len(got) != 0 {
		t.Errorf("known leaf / list / subtree-removal must all pass, got unknown=%v", got)
	}
}

func TestUnknownKeys_RejectsPathBelowLeafAndForeignKey(t *testing.T) {
	overrides := ValuesDoc{
		"image":     map[string]any{"tag": map[string]any{"value": "2.0"}},  // 叶子下面再嵌套：chart 未声明
		"replicaZ":  float64(1),                                             // 拼错键
		"resources": map[string]any{"requests": map[string]any{"cpu": "1"}}, // chart 没有的兄弟节点
	}
	got := UnknownKeys(chartDefaults(), overrides)
	want := []string{"image.tag.value", "replicaZ", "resources.requests.cpu"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("UnknownKeys = %v, want %v", got, want)
	}
}

func TestUnknownKeys_SortedAndEmptyOnNoOverrides(t *testing.T) {
	if got := UnknownKeys(chartDefaults(), nil); len(got) != 0 {
		t.Errorf("no overrides must yield no unknown keys, got %v", got)
	}
	overrides := ValuesDoc{"zzz": "1", "aaa": "2", "mmm": "3"}
	got := UnknownKeys(chartDefaults(), overrides)
	want := []string{"aaa", "mmm", "zzz"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("output must be sorted for a stable error message: got %v want %v", got, want)
	}
}

func TestUnknownKeys_NilChartMarksEverythingUnknown(t *testing.T) {
	// 空 chart 没有任何可声明的叶子，纯函数层面一切都 unknown。「组件从未
	// 构建过 → 跳过校验」是服务层 Save 的职责（len(chartValues) > 0 守卫），
	// 不能让纯函数自己隐式放行——否则 StaleKeys 在无 chart 时会静默全绿。
	got := UnknownKeys(nil, ValuesDoc{"anything": map[string]any{"x": "1"}})
	want := []string{"anything.x"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("empty chart must mark every key unknown, got %v want %v", got, want)
	}
}

func TestNewKeys_MarksKeysGainedSinceBase(t *testing.T) {
	base := chartDefaults()
	current := chartDefaults()
	current["resources"].(map[string]any)["requests"] = map[string]any{"cpu": "500m"}
	current["newTopLevel"] = "x"

	got := NewKeys(base, current)
	want := []string{"newTopLevel", "resources.requests.cpu"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("NewKeys = %v, want %v", got, want)
	}
}

func TestNewKeys_IdenticalAndEmpty(t *testing.T) {
	if got := NewKeys(chartDefaults(), chartDefaults()); len(got) != 0 {
		t.Errorf("identical docs must yield no new keys, got %v", got)
	}
	if got := NewKeys(nil, nil); len(got) != 0 {
		t.Errorf("nil docs must yield no new keys, got %v", got)
	}
	// base 为空、current 非空 = 首次构建后所有键都是「新增」。
	if got := NewKeys(nil, chartDefaults()); len(got) == 0 {
		t.Errorf("first build after empty base must mark every leaf as new")
	}
}

func TestStaleKeys_IsUnknownKeys(t *testing.T) {
	overrides := ValuesDoc{"removedKey": "1", "image": map[string]any{"tag": "2"}}
	if got, want := StaleKeys(chartDefaults(), overrides), UnknownKeys(chartDefaults(), overrides); !reflect.DeepEqual(got, want) {
		t.Errorf("StaleKeys must alias UnknownKeys: got %v want %v", got, want)
	}
}
