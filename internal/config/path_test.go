package config

import "testing"

// SetPath 支持数组下标（models.0.quality 这类路径）。
//
// 校准质量分时要能定位到 models 列表里的具体某一项，
// 而 models 在 YAML 里是数组不是对象。
func TestSetPathWithArrayIndex(t *testing.T) {
	m := map[string]any{
		"models": []any{
			map[string]any{"id": "model-a", "quality": 0.9},
			map[string]any{"id": "model-b", "quality": 0.8},
		},
	}

	if err := SetPath(m, "models.0.quality", 0.93); err != nil {
		t.Fatalf("SetPath: %v", err)
	}
	if err := SetPath(m, "models.1.quality", 0.71); err != nil {
		t.Fatalf("SetPath: %v", err)
	}

	list := m["models"].([]any)
	if got := list[0].(map[string]any)["quality"]; got != 0.93 {
		t.Errorf("models[0].quality = %v，期望 0.93", got)
	}
	if got := list[1].(map[string]any)["quality"]; got != 0.71 {
		t.Errorf("models[1].quality = %v，期望 0.71", got)
	}
	// 数组长度不变，其他字段不受影响。
	if len(list) != 2 {
		t.Errorf("数组长度 = %d，期望 2", len(list))
	}
	if got := list[0].(map[string]any)["id"]; got != "model-a" {
		t.Errorf("models[0].id = %v，期望 model-a", got)
	}
}

// 把整个数组替换成对象会破坏配置结构，解析时直接报类型不匹配，
// 所以必须显式拒绝而不是静默写坏。
func TestSetPathRejectsReplacingWholeArray(t *testing.T) {
	m := map[string]any{
		"models": []any{map[string]any{"id": "model-a"}},
	}

	err := SetPath(m, "models", map[string]any{"0": map[string]any{"quality": 0.9}})
	if err == nil {
		t.Fatal("整体替换数组应当报错，但没有")
	}
	// 原数组必须保持不变。
	if _, ok := m["models"].([]any); !ok {
		t.Error("原数组被破坏")
	}
}

// 数组节点后必须跟下标，不能跟普通键。
func TestSetPathRejectsNonIndexAfterArray(t *testing.T) {
	m := map[string]any{
		"models": []any{map[string]any{"id": "model-a"}},
	}

	if err := SetPath(m, "models.quality", 0.9); err == nil {
		t.Error("数组后跟非下标段应当报错，但没有")
	}
}

// 下标越界要报错，而不是静默扩容。
func TestSetPathRejectsIndexOutOfRange(t *testing.T) {
	m := map[string]any{
		"models": []any{map[string]any{"id": "model-a"}},
	}

	if err := SetPath(m, "models.5.quality", 0.9); err == nil {
		t.Error("下标越界应当报错，但没有")
	}
	if err := SetPath(m, "models.-1.quality", 0.9); err == nil {
		t.Error("负数下标应当报错，但没有")
	}
}

// 嵌套数组（数组里再套数组）不是支持的路径形态，要报错而不是写坏。
func TestSetPathRejectsNestedArray(t *testing.T) {
	m := map[string]any{
		"outer": []any{[]any{map[string]any{"id": "x"}}},
	}
	if err := SetPath(m, "outer.0.0.id", "y"); err == nil {
		t.Error("嵌套数组应当报错，但没有")
	}
}

// 普通对象路径的行为不变。
func TestSetPathObject(t *testing.T) {
	m := map[string]any{}

	if err := SetPath(m, "routing.mode", "complexity"); err != nil {
		t.Fatalf("SetPath: %v", err)
	}
	if err := SetPath(m, "routing.alpha", 0.7); err != nil {
		t.Fatalf("SetPath: %v", err)
	}

	routing := m["routing"].(map[string]any)
	if routing["mode"] != "complexity" {
		t.Errorf("routing.mode = %v", routing["mode"])
	}
	if routing["alpha"] != 0.7 {
		t.Errorf("routing.alpha = %v", routing["alpha"])
	}
}

// 路径走到非对象节点时报错。
func TestSetPathRejectsScalarInPath(t *testing.T) {
	m := map[string]any{"routing": "not-a-map"}
	if err := SetPath(m, "routing.mode", "complexity"); err == nil {
		t.Error("路径穿过标量应当报错，但没有")
	}
}

// 数组尚不存在时，按下标定位必须报错，而不是把下标当成对象键写出
// models: {"0": {...}} 这类解析即报错的坏配置。
func TestSetPathRejectsIndexIntoMissingArray(t *testing.T) {
	m := map[string]any{}
	if err := SetPath(m, "models.0.enabled", false); err == nil {
		t.Error("数组尚不存在时按下标定位应当报错，但没有")
	}
	if err := SetPath(m, "models.0", map[string]any{"enabled": false}); err == nil {
		t.Error("末段是下标时应当报错，但没有")
	}
	if len(m) != 0 {
		t.Errorf("报错后不应写出任何内容，实际 %#v", m)
	}
}
