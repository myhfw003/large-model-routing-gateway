package provider

import (
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// upstream_model 覆盖发给上游的模型名，ID 仍用于本地路由/定价/日志。
func TestUpstreamModelOverride(t *testing.T) {
	m := config.ModelConfig{ID: "deepseek-v4-pro-oc", Provider: "opencode", UpstreamModel: "deepseek-v4-pro"}
	if got := upstreamModel(m); got != "deepseek-v4-pro" {
		t.Errorf("upstreamModel = %q，期望 deepseek-v4-pro", got)
	}
	if got := upstreamModel(config.ModelConfig{ID: "x"}); got != "x" {
		t.Errorf("未配置 upstream_model 时应用 ID，实际 %q", got)
	}
}
