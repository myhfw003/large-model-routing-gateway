package config

import "testing"

func TestStoreDynamicModelsOverlay(t *testing.T) {
	base := &Config{Models: []ModelConfig{
		{ID: "m1", Provider: "p", Tier: TierStrong, Quality: 0.9},
	}}
	st := NewStore(base)
	if got := len(st.Get().Models); got != 1 {
		t.Fatalf("初始模型数 = %d", got)
	}

	st.SetDynamicModels("opencode", []ModelConfig{
		{ID: "free-a", Provider: "opencode", Tier: TierLight, Quality: 0.75},
		// 与基础配置同 Ref 的动态模型应被跳过：手工配置优先。
		{ID: "m1", Provider: "p", Tier: TierLight, Quality: 0.1},
	})
	eff := st.Get()
	if len(eff.Models) != 2 {
		t.Fatalf("合并后模型数 = %d，期望 2", len(eff.Models))
	}
	if eff.Models[1].ID != "free-a" || eff.Models[1].Tier != TierLight {
		t.Errorf("动态模型未并入: %+v", eff.Models)
	}
	for _, m := range eff.Models {
		if m.ID == "m1" && m.Quality != 0.9 {
			t.Errorf("基础配置 m1 被动态模型覆盖了: %v", m.Quality)
		}
	}

	// 重新 Set 外部配置后，动态模型叠加仍应保留。
	st.Set(&Config{Models: []ModelConfig{{ID: "m2", Provider: "p", Tier: TierStrong, Quality: 0.9}}})
	eff = st.Get()
	if len(eff.Models) != 3 {
		t.Fatalf("Set 后动态叠加数量 = %d，期望 3: %+v", len(eff.Models), eff.Models)
	}
	found := false
	for _, m := range eff.Models {
		if m.ID == "m2" {
			found = true
		}
	}
	if !found {
		t.Errorf("Set 后的基础模型未生效: %+v", eff.Models)
	}

	// 传空切片清除动态模型。
	st.SetDynamicModels("opencode", nil)
	if got := len(st.Get().Models); got != 1 {
		t.Errorf("清除动态模型后数量 = %d，期望 1", got)
	}
}
