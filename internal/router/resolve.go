package router

import (
	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// 固定模型来源（§5.7），同时用于决策日志与可解释性。
const (
	PinSourceHeader  = "header"
	PinSourceRequest = "request"
	PinSourceAlias   = "alias"
	PinSourceAgent   = "agent"
	PinSourceClient  = "client"
	PinSourceGlobal  = "global"
)

// Resolution 是模型名解析的结果：请求级 pin 优先，其次是目标档位。
type Resolution struct {
	RequestedModel string  // 客户端原始模型名，响应 model 字段原样回写
	Target         string  // auto / auto:strong / auto:cheap / 模型 ID
	Pin            *ir.Pin // 非 nil 表示固定模型
	PinConflict    bool    // 请求头与请求体同时指定且不一致
}

// ResolveInput 是解析所需的全部输入。
type ResolveInput struct {
	HeaderModel string // X-GW-Model 请求头
	BodyModel   string // 请求体 model 字段
	AgentPin    string // agents.profiles[].pin
	ClientPin   string // server.api_keys[].pin
	PinOff      bool   // X-GW-Pin: off，跳过 Agent / Key / 全局 pin
}

// Resolve 按 §4.9 与 §5.7 的优先级解析模型名。
//
// 优先级（从高到低）：X-GW-Model > 请求体 provider/model > 别名 >
// Agent pin > 虚拟 Key pin > 全局 pin。全局 pin 默认不接管 auto:cheap。
func Resolve(cfg *config.Config, in ResolveInput) (Resolution, error) {
	bodyModel := in.BodyModel
	if bodyModel == "" {
		bodyModel = ir.AliasAuto
	}
	res := Resolution{RequestedModel: bodyModel}

	// 请求体：provider/model 或裸模型 ID 直接视为固定模型。
	target, bodyPin, err := resolveName(cfg, bodyModel, PinSourceRequest, 0)
	if err != nil {
		return res, err
	}
	res.Target, res.Pin = target, bodyPin

	// 请求头覆盖请求体。
	if in.HeaderModel != "" {
		provider, id, ok := config.ParseRef(in.HeaderModel)
		if !ok {
			return res, newError(CodeInvalidPin, "X-GW-Model 必须是 provider/model 形式，当前为 %q", in.HeaderModel)
		}
		if _, ok := cfg.Providers[provider]; !ok {
			return res, newError(CodeModelNotFound, "X-GW-Model 引用的厂商 %q 未配置", provider)
		}
		headerPin := &ir.Pin{Provider: provider, Model: id, Source: PinSourceHeader}
		if res.Pin != nil && (res.Pin.Provider != provider || res.Pin.Model != id) {
			res.PinConflict = true
		}
		res.Pin = headerPin
		res.Target = "" // 固定模型时不再使用档位目标
	}

	if res.Pin != nil {
		return res, nil
	}

	// 只有档位目标才套用持久 pin。
	if !isTierTarget(res.Target) {
		return res, nil
	}

	if !in.PinOff {
		for _, p := range []struct {
			ref    string
			source string
		}{
			{in.AgentPin, PinSourceAgent},
			{in.ClientPin, PinSourceClient},
		} {
			if p.ref == "" {
				continue
			}
			pin, err := pinFromRef(cfg, p.ref, p.source)
			if err != nil {
				return res, err
			}
			res.Pin = pin
			return res, nil
		}

		global := cfg.Routing.Pin.Model
		if global != "" && (res.Target != ir.AliasAutoCheap || cfg.Routing.Pin.ApplyToCheap) {
			pin, err := pinFromRef(cfg, global, PinSourceGlobal)
			if err != nil {
				return res, err
			}
			res.Pin = pin
		}
	}
	return res, nil
}

// resolveName 把客户端模型名解析为档位或固定模型。depth 用于防止别名环。
func resolveName(cfg *config.Config, name, source string, depth int) (string, *ir.Pin, error) {
	if depth > 8 {
		return "", nil, newError(CodeInvalidPin, "模型别名存在环或层级过深：%q", name)
	}
	// 1. provider/model
	if provider, id, ok := config.ParseRef(name); ok {
		if _, known := cfg.Providers[provider]; known {
			return "", &ir.Pin{Provider: provider, Model: id, Source: source}, nil
		}
		// provider 未配置：按未知模型处理，避免误伤 OpenRouter 风格的第三方名字（§4.9）。
	}

	// 2. 别名表
	if target, ok := cfg.ModelAliases[name]; ok {
		return resolveName(cfg, target, PinSourceAlias, depth+1)
	}

	// 3. 内置档位
	if isTierTarget(name) {
		return name, nil, nil
	}

	// 4. 裸模型 ID：全局唯一时等价于固定到其 provider。
	var found *config.ModelConfig
	for i := range cfg.Models {
		if cfg.Models[i].ID == name {
			if found != nil {
				return "", nil, newError(CodeModelNotFound,
					"模型名 %q 在多个厂商中重名，请使用 provider/model 形式", name)
			}
			found = &cfg.Models[i]
		}
	}
	if found != nil {
		return "", &ir.Pin{Provider: found.Provider, Model: found.ID, Source: source}, nil
	}

	// 5. 未知模型名
	switch cfg.Agents.UnknownModel {
	case config.UnknownReject:
		return "", nil, newError(CodeUnknownModel, "未知模型名 %q（agents.unknown_model=reject）", name)
	case config.UnknownPassthrough:
		return "", nil, newError(CodeUnknownModel,
			"未知模型名 %q：passthrough 需要显式 provider/model，裸名字无法确定上游", name)
	default:
		return ir.AliasAuto, nil, nil
	}
}

func pinFromRef(cfg *config.Config, ref, source string) (*ir.Pin, error) {
	provider, id, ok := config.ParseRef(ref)
	if !ok {
		return nil, newError(CodeInvalidPin, "pin %q 必须是 provider/model 形式", ref)
	}
	if _, ok := cfg.Providers[provider]; !ok {
		return nil, newError(CodeInvalidPin, "pin %q 引用的厂商未配置", ref)
	}
	return &ir.Pin{Provider: provider, Model: id, Source: source}, nil
}

func isTierTarget(s string) bool {
	switch s {
	case ir.AliasAuto, ir.AliasAutoStrong, ir.AliasAutoCheap:
		return true
	}
	return false
}
