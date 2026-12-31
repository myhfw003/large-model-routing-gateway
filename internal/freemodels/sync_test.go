package freemodels

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

const sampleModels = `{
  "object": "list",
  "data": [
    {"id":"iceman-contributor-free","type":"chat",
     "cost":{"text":{"input":{"price":0},"output":{"price":0}}},
     "limit":{"context":1048576,"output":131072},
     "capabilities":{"tools":{"supported":true},"reasoning":{"supported":true}},
     "modalities":{"input":["text"],"output":["text"]},
     "go":{"monthly_usage":null}},
    {"id":"beam-contributor","type":"chat",
     "cost":{"text":{"input":{"price":0},"output":{"price":0}}},
     "limit":{"context":1048576,"output":8192},
     "capabilities":{"tools":{"supported":true},"structured_output":true},
     "modalities":{"input":["text","image"],"output":["text"]}},
    {"id":"paid-model","type":"chat",
     "cost":{"text":{"input":{"price":1.5},"output":{"price":6}}},
     "limit":{"context":100000,"output":8192},
     "capabilities":{"tools":{"supported":true}}},
    {"id":"unknown-price","type":"chat","limit":{"context":1000}},
    {"id":"embed-model","type":"embedding",
     "cost":{"text":{"input":{"price":0},"output":{"price":0}}}}
  ]
}`

func TestParseFreeModels(t *testing.T) {
	src := config.FreeModelSource{
		Provider: "opencode", Tier: config.TierLight, Quality: 0.8, Priority: 1,
		Capabilities: []string{"reasoning"},
	}
	models, err := ParseFreeModels(src, []byte(sampleModels))
	if err != nil {
		t.Fatalf("ParseFreeModels: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("免费模型数 = %d，期望 2: %+v", len(models), models)
	}
	if models[0].ID != "beam-contributor" || models[1].ID != "iceman-contributor-free" {
		t.Errorf("模型 ID 排序不符: %s, %s", models[0].ID, models[1].ID)
	}
	b := models[0]
	if b.Provider != "opencode" || b.Plan != "" || b.Tier != config.TierLight || b.Quality != 0.8 || b.Priority != 1 {
		t.Errorf("映射字段不符: %+v", b)
	}
	if b.ContextLimit != 1048576 || b.MaxOutput != 8192 {
		t.Errorf("上下文/输出上限不符: %+v", b)
	}
	for _, c := range []string{"tools", "json", "vision", "reasoning"} {
		if !b.HasCapability(c) {
			t.Errorf("beam-contributor 缺少能力 %s: %v", c, b.Capabilities)
		}
	}
	if models[1].HasCapability("vision") {
		t.Errorf("纯文本模型不应带 vision: %v", models[1].Capabilities)
	}
}

func TestSyncerTickUpdatesAndKeepsOnError(t *testing.T) {
	var calls int
	var fail, empty bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		if fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if empty {
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
			return
		}
		_, _ = w.Write([]byte(sampleModels))
	}))
	defer srv.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"opencode": {APIKeyEnv: "OC_KEY"},
		},
		FreeModels: config.FreeModelsConfig{
			Sources: []config.FreeModelSource{{
				Provider: "opencode", ModelsURL: srv.URL,
				Interval: config.Duration(time.Hour),
				Tier:     config.TierLight, Quality: 0.8, Priority: 1,
			}},
		},
	}
	store := config.NewStore(cfg)
	now := time.Now()
	syncer := New(store, func(k string) string {
		if k == "OC_KEY" {
			return "test-key"
		}
		return ""
	}, srv.Client())
	syncer.now = func() time.Time { return now }
	syncer.logf = func(string, ...any) {}

	syncer.Tick(context.Background())
	eff := store.Get()
	if len(eff.Models) != 2 {
		t.Fatalf("首次同步后模型数 = %d，期望 2: %+v", len(eff.Models), eff.Models)
	}

	// 未到间隔不重复拉取。
	syncer.Tick(context.Background())
	if calls != 1 {
		t.Errorf("未到间隔却再次拉取，calls=%d", calls)
	}

	// 到间隔后拉取失败：保留上次的免费模型，不清空。
	now = now.Add(2 * time.Hour)
	fail = true
	syncer.Tick(context.Background())
	if got := len(store.Get().Models); got != 2 {
		t.Errorf("拉取失败后模型数 = %d，期望保留 2 个", got)
	}

	// 失败后 5 分钟重试成功，且名单变化（空）→ 清空动态模型。
	fail = false
	empty = true
	now = now.Add(6 * time.Minute)
	syncer.Tick(context.Background())
	if got := len(store.Get().Models); got != 0 {
		t.Errorf("名单清空后动态模型应清除，实际 %d 个", got)
	}
	if calls < 3 {
		t.Errorf("重试未发生，calls=%d", calls)
	}
}

func TestParseFreeModelsRejectsBadJSON(t *testing.T) {
	if _, err := ParseFreeModels(config.FreeModelSource{Provider: "opencode"}, []byte("<html>")); err == nil || !strings.Contains(err.Error(), "解析") {
		t.Errorf("非法响应应报解析错误，实际: %v", err)
	}
}

// 地区受限的免费模型不纳入；需要训练授权的默认不纳入，显式 allow_training 才纳入。
func TestParseFreeModelsRespectsRegionAndTraining(t *testing.T) {
	body := `{"data":[
	  {"id":"plain-free","type":"chat","cost":{"text":{"input":{"price":0},"output":{"price":0}}},"limit":{"context":1000,"output":100}},
	  {"id":"training-free","type":"chat","cost":{"text":{"input":{"price":0},"output":{"price":0}}},"limit":{"context":1000,"output":100},"go":{"training":true,"limited_regions":false}},
	  {"id":"region-free","type":"chat","cost":{"text":{"input":{"price":0},"output":{"price":0}}},"limit":{"context":1000,"output":100},"go":{"training":false,"limited_regions":true}}
	]}`
	src := config.FreeModelSource{Provider: "opencode", Tier: config.TierLight, Quality: 0.8}
	models, err := ParseFreeModels(src, []byte(body))
	if err != nil {
		t.Fatalf("ParseFreeModels: %v", err)
	}
	if len(models) != 1 || models[0].ID != "plain-free" {
		t.Fatalf("应只保留 plain-free，实际 %+v", models)
	}
	src.AllowTraining = true
	models, err = ParseFreeModels(src, []byte(body))
	if err != nil {
		t.Fatalf("ParseFreeModels: %v", err)
	}
	if len(models) != 2 || models[0].ID != "plain-free" || models[1].ID != "training-free" {
		t.Fatalf("allow_training 后应保留 plain-free 与 training-free，实际 %+v", models)
	}
}
