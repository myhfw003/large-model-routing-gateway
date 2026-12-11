package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// 配置三层合并的回归矩阵：基线 config.yaml ⊕ 上游 upstream.yaml ⊕ 运行时覆盖 overrides.yaml。
//
// 当前语义（deepMerge / MergeUpstream）：
//   - 映射逐键深合并：上层只写一个键，下层的其它键保留；
//   - 数组整体替换：上层给了数组，下层同名数组被整个换掉；
//   - 上游文件的 models 是例外：按 id 合并，不是整体替换；
//   - 覆盖文件优先级最高。
//
// 每个用例都断言「最终生效值」，用例名本身就是语义说明。

// mergeMatrixBase 是三层合并用例共用的基线配置。
const mergeMatrixBase = `
server:
  addr: "127.0.0.1:10007"
  api_keys:
    - { name: generic, env: GATEWAY_API_KEY }
providers:
  deepseek:
    base_url: "https://base.example.com"
    api_key_env: BASE_KEY
    timeout: 30s
models:
  - id: base-light
    provider: deepseek
    tier: light
    quality: 0.5
    capabilities: [tools]
    context_limit: 8192
  - id: base-strong
    provider: deepseek
    tier: strong
    quality: 0.8
    capabilities: [tools, vision]
    context_limit: 65536
model_aliases:
  legacy: base-light
pricing:
  peak_hours: "Mon-Fri 09:00-12:00 Asia/Shanghai"
  models:
    base-light: { peak: { in: 1, out: 2, cache_hit: 0.1 }, off: { in: 0.5, out: 1, cache_hit: 0.05 } }
    base-strong: { peak: { in: 4, out: 8, cache_hit: 0.4 }, off: { in: 2, out: 4, cache_hit: 0.2 } }
routing:
  mode: complexity
  alpha: 0.3
  complexity:
    thresholds: { c0: 0.35, c1: 0.70 }
  fallback: [base-light, base-strong]
telemetry:
  decision_log: "logs/decision.jsonl"
`

// mergeMatrixCase 是一个三层合并用例。
//
// base / upstream / overrides 留空时的含义：
//   - base 留空：用 mergeMatrixBase；
//   - upstream 留空：不提供上游文件；
//   - overrides 留空：覆盖路径指向一个不存在的文件。
type mergeMatrixCase struct {
	name      string
	base      string
	upstream  string
	overrides string
	// wantErr 非空时，期望加载失败，且错误信息包含其中每个片段。
	wantErr []string
	// check 在加载成功时断言最终生效值。
	check func(t *testing.T, cfg *Config)
}

// mergeMatrixWrite 把内容写进临时目录，返回完整路径。
func mergeMatrixWrite(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("写测试文件 %s 失败: %v", name, err)
	}
	return p
}

// mergeMatrixLoad 按「基线 ⊕ 上游 ⊕ 覆盖」加载，返回最终生效的配置。
func mergeMatrixLoad(t *testing.T, tc mergeMatrixCase) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	base := tc.base
	if strings.TrimSpace(base) == "" {
		base = mergeMatrixBase
	}
	basePath := mergeMatrixWrite(t, dir, "config.yaml", base)
	var upstreamPaths []string
	if tc.upstream != "" {
		upstreamPaths = []string{mergeMatrixWrite(t, dir, "upstream.yaml", tc.upstream)}
	}
	overridesPath := filepath.Join(dir, "overrides.yaml")
	if tc.overrides != "" {
		mergeMatrixWrite(t, dir, "overrides.yaml", tc.overrides)
	}
	return LoadLayeredMulti([]string{basePath}, upstreamPaths, overridesPath)
}

// run 跑一个用例并断言结果。
func (tc mergeMatrixCase) run(t *testing.T) {
	t.Helper()
	cfg, err := mergeMatrixLoad(t, tc)
	if len(tc.wantErr) > 0 {
		if err == nil {
			t.Fatalf("期望加载失败（%s），实际加载成功", strings.Join(tc.wantErr, " / "))
		}
		for _, frag := range tc.wantErr {
			if !strings.Contains(err.Error(), frag) {
				t.Errorf("错误信息应包含 %q，实际: %v", frag, err)
			}
		}
		return
	}
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if tc.check != nil {
		tc.check(t, cfg)
	}
}

// runCases 把用例表逐个跑成子测试。
func mergeMatrixRunCases(t *testing.T, cases []mergeMatrixCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.run(t) })
	}
}

// mergeMatrixWantEqual 断言最终生效值，失败时给出中文说明。
func mergeMatrixWantEqual(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("最终生效值不符：%s = %#v，应为 %#v", what, got, want)
	}
}

// mergeMatrixModelIDs 返回模型池里按顺序排列的模型 ID。
func mergeMatrixModelIDs(cfg *Config) []string {
	ids := make([]string, 0, len(cfg.Models))
	for _, m := range cfg.Models {
		ids = append(ids, m.ID)
	}
	return ids
}

// mergeMatrixModelIDsFromYAML 从合并结果的 YAML 里取出 models 的 ID 顺序。
func mergeMatrixModelIDsFromYAML(t *testing.T, data []byte) []string {
	t.Helper()
	var doc struct {
		Models []struct {
			ID string `yaml:"id"`
		} `yaml:"models"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("解析合并结果失败: %v\n%s", err, data)
	}
	ids := make([]string, 0, len(doc.Models))
	for _, m := range doc.Models {
		ids = append(ids, m.ID)
	}
	return ids
}

// 用例 1：映射逐键合并——上层只写一个键，下层的其它键仍在。
func TestMergeMatrixMapMergesPerKey(t *testing.T) {
	mergeMatrixRunCases(t, []mergeMatrixCase{
		{
			name: "上游只写 providers.deepseek.base_url：基线的 api_key_env 与 timeout 仍在",
			upstream: `
providers:
  deepseek:
    base_url: "https://upstream.example.com"
`,
			check: func(t *testing.T, cfg *Config) {
				p := cfg.Providers["deepseek"]
				mergeMatrixWantEqual(t, "providers.deepseek.base_url（上游写入）", p.BaseURL, "https://upstream.example.com")
				mergeMatrixWantEqual(t, "providers.deepseek.api_key_env（基线保留）", p.APIKeyEnv, "BASE_KEY")
				mergeMatrixWantEqual(t, "providers.deepseek.timeout（基线保留）", p.Timeout.Std(), 30*time.Second)
			},
		},
		{
			name: "上游新增一个厂商条目：基线原有的厂商仍在",
			upstream: `
providers:
  zhipu:
    base_url: "https://zhipu.example.com"
    api_key_env: ZHIPU_KEY
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "providers 的厂商集合", len(cfg.Providers), 2)
				mergeMatrixWantEqual(t, "providers.deepseek.base_url（基线保留）",
					cfg.Providers["deepseek"].BaseURL, "https://base.example.com")
				mergeMatrixWantEqual(t, "providers.zhipu.base_url（上游新增）",
					cfg.Providers["zhipu"].BaseURL, "https://zhipu.example.com")
			},
		},
		{
			name: "上游 pricing 只写一个模型的价格：基线其它模型的定价与 peak_hours 仍在",
			upstream: `
pricing:
  models:
    upstream-model: { peak: { in: 9, out: 9, cache_hit: 0 }, off: { in: 9, out: 9, cache_hit: 0 } }
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "pricing.models.base-light.peak.in（基线保留）",
					cfg.Pricing.Models["base-light"].Peak.In, 1.0)
				mergeMatrixWantEqual(t, "pricing.models.base-strong.off.out（基线保留）",
					cfg.Pricing.Models["base-strong"].Off.Out, 4.0)
				mergeMatrixWantEqual(t, "pricing.models.upstream-model.peak.in（上游新增）",
					cfg.Pricing.Models["upstream-model"].Peak.In, 9.0)
				mergeMatrixWantEqual(t, "pricing.peak_hours（基线保留）",
					cfg.Pricing.PeakHours, "Mon-Fri 09:00-12:00 Asia/Shanghai")
			},
		},
		{
			name: "上游 model_aliases 只加一条：基线别名仍在",
			upstream: `
model_aliases:
  upstream-alias: base-strong
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "model_aliases 的条目数", len(cfg.ModelAliases), 2)
				mergeMatrixWantEqual(t, "model_aliases.legacy（基线保留）", cfg.ModelAliases["legacy"], "base-light")
				mergeMatrixWantEqual(t, "model_aliases.upstream-alias（上游新增）",
					cfg.ModelAliases["upstream-alias"], "base-strong")
			},
		},
		{
			name: "覆盖只写 routing.alpha：基线 routing 的其它键仍在",
			overrides: `
routing:
  alpha: 0.9
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "routing.alpha（覆盖写入）", cfg.Routing.Alpha, 0.9)
				mergeMatrixWantEqual(t, "routing.mode（基线保留）", cfg.Routing.Mode, ModeComplexity)
				mergeMatrixWantEqual(t, "routing.complexity.thresholds.c0（基线保留）",
					cfg.Routing.Complexity.Thresholds.C0, 0.35)
				mergeMatrixWantEqual(t, "routing.complexity.thresholds.c1（基线保留）",
					cfg.Routing.Complexity.Thresholds.C1, 0.70)
				mergeMatrixWantEqual(t, "routing.fallback（基线保留）",
					cfg.Routing.Fallback, []string{"base-light", "base-strong"})
			},
		},
		{
			name: "覆盖只写 providers.deepseek.timeout：同一条目里其它键仍在",
			overrides: `
providers:
  deepseek:
    timeout: 5s
`,
			check: func(t *testing.T, cfg *Config) {
				p := cfg.Providers["deepseek"]
				mergeMatrixWantEqual(t, "providers.deepseek.timeout（覆盖写入）", p.Timeout.Std(), 5*time.Second)
				mergeMatrixWantEqual(t, "providers.deepseek.base_url（基线保留）", p.BaseURL, "https://base.example.com")
				mergeMatrixWantEqual(t, "providers.deepseek.api_key_env（基线保留）", p.APIKeyEnv, "BASE_KEY")
			},
		},
	})
}

// 用例 2：数组整体替换——上层给了数组，下层同名数组被整个换掉。
func TestMergeMatrixSliceIsReplacedWholesale(t *testing.T) {
	mergeMatrixRunCases(t, []mergeMatrixCase{
		{
			name: "覆盖给了 models 数组：基线的两个模型全部消失，只剩覆盖里的那个",
			overrides: `
models:
  - id: override-only
    provider: deepseek
    tier: strong
    quality: 0.6
    capabilities: [vision]
    context_limit: 4096
pricing:
  models:
    override-only: { peak: { in: 1, out: 1, cache_hit: 0 }, off: { in: 1, out: 1, cache_hit: 0 } }
routing:
  fallback: [override-only]
model_aliases:
  legacy: auto
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "模型池", mergeMatrixModelIDs(cfg), []string{"override-only"})
				if _, ok := cfg.ModelByID("base-light"); ok {
					t.Error("基线模型 base-light 应被整体替换掉，不应仍在模型池里")
				}
				if _, ok := cfg.ModelByID("base-strong"); ok {
					t.Error("基线模型 base-strong 应被整体替换掉，不应仍在模型池里")
				}
			},
		},
		{
			name: "覆盖给了 models 空数组：模型池被清空，校验直接报错",
			overrides: `
models: []
`,
			wantErr: []string{"models 不能为空"},
		},
		{
			name: "覆盖整体替换 models 却没同步改 fallback：被替换掉的模型引用失效，报错而不是静默",
			overrides: `
models:
  - id: override-only
    provider: deepseek
    tier: strong
    quality: 0.6
    capabilities: [vision]
    context_limit: 4096
pricing:
  models:
    override-only: { peak: { in: 1, out: 1, cache_hit: 0 }, off: { in: 1, out: 1, cache_hit: 0 } }
`,
			wantErr: []string{"routing.fallback", "base-light"},
		},
		{
			name: "覆盖整体替换 models 却没同步改 model_aliases：别名指向的模型消失，校验报错",
			overrides: `
models:
  - id: override-only
    provider: deepseek
    tier: strong
    quality: 0.6
    capabilities: [vision]
    context_limit: 4096
pricing:
  models:
    override-only: { peak: { in: 1, out: 1, cache_hit: 0 }, off: { in: 1, out: 1, cache_hit: 0 } }
routing:
  fallback: [override-only]
`,
			wantErr: []string{"model_aliases.legacy", "base-light"},
		},
		{
			name: "覆盖给了同名模型：模型条目内的 capabilities 数组同样整体替换",
			overrides: `
models:
  - id: base-strong
    provider: deepseek
    tier: strong
    quality: 0.8
    capabilities: [tools]
    context_limit: 65536
routing:
  fallback: [base-strong]
model_aliases:
  legacy: auto
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "模型池", mergeMatrixModelIDs(cfg), []string{"base-strong"})
				m, _ := cfg.ModelByID("base-strong")
				mergeMatrixWantEqual(t, "base-strong.capabilities（基线的 [tools, vision] 被整体替换）",
					m.Capabilities, []string{"tools"})
			},
		},
		{
			name: "覆盖给了 server.api_keys：基线的虚拟 Key 被整个换掉",
			overrides: `
server:
  api_keys:
    - { name: override-key, env: OVERRIDE_KEY }
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "server.api_keys 的条数", len(cfg.Server.APIKeys), 1)
				mergeMatrixWantEqual(t, "server.api_keys[0].name", cfg.Server.APIKeys[0].Name, "override-key")
				mergeMatrixWantEqual(t, "server.addr（基线保留）", cfg.Server.Addr, "127.0.0.1:10007")
			},
		},
	})
}

// MergeYAML 层面的数组 / 类型语义：直接断言合并后的通用 map。
func TestMergeMatrixMergeYAMLArraySemantics(t *testing.T) {
	cases := []struct {
		name      string
		base      string
		overrides string
		want      map[string]any
	}{
		{
			name:      "数组整体替换：基线的三个元素全部消失",
			base:      "models: [a, b, c]\n",
			overrides: "models: [x]\n",
			want:      map[string]any{"models": []any{"x"}},
		},
		{
			name:      "空数组替换非空数组",
			base:      "models: [a, b]\n",
			overrides: "models: []\n",
			want:      map[string]any{"models": []any{}},
		},
		{
			name:      "嵌套在映射里的数组同样整体替换",
			base:      "a:\n  b: [1, 2]\n  keep: k\n",
			overrides: "a:\n  b: [3]\n",
			want:      map[string]any{"a": map[string]any{"b": []any{3}, "keep": "k"}},
		},
		{
			name:      "基线是映射、覆盖是数组：整体替换",
			base:      "a:\n  b: 1\n",
			overrides: "a: [1, 2]\n",
			want:      map[string]any{"a": []any{1, 2}},
		},
		{
			name:      "基线是数组、覆盖是映射：整体替换",
			base:      "a: [1, 2]\n",
			overrides: "a:\n  b: 1\n",
			want:      map[string]any{"a": map[string]any{"b": 1}},
		},
		{
			name:      "基线是标量、覆盖是映射：整体替换",
			base:      "a: 1\n",
			overrides: "a:\n  b: 1\n",
			want:      map[string]any{"a": map[string]any{"b": 1}},
		},
		{
			name:      "基线是映射、覆盖是标量：整体替换",
			base:      "a:\n  b: 1\n",
			overrides: "a: 1\n",
			want:      map[string]any{"a": 1},
		},
		{
			name:      "映射逐键合并：基线未写的键保留，覆盖新增的键出现",
			base:      "a:\n  keep: 1\n  change: 1\n",
			overrides: "a:\n  change: 2\n  add: 3\n",
			want:      map[string]any{"a": map[string]any{"keep": 1, "change": 2, "add": 3}},
		},
		{
			name:      "覆盖写 null：基线的映射被整个清空（不是逐键合并）",
			base:      "a:\n  b: 1\n",
			overrides: "a: null\n",
			want:      map[string]any{"a": nil},
		},
		{
			name:      "覆盖没写的顶层键：基线原样保留",
			base:      "a: 1\nb: 2\n",
			overrides: "b: 3\n",
			want:      map[string]any{"a": 1, "b": 3},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			merged, err := MergeYAML([]byte(tc.base), []byte(tc.overrides))
			if err != nil {
				t.Fatalf("合并失败: %v", err)
			}
			var got map[string]any
			if err := yaml.Unmarshal(merged, &got); err != nil {
				t.Fatalf("合并结果不是合法 YAML: %v\n%s", err, merged)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("合并结果不符：\n实际 %#v\n应为 %#v\n合并结果 YAML:\n%s", got, tc.want, merged)
			}
		})
	}
}

// 非字符串键（如整数键）会让 yaml.v3 把整层解码成 map[any]any，
// 归一化之前 deepMerge 会把它当叶子整体替换，深合并静默失效。
func TestMergeMatrixNormalizesNonStringKeys(t *testing.T) {
	merged, err := MergeYAML(
		[]byte("a:\n  1:\n    x: 1\n    keep: k\n"),
		[]byte("a:\n  1:\n    x: 2\n    add: v\n"),
	)
	if err != nil {
		t.Fatal(err)
	}
	got, err := unmarshalMap(merged)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := got["a"].(map[string]any)
	if !ok {
		t.Fatalf("a 应是映射，实际 %T", got["a"])
	}
	inner, ok := a["1"].(map[string]any)
	if !ok {
		t.Fatalf("a[1] 应是映射，实际 %T", a["1"])
	}
	if inner["x"] != 2 {
		t.Errorf("x 应由覆盖改成 2，实际 %v", inner["x"])
	}
	if inner["keep"] != "k" {
		t.Errorf("keep 应保留基线的 k，实际 %v", inner["keep"])
	}
	if inner["add"] != "v" {
		t.Errorf("add 应由覆盖新增 v，实际 %v", inner["add"])
	}
}

// 用例 3：覆盖文件优先级最高，能覆盖上游与基线。
func TestMergeMatrixOverridesWinOverUpstreamAndBase(t *testing.T) {
	mergeMatrixRunCases(t, []mergeMatrixCase{
		{
			name: "同一个映射键三层都写了：以覆盖为准",
			upstream: `
providers:
  deepseek:
    base_url: "https://upstream.example.com"
`,
			overrides: `
providers:
  deepseek:
    base_url: "https://override.example.com"
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "providers.deepseek.base_url",
					cfg.Providers["deepseek"].BaseURL, "https://override.example.com")
			},
		},
		{
			name: "覆盖只改一个键：上游写入的其它键不受影响",
			upstream: `
providers:
  deepseek:
    base_url: "https://upstream.example.com"
    timeout: 10s
`,
			overrides: `
providers:
  deepseek:
    timeout: 5s
`,
			check: func(t *testing.T, cfg *Config) {
				p := cfg.Providers["deepseek"]
				mergeMatrixWantEqual(t, "providers.deepseek.timeout（覆盖）", p.Timeout.Std(), 5*time.Second)
				mergeMatrixWantEqual(t, "providers.deepseek.base_url（上游）", p.BaseURL, "https://upstream.example.com")
				mergeMatrixWantEqual(t, "providers.deepseek.api_key_env（基线）", p.APIKeyEnv, "BASE_KEY")
			},
		},
		{
			name: "标量：覆盖 > 基线",
			overrides: `
routing:
  alpha: 0.9
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "routing.alpha", cfg.Routing.Alpha, 0.9)
			},
		},
		{
			name: "数组：覆盖的 models 覆盖「基线 ⊕ 上游」合并后的整个模型池",
			upstream: `
models:
  - id: upstream-model
    provider: deepseek
    tier: light
    quality: 0.7
    capabilities: [tools]
    context_limit: 16384
pricing:
  models:
    upstream-model: { peak: { in: 1, out: 1, cache_hit: 0 }, off: { in: 1, out: 1, cache_hit: 0 } }
`,
			overrides: `
models:
  - id: override-only
    provider: deepseek
    tier: strong
    quality: 0.6
    capabilities: [vision]
    context_limit: 4096
pricing:
  models:
    override-only: { peak: { in: 1, out: 1, cache_hit: 0 }, off: { in: 1, out: 1, cache_hit: 0 } }
routing:
  fallback: [override-only]
model_aliases:
  legacy: auto
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "模型池（基线与上游的模型都不应残留）",
					mergeMatrixModelIDs(cfg), []string{"override-only"})
			},
		},
		{
			name: "上游覆盖基线的键、覆盖再覆盖上游的键：三层叠加后以覆盖为准",
			upstream: `
model_aliases:
  legacy: base-strong
`,
			overrides: `
model_aliases:
  legacy: base-light
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "model_aliases.legacy（基线 base-light → 上游 base-strong → 覆盖 base-light）",
					cfg.ModelAliases["legacy"], "base-light")
			},
		},
	})
}

// 用例 4：上游文件的 models 按 id 合并（与覆盖的整体替换不同）。
func TestMergeMatrixUpstreamModelsMergeByID(t *testing.T) {
	mergeMatrixRunCases(t, []mergeMatrixCase{
		{
			name: "上游同 id 模型整体覆盖基线那条，基线的其它模型保留",
			upstream: `
models:
  - id: base-light
    provider: deepseek
    tier: light
    quality: 0.9
    capabilities: [vision]
    context_limit: 32768
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "模型池（基线顺序保持）",
					mergeMatrixModelIDs(cfg), []string{"base-light", "base-strong"})
				m, _ := cfg.ModelByID("base-light")
				mergeMatrixWantEqual(t, "base-light.quality（上游覆盖）", m.Quality, 0.9)
				mergeMatrixWantEqual(t, "base-light.context_limit（上游覆盖）", m.ContextLimit, 32768)
				mergeMatrixWantEqual(t, "base-light.capabilities（上游整体覆盖，基线的 tools 不残留）",
					m.Capabilities, []string{"vision"})
				strong, _ := cfg.ModelByID("base-strong")
				mergeMatrixWantEqual(t, "base-strong.quality（基线未被动过）", strong.Quality, 0.8)
			},
		},
		{
			name: "上游新增的模型追加在基线模型之后，基线顺序保持",
			upstream: `
models:
  - id: upstream-model
    provider: deepseek
    tier: light
    quality: 0.7
    capabilities: [tools]
    context_limit: 16384
pricing:
  models:
    upstream-model: { peak: { in: 1, out: 1, cache_hit: 0 }, off: { in: 1, out: 1, cache_hit: 0 } }
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "模型池顺序",
					mergeMatrixModelIDs(cfg), []string{"base-light", "base-strong", "upstream-model"})
				mergeMatrixWantEqual(t, "routing.fallback（基线引用仍然有效）",
					cfg.Routing.Fallback, []string{"base-light", "base-strong"})
			},
		},
		{
			name: "上游不写 models：基线模型池原样保留",
			upstream: `
providers:
  deepseek:
    base_url: "https://upstream.example.com"
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "模型池", mergeMatrixModelIDs(cfg), []string{"base-light", "base-strong"})
			},
		},
		{
			name: "上游同 id 模型只写部分字段：未写字段归零（整体覆盖，不是逐字段合并），校验报错",
			upstream: `
models:
  - id: base-light
    provider: deepseek
    tier: light
`,
			wantErr: []string{"base-light", "context_limit"},
		},
	})
}

// 用例 4 的对照：同一份 models 内容，走上游是按 id 合并，走覆盖是整体替换。
func TestMergeMatrixUpstreamByIDVersusOverridesWholesale(t *testing.T) {
	const modelsLayer = `
models:
  - id: base-light
    provider: deepseek
    tier: light
    quality: 0.9
    capabilities: [tools]
    context_limit: 32768
  - id: layer-only
    provider: deepseek
    tier: strong
    quality: 0.7
    capabilities: [tools]
    context_limit: 16384
`

	raw, up, err := ParseUpstream([]byte(modelsLayer), "upstream.yaml")
	if err != nil {
		t.Fatalf("解析上游文件失败: %v", err)
	}
	viaUpstream, err := MergeUpstream([]byte(mergeMatrixBase), raw, up)
	if err != nil {
		t.Fatalf("合并上游文件失败: %v", err)
	}
	viaOverrides, err := MergeYAML([]byte(mergeMatrixBase), []byte(modelsLayer))
	if err != nil {
		t.Fatalf("合并覆盖文件失败: %v", err)
	}

	upstreamIDs := mergeMatrixModelIDsFromYAML(t, viaUpstream)
	overrideIDs := mergeMatrixModelIDsFromYAML(t, viaOverrides)

	mergeMatrixWantEqual(t, "走上游：按 id 合并，基线的 base-strong 仍在，新增的 layer-only 追加在末尾",
		upstreamIDs, []string{"base-light", "base-strong", "layer-only"})
	mergeMatrixWantEqual(t, "走覆盖：整体替换，基线的 base-strong 消失",
		overrideIDs, []string{"base-light", "layer-only"})

	if reflect.DeepEqual(upstreamIDs, overrideIDs) {
		t.Errorf("上游与覆盖对 models 的处理应不同，实际两边都是 %v", upstreamIDs)
	}
}

// 用例 5：新增 / 修改 / 删除在合并后的表现。
func TestMergeMatrixAddModifyDelete(t *testing.T) {
	mergeMatrixRunCases(t, []mergeMatrixCase{
		// —— 新增 ——
		{
			name: "新增：覆盖写入基线与上游都没有的键，出现且不影响已有键",
			overrides: `
model_aliases:
  new-alias: base-strong
telemetry:
  shadow_log: "logs/shadow.jsonl"
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "model_aliases.new-alias（新增）", cfg.ModelAliases["new-alias"], "base-strong")
				mergeMatrixWantEqual(t, "model_aliases.legacy（基线保留）", cfg.ModelAliases["legacy"], "base-light")
				mergeMatrixWantEqual(t, "telemetry.shadow_log（新增）", cfg.Telemetry.ShadowLog, "logs/shadow.jsonl")
				mergeMatrixWantEqual(t, "telemetry.decision_log（基线保留）",
					cfg.Telemetry.DecisionLog, "logs/decision.jsonl")
			},
		},
		{
			name: "新增：覆盖新增一个厂商条目，基线厂商仍在",
			overrides: `
providers:
  zhipu:
    base_url: "https://zhipu.example.com"
    api_key_env: ZHIPU_KEY
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "providers 的厂商集合", len(cfg.Providers), 2)
				mergeMatrixWantEqual(t, "providers.zhipu.api_key_env（新增）",
					cfg.Providers["zhipu"].APIKeyEnv, "ZHIPU_KEY")
				mergeMatrixWantEqual(t, "providers.deepseek.base_url（基线保留）",
					cfg.Providers["deepseek"].BaseURL, "https://base.example.com")
			},
		},
		// —— 修改 ——
		{
			name: "修改：覆盖改嵌套映射里的一个键，同级其它键不动",
			overrides: `
routing:
  complexity:
    thresholds: { c1: 0.9 }
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "routing.complexity.thresholds.c1（修改）",
					cfg.Routing.Complexity.Thresholds.C1, 0.9)
				mergeMatrixWantEqual(t, "routing.complexity.thresholds.c0（基线保留）",
					cfg.Routing.Complexity.Thresholds.C0, 0.35)
				mergeMatrixWantEqual(t, "routing.mode（基线保留）", cfg.Routing.Mode, ModeComplexity)
			},
		},
		{
			name: "修改：覆盖把基线模型整个换掉（数组只能整体替换）",
			overrides: `
models:
  - id: base-light
    provider: deepseek
    tier: strong
    quality: 0.95
    capabilities: [tools, vision]
    context_limit: 131072
  - id: base-strong
    provider: deepseek
    tier: strong
    quality: 0.8
    capabilities: [tools, vision]
    context_limit: 65536
`,
			check: func(t *testing.T, cfg *Config) {
				m, _ := cfg.ModelByID("base-light")
				mergeMatrixWantEqual(t, "base-light.tier（修改）", m.Tier, TierStrong)
				mergeMatrixWantEqual(t, "base-light.quality（修改）", m.Quality, 0.95)
				mergeMatrixWantEqual(t, "base-light.context_limit（修改）", m.ContextLimit, 131072)
			},
		},
		// —— 删除 ——
		{
			name: "删除：覆盖把标量置 null，该键被清零（不是恢复基线值）",
			overrides: `
routing:
  alpha: null
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "routing.alpha（基线 0.3 被 null 清零）", cfg.Routing.Alpha, 0.0)
				mergeMatrixWantEqual(t, "routing.mode（基线保留）", cfg.Routing.Mode, ModeComplexity)
			},
		},
		{
			name: "删除：覆盖把整个映射段置 null，该段被清空，引用它的模型校验报错",
			overrides: `
providers: null
`,
			wantErr: []string{"未在 providers 中声明", "deepseek"},
		},
		{
			name: "删除：覆盖把字符串置 null，该键被清空（不是恢复基线值）",
			overrides: `
telemetry:
  decision_log: null
`,
			wantErr: []string{"telemetry.decision_log 不能为空"},
		},
	})
}

// 用例 5 的删除分支：从覆盖文件里删掉一项，底层（上游 / 基线）的值恢复生效。
func TestMergeMatrixOverridesDeleteRestoresUnderlyingValue(t *testing.T) {
	dir := t.TempDir()
	basePath := mergeMatrixWrite(t, dir, "config.yaml", mergeMatrixBase)
	upstreamPath := mergeMatrixWrite(t, dir, "upstream.yaml", `
providers:
  deepseek:
    base_url: "https://upstream.example.com"
`)
	overridesPath := filepath.Join(dir, "overrides.yaml")

	// 先写一份覆盖：改 base_url 与 routing.alpha。
	ov := map[string]any{}
	if err := SetPath(ov, "providers.deepseek.base_url", "https://override.example.com"); err != nil {
		t.Fatalf("SetPath: %v", err)
	}
	if err := SetPath(ov, "routing.alpha", 0.9); err != nil {
		t.Fatalf("SetPath: %v", err)
	}
	if err := WriteOverrides(overridesPath, ov); err != nil {
		t.Fatalf("WriteOverrides: %v", err)
	}

	load := func() *Config {
		t.Helper()
		cfg, err := LoadLayeredMulti([]string{basePath}, []string{upstreamPath}, overridesPath)
		if err != nil {
			t.Fatalf("加载失败: %v", err)
		}
		return cfg
	}

	cfg := load()
	mergeMatrixWantEqual(t, "覆盖生效时的 base_url", cfg.Providers["deepseek"].BaseURL, "https://override.example.com")
	mergeMatrixWantEqual(t, "覆盖生效时的 routing.alpha", cfg.Routing.Alpha, 0.9)

	// 删掉 base_url 的覆盖：回到上游的值。
	m, err := ReadOverrides(overridesPath)
	if err != nil {
		t.Fatalf("ReadOverrides: %v", err)
	}
	existed, err := DeletePath(m, "providers.deepseek.base_url")
	if err != nil {
		t.Fatalf("DeletePath: %v", err)
	}
	mergeMatrixWantEqual(t, "DeletePath 对存在的路径应返回 true", existed, true)
	if err := WriteOverrides(overridesPath, m); err != nil {
		t.Fatalf("WriteOverrides: %v", err)
	}
	cfg = load()
	mergeMatrixWantEqual(t, "删掉覆盖后的 base_url（应回到上游）",
		cfg.Providers["deepseek"].BaseURL, "https://upstream.example.com")
	mergeMatrixWantEqual(t, "未被删掉的覆盖仍然生效", cfg.Routing.Alpha, 0.9)

	// 再删掉 alpha 的覆盖：回到基线的值。
	m, err = ReadOverrides(overridesPath)
	if err != nil {
		t.Fatalf("ReadOverrides: %v", err)
	}
	if _, err := DeletePath(m, "routing.alpha"); err != nil {
		t.Fatalf("DeletePath: %v", err)
	}
	if err := WriteOverrides(overridesPath, m); err != nil {
		t.Fatalf("WriteOverrides: %v", err)
	}
	cfg = load()
	mergeMatrixWantEqual(t, "删掉覆盖后的 routing.alpha（应回到基线）", cfg.Routing.Alpha, 0.3)

	// 删除一个不存在的路径：不报错，返回 false。
	m, err = ReadOverrides(overridesPath)
	if err != nil {
		t.Fatalf("ReadOverrides: %v", err)
	}
	existed, err = DeletePath(m, "routing.alpha")
	if err != nil {
		t.Fatalf("DeletePath 对不存在的路径不应报错: %v", err)
	}
	mergeMatrixWantEqual(t, "DeletePath 对不存在的路径应返回 false", existed, false)
}

// 用例 6：合并结果必须能被 config.Parse 再次解析（不能产出非法 YAML）。
func TestMergeMatrixMergedYAMLIsReparsable(t *testing.T) {
	// mergeMatrixMergedYAML 按 LoadLayeredMulti 的顺序复算合并结果：基线 ⊕ 上游 ⊕ 覆盖。
	mergeMatrixMergedYAML := func(t *testing.T, base, upstream, overrides string) []byte {
		t.Helper()
		merged := []byte(base)
		if upstream != "" {
			raw, up, err := ParseUpstream([]byte(upstream), "upstream.yaml")
			if err != nil {
				t.Fatalf("解析上游文件失败: %v", err)
			}
			merged, err = MergeUpstream(merged, raw, up)
			if err != nil {
				t.Fatalf("合并上游文件失败: %v", err)
			}
		}
		if overrides != "" {
			var err error
			merged, err = MergeYAML(merged, []byte(overrides))
			if err != nil {
				t.Fatalf("合并覆盖文件失败: %v", err)
			}
		}
		return merged
	}

	cases := []struct {
		name      string
		upstream  string
		overrides string
		// wantInvalid 为 true 时，合并结果允许 Parse 失败，但只能失败在校验阶段。
		wantInvalid bool
		check       func(t *testing.T, cfg *Config)
	}{
		{
			name: "只有基线",
		},
		{
			name: "基线 ⊕ 上游（上游只写一个键）",
			upstream: `
providers:
  deepseek:
    base_url: "https://upstream.example.com"
`,
		},
		{
			name: "基线 ⊕ 上游 ⊕ 覆盖",
			upstream: `
providers:
  deepseek:
    base_url: "https://upstream.example.com"
`,
			overrides: `
routing:
  alpha: 0.9
`,
		},
		{
			name: "覆盖含空数组",
			overrides: `
server:
  api_keys: []
`,
		},
		{
			name: "覆盖含 null 标量",
			overrides: `
routing:
  alpha: null
`,
		},
		{
			name: "覆盖含中文、冒号、井号与引号",
			overrides: `
telemetry:
  decision_log: "日志: 决策 #1 \"引号\" & *星号*"
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "telemetry.decision_log（特殊字符必须原样往返）",
					cfg.Telemetry.DecisionLog, "日志: 决策 #1 \"引号\" & *星号*")
			},
		},
		{
			name: "覆盖含多行文本",
			overrides: `
telemetry:
  decision_log: |
    第一行
    第二行
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "telemetry.decision_log（多行文本必须原样往返）",
					cfg.Telemetry.DecisionLog, "第一行\n第二行\n")
			},
		},
		{
			name: "覆盖含带点号与中文的键名",
			overrides: `
model_aliases:
  "team.a": base-light
  中文别名: base-strong
`,
			check: func(t *testing.T, cfg *Config) {
				mergeMatrixWantEqual(t, "model_aliases[\"team.a\"]", cfg.ModelAliases["team.a"], "base-light")
				mergeMatrixWantEqual(t, "model_aliases[中文别名]", cfg.ModelAliases["中文别名"], "base-strong")
				mergeMatrixWantEqual(t, "model_aliases.legacy（基线保留）", cfg.ModelAliases["legacy"], "base-light")
			},
		},
		{
			name: "覆盖把整个映射段置 null：YAML 合法，但校验阶段失败",
			overrides: `
providers: null
`,
			wantInvalid: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			merged := mergeMatrixMergedYAML(t, mergeMatrixBase, tc.upstream, tc.overrides)

			// 语法层面：必须是合法 YAML。
			var doc map[string]any
			if err := yaml.Unmarshal(merged, &doc); err != nil {
				t.Fatalf("合并结果不是合法 YAML: %v\n%s", err, merged)
			}

			// 结构层面：config.Parse 不得在解析阶段失败。
			cfg, err := Parse(merged)
			switch {
			case err == nil:
				if tc.wantInvalid {
					t.Error("期望校验阶段失败，实际 Parse 成功")
				}
				if tc.check != nil {
					tc.check(t, cfg)
				}
			case strings.Contains(err.Error(), "解析 YAML"):
				t.Errorf("合并结果无法被 config.Parse 解析: %v\n%s", err, merged)
			case !tc.wantInvalid:
				t.Errorf("合并结果应能通过 Parse（含校验）: %v\n%s", err, merged)
			}
		})
	}

	t.Run("生效配置经 ToMap 序列化后仍可被 Parse 解析", func(t *testing.T) {
		cfg, err := mergeMatrixLoad(t, mergeMatrixCase{
			upstream: `
providers:
  deepseek:
    base_url: "https://upstream.example.com"
`,
			overrides: `
routing:
  alpha: 0.9
`,
		})
		if err != nil {
			t.Fatalf("加载失败: %v", err)
		}
		m, err := ToMap(cfg)
		if err != nil {
			t.Fatalf("ToMap: %v", err)
		}
		data, err := yaml.Marshal(m)
		if err != nil {
			t.Fatalf("序列化生效配置: %v", err)
		}
		if _, err := Parse(data); err != nil {
			t.Errorf("生效配置序列化后应能再次解析: %v\n%s", err, data)
		}
	})
}

// C1 审查补的合并语义边界：上游 models 段「没写」与「写空」要能区分，
// 基线 models 缺 id 不能静默丢弃。
func TestMergeMatrixUpstreamModelsEmptyAndMissingID(t *testing.T) {
	base := []byte(`
models:
  - id: base-light
    provider: deepseek
    tier: light
    quality: 0.5
    capabilities: [tools]
    context_limit: 8192
`)

	t.Run("上游没写 models 段：基线模型原样保留", func(t *testing.T) {
		raw, up, err := ParseUpstream([]byte("providers:\n  deepseek:\n    base_url: x\n"), "upstream.yaml")
		if err != nil {
			t.Fatal(err)
		}
		out, err := MergeUpstream(base, raw, up)
		if err != nil {
			t.Fatal(err)
		}
		if ids := mergeMatrixModelIDsFromYAML(t, out); !reflect.DeepEqual(ids, []string{"base-light"}) {
			t.Errorf("模型池 = %v，应保留 base-light", ids)
		}
	})

	t.Run("上游写了空 models：清空基线模型（不是静默保留）", func(t *testing.T) {
		raw, up, err := ParseUpstream([]byte("models: []\n"), "upstream.yaml")
		if err != nil {
			t.Fatal(err)
		}
		out, err := MergeUpstream(base, raw, up)
		if err != nil {
			t.Fatal(err)
		}
		if ids := mergeMatrixModelIDsFromYAML(t, out); len(ids) != 0 {
			t.Errorf("模型池 = %v，上游显式写空应清空基线", ids)
		}
	})

	t.Run("基线模型缺 id：报错而不是静默丢弃", func(t *testing.T) {
		badBase := []byte(`
models:
  - provider: deepseek
    tier: light
`)
		raw, up, err := ParseUpstream([]byte("models:\n  - id: x\n    provider: deepseek\n"), "upstream.yaml")
		if err != nil {
			t.Fatal(err)
		}
		_, err = MergeUpstream(badBase, raw, up)
		if err == nil {
			t.Fatal("基线模型缺 id 时应报错")
		}
		if !strings.Contains(err.Error(), "缺少") {
			t.Errorf("错误信息应说明缺 id，实际: %v", err)
		}
	})

	t.Run("基线模型不是映射：报错而不是静默丢弃", func(t *testing.T) {
		badBase := []byte("models: [foo]\n")
		raw, up, err := ParseUpstream([]byte("models:\n  - id: x\n    provider: deepseek\n"), "upstream.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := MergeUpstream(badBase, raw, up); err == nil {
			t.Fatal("基线模型不是映射时应报错")
		}
	})
}

// 用例 7：覆盖文件不存在时的行为。
func TestMergeMatrixOverridesFileMissing(t *testing.T) {
	dir := t.TempDir()
	basePath := mergeMatrixWrite(t, dir, "config.yaml", mergeMatrixBase)
	missing := filepath.Join(dir, "overrides.yaml")

	t.Run("LoadLayeredMulti 指向不存在的覆盖文件：等价于只读基线", func(t *testing.T) {
		cfg, err := LoadLayeredMulti([]string{basePath}, nil, missing)
		if err != nil {
			t.Fatalf("覆盖文件不存在时不应报错: %v", err)
		}
		mergeMatrixWantEqual(t, "routing.alpha（基线值）", cfg.Routing.Alpha, 0.3)
		mergeMatrixWantEqual(t, "模型池", mergeMatrixModelIDs(cfg), []string{"base-light", "base-strong"})
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Fatalf("测试前提被破坏：覆盖文件不应存在")
		}
	})

	t.Run("LoadLayeredMulti 覆盖路径为空串：等价于只读基线", func(t *testing.T) {
		cfg, err := LoadLayeredMulti([]string{basePath}, nil, "")
		if err != nil {
			t.Fatalf("覆盖路径为空时不应报错: %v", err)
		}
		mergeMatrixWantEqual(t, "routing.alpha（基线值）", cfg.Routing.Alpha, 0.3)
	})

	t.Run("LoadLayered 指向不存在的覆盖文件：等价于只读基线", func(t *testing.T) {
		cfg, err := LoadLayered(basePath, missing)
		if err != nil {
			t.Fatalf("覆盖文件不存在时不应报错: %v", err)
		}
		mergeMatrixWantEqual(t, "routing.alpha（基线值）", cfg.Routing.Alpha, 0.3)
	})

	t.Run("ReadOverrides 文件不存在：返回空 map 而不是 nil", func(t *testing.T) {
		m, err := ReadOverrides(missing)
		if err != nil {
			t.Fatalf("覆盖文件不存在时不应报错: %v", err)
		}
		if m == nil {
			t.Fatal("ReadOverrides 应返回非 nil 的空 map")
		}
		mergeMatrixWantEqual(t, "覆盖内容", len(m), 0)
	})

	t.Run("ReadOverrides 文件存在但为空：返回空 map", func(t *testing.T) {
		empty := mergeMatrixWrite(t, dir, "empty-overrides.yaml", "# 只有注释\n")
		m, err := ReadOverrides(empty)
		if err != nil {
			t.Fatalf("空覆盖文件不应报错: %v", err)
		}
		if m == nil {
			t.Fatal("ReadOverrides 应返回非 nil 的空 map")
		}
		mergeMatrixWantEqual(t, "覆盖内容", len(m), 0)
	})

	t.Run("覆盖文件存在但为空：加载等价于只读基线", func(t *testing.T) {
		empty := mergeMatrixWrite(t, dir, "empty-overrides-2.yaml", "# 只有注释\n")
		cfg, err := LoadLayeredMulti([]string{basePath}, nil, empty)
		if err != nil {
			t.Fatalf("空覆盖文件不应报错: %v", err)
		}
		mergeMatrixWantEqual(t, "routing.alpha（基线值）", cfg.Routing.Alpha, 0.3)
	})

	t.Run("覆盖路径是目录：读取失败要报错，不能当成「没有覆盖」", func(t *testing.T) {
		_, err := LoadLayeredMulti([]string{basePath}, nil, dir)
		if err == nil {
			t.Fatal("覆盖路径是目录时应报错")
		}
		if !strings.Contains(err.Error(), "读取 overrides") {
			t.Errorf("错误信息应说明是读取 overrides 失败，实际: %v", err)
		}
	})

	t.Run("基线文件缺失：报错", func(t *testing.T) {
		_, err := LoadLayeredMulti([]string{filepath.Join(dir, "no-such-config.yaml")}, nil, "")
		if err == nil {
			t.Fatal("基线文件缺失时应报错")
		}
		if !strings.Contains(err.Error(), "读取配置") {
			t.Errorf("错误信息应说明是读取配置失败，实际: %v", err)
		}
	})

	t.Run("上游文件缺失：报错而不是静默忽略", func(t *testing.T) {
		_, err := LoadLayeredMulti([]string{basePath}, []string{filepath.Join(dir, "no-such-upstream.yaml")}, "")
		if err == nil {
			t.Fatal("上游文件缺失时应报错")
		}
		if !strings.Contains(err.Error(), "读取上游配置") {
			t.Errorf("错误信息应说明是读取上游配置失败，实际: %v", err)
		}
	})
}

// 用例 8：非法 YAML / 字段名写错时的报错信息。
func TestMergeMatrixErrorMessages(t *testing.T) {
	mergeMatrixRunCases(t, []mergeMatrixCase{
		{
			name: "覆盖文件是非法 YAML：报错并点名 overrides 文件",
			overrides: `
routing:
  mode: [未闭合
`,
			wantErr: []string{"合并 overrides", "overrides.yaml", "yaml:"},
		},
		{
			name: "基线是非法 YAML：报错并点名基线文件",
			base: `
server:
  addr: [未闭合
`,
			wantErr: []string{"config.yaml", "解析 YAML"},
		},
		{
			name: "覆盖里字段名写错：报错点名写错的字段与所属结构",
			overrides: `
routing:
  modd: strong_only
`,
			wantErr: []string{"modd", "not found in type", "RoutingConfig"},
		},
		{
			name: "基线里顶层段名写错：报错点名写错的段",
			base: mergeMatrixBase + `
bogus_section:
  a: 1
`,
			wantErr: []string{"bogus_section", "not found in type", "config.Config"},
		},
		{
			name: "上游里字段名写错：报错点名上游文件与写错的字段",
			upstream: `
providers:
  deepseek:
    base_urll: "https://upstream.example.com"
`,
			wantErr: []string{"上游配置", "upstream.yaml", "base_urll", "not found in type"},
		},
		{
			name: "上游里写了非上游段：报错点名该段",
			upstream: `
server:
  addr: "127.0.0.1:10007"
`,
			wantErr: []string{"上游配置", "含非上游段", "server"},
		},
		{
			name: "覆盖文件顶层是数组：报错说明无法合并",
			overrides: `
- a
- b
`,
			wantErr: []string{"合并 overrides", "!!seq"},
		},
		{
			name: "覆盖把 models 数组写成映射：报错说明类型不匹配，而不是产出坏配置",
			overrides: `
models:
  0:
    id: base-light
`,
			wantErr: []string{"解析 YAML", "!!map", "ModelConfig"},
		},
		{
			name: "覆盖文件有重复键：报错点名重复的键",
			overrides: `
routing:
  alpha: 0.1
  alpha: 0.2
`,
			wantErr: []string{"合并 overrides", "already defined", "alpha"},
		},
		{
			name: "覆盖里时长写错：报错点名无法解析的时长",
			overrides: `
server:
  read_timeout: abc
`,
			wantErr: []string{"无法解析时长", "abc"},
		},
		{
			name: "覆盖里数值类型不对：报错说明类型不匹配",
			overrides: `
routing:
  alpha: "abc"
`,
			wantErr: []string{"解析 YAML", "float64"},
		},
		{
			name: "覆盖里引用了不存在的模型：合并后的完整校验报错",
			overrides: `
model_aliases:
  broken: no-such-model
`,
			wantErr: []string{"model_aliases.broken", "no-such-model"},
		},
	})
}

// 合并结果混入上游/覆盖层后，解析与校验错误不能甩锅给基线文件。
func TestMergeMatrixErrorAttributionNotBlamingBase(t *testing.T) {
	mergeMatrixRunCases(t, []mergeMatrixCase{
		{
			name: "覆盖里字段写错：错误信息不提 config.yaml，而是说明合并后的配置",
			overrides: `
routing:
  modd: strong_only
`,
			wantErr: []string{"合并后的配置", "modd"},
		},
		{
			name: "上游里字段写错：错误信息点名上游文件（不含基线文件名）",
			upstream: `
providers:
  deepseek:
    base_urll: x
`,
			wantErr: []string{"上游配置", "upstream.yaml", "base_urll"},
		},
	})
}
