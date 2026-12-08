package metrics

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yourorg/large-model-routing-gateway/internal/protocol/ir"
)

// dashboardPath 是随仓库交付的 Grafana 看板。
const dashboardPath = "../../deploy/grafana/llmgw-dashboard.json"

type dashboard struct {
	Panels []struct {
		Title   string `json:"title"`
		Targets []struct {
			Expr string `json:"expr"`
		} `json:"targets"`
	} `json:"panels"`
	Templating struct {
		List []struct {
			Name       string          `json:"name"`
			Definition string          `json:"definition"`
			Query      json.RawMessage `json:"query"`
		} `json:"list"`
	} `json:"templating"`
}

// dashboardQueries 返回看板里的全部 PromQL：面板查询与模板变量定义。
func dashboardQueries(t *testing.T, d dashboard) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, p := range d.Panels {
		for _, target := range p.Targets {
			if target.Expr == "" {
				t.Errorf("面板 %q 有空查询", p.Title)
				continue
			}
			out[p.Title] = target.Expr
		}
	}
	for _, v := range d.Templating.List {
		if v.Definition == "" {
			continue // 数据源变量没有查询
		}
		out["变量 "+v.Name] = v.Definition
	}
	if len(out) == 0 {
		t.Fatal("看板里没有任何查询")
	}
	return out
}

// registryLabels 实例化全部指标后返回「指标族名 -> 标签名集合」。
func registryLabels(t *testing.T, m *Metrics) map[string]map[string]bool {
	t.Helper()
	m.ObserveRequest("chat", "c", "a", "model-a", "strong", "ok", time.Second, time.Second)
	m.ObserveUsage("c", "model-a", ir.Usage{InputTokens: 1})
	m.ObserveCost("c", "model-a", "deepseek", 0.001)
	m.CacheHit("c", "chat")
	m.SetQuota("plan", 50)
	m.SetBreaker("model-a", false)
	m.ShadowSkipped("strong")
	m.ObserveShadow("c", "ok", "model-a", "model-b", 0.001, "deepseek")
	m.DeferredTask("queued")

	families, err := m.reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	out := make(map[string]map[string]bool, len(families))
	for _, f := range families {
		labels := map[string]bool{}
		for _, metric := range f.GetMetric() {
			for _, lp := range metric.GetLabel() {
				labels[lp.GetName()] = true
			}
		}
		out[f.GetName()] = labels
	}
	return out
}

var (
	selectorRe = regexp.MustCompile(`(llmgw_[a-z_]+)(?:\{([^}]*)\})?`)
	labelRe    = regexp.MustCompile(`([a-z_][a-z0-9_]*)\s*(?:=~|!~|!=|=)`)
	byRe       = regexp.MustCompile(`(?:by|without)\s*\(([^)]*)\)`)
)

func TestDashboardMatchesRegisteredMetrics(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(dashboardPath))
	if err != nil {
		t.Fatalf("读看板: %v", err)
	}
	var d dashboard
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatalf("看板不是合法 JSON: %v", err)
	}

	families := registryLabels(t, New())
	for name := range families {
		if !strings.HasPrefix(name, "llmgw_") {
			t.Errorf("注册了非 llmgw_ 前缀的指标 %q", name)
		}
	}

	referenced := map[string]bool{}
	for where, expr := range dashboardQueries(t, d) {
		if strings.Count(expr, "(") != strings.Count(expr, ")") ||
			strings.Count(expr, "{") != strings.Count(expr, "}") {
			t.Errorf("%s: 括号不配对: %s", where, expr)
		}
		for _, match := range selectorRe.FindAllStringSubmatch(expr, -1) {
			raw, body := match[1], match[2]
			name := strings.TrimSuffix(raw, "_bucket")
			labels, ok := families[name]
			if !ok {
				t.Errorf("%s: 引用了未注册的指标 %q", where, raw)
				continue
			}
			referenced[name] = true
			if strings.HasSuffix(raw, "_bucket") {
				// 直方图的 le 标签由暴露层逐桶添加，Gather() 返回的指标里没有它。
				labels = withLabel(labels, "le")
			}
			for _, lm := range labelRe.FindAllStringSubmatch(body, -1) {
				if !labels[lm[1]] {
					t.Errorf("%s: 指标 %s 没有标签 %q（现有: %v）", where, raw, lm[1], sortedKeys(labels))
				}
			}
		}
		for _, bm := range byRe.FindAllStringSubmatch(expr, -1) {
			for _, label := range strings.Split(bm[1], ",") {
				label = strings.TrimSpace(label)
				if label == "" {
					continue
				}
				// by 子句里的标签必须属于该查询涉及的某个指标。
				found := false
				for _, match := range selectorRe.FindAllStringSubmatch(expr, -1) {
					labels := families[strings.TrimSuffix(match[1], "_bucket")]
					if strings.HasSuffix(match[1], "_bucket") {
						labels = withLabel(labels, "le")
					}
					if labels[label] {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("%s: by (%s) 中的 %q 不属于查询里的任何指标", where, bm[1], label)
				}
			}
		}
	}

	// 反向检查：每个已注册指标都应出现在看板里，避免新增指标被遗忘。
	var missing []string
	for name := range families {
		if !referenced[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("以下指标未出现在看板中: %v", missing)
	}
}

func TestDashboardPanelsUnique(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(dashboardPath))
	if err != nil {
		t.Fatalf("读看板: %v", err)
	}
	var raw struct {
		Panels []struct {
			ID      int                      `json:"id"`
			Title   string                   `json:"title"`
			Type    string                   `json:"type"`
			GridPos struct{ X, Y, W, H int } `json:"gridPos"`
			Targets []struct {
				Expr   string `json:"expr"`
				RefID  string `json:"refId"`
				Legend string `json:"legendFormat"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("看板不是合法 JSON: %v", err)
	}
	ids := map[int]bool{}
	for _, p := range raw.Panels {
		if ids[p.ID] {
			t.Errorf("面板 ID 重复: %d", p.ID)
		}
		ids[p.ID] = true
		if p.Title == "" {
			t.Errorf("面板 %d 没有标题", p.ID)
		}
		if p.GridPos.W <= 0 || p.GridPos.H <= 0 {
			t.Errorf("面板 %q 的尺寸非法: %+v", p.Title, p.GridPos)
		}
		refs := map[string]bool{}
		for _, target := range p.Targets {
			if refs[target.RefID] {
				t.Errorf("面板 %q 的 refId 重复: %s", p.Title, target.RefID)
			}
			refs[target.RefID] = true
		}
	}
}

// 确认实例化后 Gather 能列出全部指标族（防止 Gather 行为变化导致上面的测试静默失效）。
func TestRegistryGatherListsFamilies(t *testing.T) {
	families := registryLabels(t, New())
	if len(families) < 10 {
		t.Fatalf("指标族数量 = %d，少于预期: %v", len(families), sortedFamilyNames(families))
	}
	var _ prometheus.Gatherer = New().reg
}

// withLabel 返回补上一个标签名的新集合，不修改入参。
func withLabel(labels map[string]bool, name string) map[string]bool {
	out := make(map[string]bool, len(labels)+1)
	for k, v := range labels {
		out[k] = v
	}
	out[name] = true
	return out
}

func sortedFamilyNames(m map[string]map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
