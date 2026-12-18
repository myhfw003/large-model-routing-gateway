package server

import (
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// resolveThinking 决定「要不要思考、思考多强」。
//
// 关键场景：Claude Code 对模型名 auto 默认发 thinking={type:adaptive}+effort=high，
// 所以「跟随客户端」对 Claude Code 等于常开；要按任务强度自动调节必须用 adaptive。
func TestResolveThinking(t *testing.T) {
	cases := []struct {
		name       string
		model      config.ModelConfig
		bucket     string
		wantMode   string
		wantEffort string
	}{
		{name: "未配置不干预", model: config.ModelConfig{}, bucket: "C2", wantMode: ""},
		{name: "auto 跟随客户端", model: config.ModelConfig{Thinking: config.ThinkingAuto}, bucket: "C0", wantMode: "auto"},
		{name: "强制开", model: config.ModelConfig{Thinking: config.ThinkingEnabled}, bucket: "C0", wantMode: "enabled"},
		{name: "强制关", model: config.ModelConfig{Thinking: config.ThinkingDisabled}, bucket: "C2", wantMode: "disabled"},
		{name: "adaptive 简单任务不思考", model: config.ModelConfig{Thinking: config.ThinkingAdaptive}, bucket: "C0",
			wantMode: "disabled"},
		{name: "adaptive 中等任务低强度", model: config.ModelConfig{Thinking: config.ThinkingAdaptive}, bucket: "C1",
			wantMode: "enabled", wantEffort: "low"},
		{name: "adaptive 复杂任务高强度", model: config.ModelConfig{Thinking: config.ThinkingAdaptive}, bucket: "C2",
			wantMode: "enabled", wantEffort: "high"},
		{name: "adaptive 强度表覆盖", model: config.ModelConfig{
			Thinking:       config.ThinkingAdaptive,
			ThinkingEffort: map[string]string{"c1": "off", "c2": "medium"},
		}, bucket: "C1", wantMode: "disabled"},
		{name: "adaptive 强度表覆盖高强度", model: config.ModelConfig{
			Thinking:       config.ThinkingAdaptive,
			ThinkingEffort: map[string]string{"c1": "off", "c2": "medium"},
		}, bucket: "C2", wantMode: "enabled", wantEffort: "medium"},
		{name: "adaptive 档位未知按最强处理", model: config.ModelConfig{Thinking: config.ThinkingAdaptive}, bucket: "",
			wantMode: "enabled", wantEffort: "high"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode, effort := resolveThinking(tc.model, tc.bucket)
			if mode != tc.wantMode {
				t.Errorf("mode = %q，期望 %q", mode, tc.wantMode)
			}
			if effort != tc.wantEffort {
				t.Errorf("effort = %q，期望 %q", effort, tc.wantEffort)
			}
		})
	}
}
