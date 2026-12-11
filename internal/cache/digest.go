package cache

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash"
	"math"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// 请求摘要：把「整请求规范化成 JSON 再 sha256」改成「边走边喂哈希」。
//
// 之前的做法是为缓存键、前缀哈希与前缀追踪各序列化一次完整请求：
// 30k 字的中文会话要序列化 1.2 MB 的 JSON，一次 35ms、5 MB 分配，
// 三个用途合计约 90ms 纯 CPU——比很多请求的上游耗时还长。
//
// 改成流式摘要后，内容以「长度前缀 + 内容」的形式直接喂进 sha256：
// 不再产生中间 JSON 缓冲，分配几乎为零。
//
// 长度前缀保证无歧义：("ab","c") 与 ("a","bc") 不会撞在一起
// （分隔符拼接会撞，长度前缀不会）。
//
// 覆盖的字段与原来的 canonicalPayload 一一对应：
//   - 缓存键：身份（client、agent、quality、pin）+ 协议 + 模型 + 内容 + 生成参数
//   - 前缀哈希：协议 + 模型 + 内容（不含身份与生成参数）

// digest 是长度前缀的流式摘要器。
type digest struct {
	h hash.Hash
}

func newDigest() *digest { return &digest{h: sha256.New()} }

// str 写入一个字符串。
func (d *digest) str(s string) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(len(s)))
	d.h.Write(b[:])
	d.h.Write([]byte(s))
}

// bytes 写入一段字节。
func (d *digest) bytes(b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	d.h.Write(n[:])
	d.h.Write(b)
}

// num 写入一个整数。
func (d *digest) num(v int) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v))
	d.h.Write(b[:])
}

// boolean 写入一个布尔值。
func (d *digest) boolean(v bool) {
	if v {
		d.h.Write([]byte{1})
		return
	}
	d.h.Write([]byte{0})
}

// float 写入一个浮点数（按位表示，避免格式化差异）。
func (d *digest) float(v float64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], math.Float64bits(v))
	d.h.Write(b[:])
}

// sum 返回十六进制摘要。
func (d *digest) sum() string {
	return hex.EncodeToString(d.h.Sum(nil))
}

// digestPart 写入一个内容片段。
//
// 与 canonPart 覆盖同样的字段：thinking 的文本要计入（会作为 reasoning_content
// 转发上游），signature 不计入（不转发），cache_control 不计入（不转发）。
func digestPart(d *digest, p ir.Part) {
	d.str(p.Kind)
	d.str(p.Text)
	d.str(p.MediaType)
	d.str(p.URL)
	d.str(p.ToolCallID)
	d.str(p.ToolName)
	// 图片等二进制内容直接按字节摘要（原来是先算 sha256 再把十六进制串写进 JSON，
	// 等价但多了一次哈希与一次分配）。
	if len(p.Data) > 0 {
		d.bytes(p.Data)
	} else {
		d.bytes(nil)
	}
	if len(p.Input) > 0 {
		d.bytes(canonicalJSONBytes(p.Input))
	} else {
		d.bytes(nil)
	}
	if len(p.Output) > 0 {
		d.bytes(canonicalJSONBytes(p.Output))
	} else {
		d.bytes(nil)
	}
}

// digestRequest 按规范化结构计算请求摘要。
//
// withParams、withIdentity 的含义与 canonicalRequest 一致。
func digestRequest(clientID, agent string, req *ir.Request, withParams, withIdentity bool) string {
	d := newDigest()
	d.str(req.Protocol)
	d.str(req.ClientModel)
	d.str(req.Model)
	if withIdentity {
		d.str(clientID)
		d.str(agent)
		d.str(req.Hints.Quality)
		if req.Pin != nil {
			d.str(req.Pin.Provider + "/" + req.Pin.Model)
		} else {
			d.str("")
		}
	}

	d.num(len(req.System))
	for _, p := range req.System {
		digestPart(d, p)
	}

	d.num(len(req.Messages))
	for _, m := range req.Messages {
		d.str(string(m.Role))
		d.str(m.Name)
		d.num(len(m.Parts))
		for _, p := range m.Parts {
			digestPart(d, p)
		}
	}

	d.num(len(req.Tools))
	for _, t := range req.Tools {
		d.str(t.Name)
		d.str(t.Description)
		d.bytes(canonicalJSONBytes(t.Parameters))
	}

	if withParams {
		if req.Params.Temperature != nil {
			d.boolean(true)
			d.float(*req.Params.Temperature)
		} else {
			d.boolean(false)
		}
		if req.Params.TopP != nil {
			d.boolean(true)
			d.float(*req.Params.TopP)
		} else {
			d.boolean(false)
		}
		d.num(req.Params.MaxOutputTokens)
		d.str(req.Params.ReasoningEffort)
		d.str(req.Params.ThinkingType)
		d.num(req.Params.ThinkingBudget)
		d.num(len(req.Params.StopSequences))
		for _, s := range req.Params.StopSequences {
			d.str(s)
		}
		d.boolean(req.Params.JSONMode)
	}
	return d.sum()
}

// canonicalJSONBytes 把 JSON 解析为通用结构后重新序列化，消除 key 顺序与空白差异。
//
// 与 canonicalJSON 语义相同，只是直接给字节，省掉一次接口装箱。
func canonicalJSONBytes(raw []byte) []byte {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	data, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return data
}
