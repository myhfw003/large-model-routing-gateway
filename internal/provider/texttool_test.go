package provider

import (
	"encoding/json"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// editToolSchema 是 Claude Code 的 Edit 工具声明（节选，字段类型一致）。
const editToolSchema = `{"type":"object","properties":{
	"file_path":{"type":"string"},
	"old_string":{"type":"string"},
	"new_string":{"type":"string"},
	"replace_all":{"type":"boolean"}}}`

func editTools() []ir.Tool {
	return []ir.Tool{{
		Name:        "Edit",
		Description: "Performs exact string replacements in files.",
		Parameters:  json.RawMessage(editToolSchema),
	}}
}

// 2026-12-15 实测的三段原文（Claude Code 会话记录里取出来的）。
//
// 每段都是 MiniMax 把工具调用写成正文文本的形态：元素之间夹着带零宽空格
// 的特殊标记，参数名当标签用，收尾标签还和开标签对不上。
const zw = "​"

func sampleEngine() string {
	return "]<]" + zw + "minimax[>[<invoke name=\"Edit\">]<]" + zw + "minimax[>[<replace_all>false]<]" + zw +
		"minimax[>[</file_path>/home/wooz/myGitProjects/simulation-equipment-platform/src/SimYard.Core/Engine/SimulationEngine.cs]<]" +
		zw + "minimax[>[</file_path>]<]" + zw + "minimax[>[<old_string>    private void ApplyFaults(string componentId, string tagName, double value, ref TagQuality quality, out bool frozen)]<]" +
		zw + "minimax[>[</old_string>]<]" + zw + "minimax[>[<new_string>    private void ApplyFaults(string componentId, string tagName, ref double value, ref TagQuality quality, out bool frozen)]<]" +
		zw + "minimax[>[</new_string>]<]" + zw + "minimax[>["
}

func sampleRunInstance() string {
	return "]<]" + zw + "minimax[>[<invoke name=\"Edit\">]<]" + zw + "minimax[>[<replace_all>false]<]" + zw +
		"minimax[>[</file_path>/home/wooz/myGitProjects/simulation-equipment-platform/src/SimYard.Host/Simulation/RunInstance.cs]<]" +
		zw + "minimax[>[</file_path>]<]" + zw + "minimax[>[<old_string>    private readonly Action<RunInstance> _release;]<]" + zw +
		"minimax[>[</old_string>]<]" + zw + "minimax[>[<new_string>    private readonly Func<RunInstance, Task> _release;]<]" + zw +
		"minimax[>[</new_string>]<]" + zw + "minimax[>["
}

func sampleTags() string {
	return "]<]" + zw + "minimax[>[<invoke name=\"Edit\">]<]" + zw + "minimax[>[<replace_all>false]<]" + zw +
		"minimax[>[</file_path>/home/wooz/myGitProjects/simulation-equipment-platform/src/SimYard.Core/Tags.cs]<]" +
		zw + "minimax[>[</file_path>]<]" + zw + "minimax[>[<old_string>    /// <summary>该点位是否为质量镜像点。</summary>\n" +
		"    public bool IsQualityMirror => EffectiveSemantic == TagSemantic.Quality;\n]<]" + zw +
		"minimax[>[</old_string>]<]" + zw + "minimax[>[<new_string>    /// <summary>该点位是否为质量镜像点。</summary>\n" +
		"    public bool IsQualityMirror => EffectiveSemantic == TagSemantic.Quality;\n\n    public string? QualityMirrorOf { get; init; }\n]<]" + zw +
		"minimax[>[</new_string>]<]" + zw + "minimax" + ">["
}

// TestParseToolCallText 验证文本形态工具调用的解析。
//
// 关键点：模型写得很随意——参数名当标签用、收尾标签和开标签对不上、
// 有的参数连开标签都没有（值直接夹在两个收尾标签之间）。
// 解析要能把这些都还原出来，参数值还得去掉夹在中间的标记。
func TestParseToolCallText(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		wantFP  string
		wantOld string
		wantNew string
	}{
		{
			name:    "SimulationEngine.cs",
			text:    sampleEngine(),
			wantFP:  "/home/wooz/myGitProjects/simulation-equipment-platform/src/SimYard.Core/Engine/SimulationEngine.cs",
			wantOld: "    private void ApplyFaults(string componentId, string tagName, double value, ref TagQuality quality, out bool frozen)",
			wantNew: "    private void ApplyFaults(string componentId, string tagName, ref double value, ref TagQuality quality, out bool frozen)",
		},
		{
			name:    "RunInstance.cs",
			text:    sampleRunInstance(),
			wantFP:  "/home/wooz/myGitProjects/simulation-equipment-platform/src/SimYard.Host/Simulation/RunInstance.cs",
			wantOld: "    private readonly Action<RunInstance> _release;",
			wantNew: "    private readonly Func<RunInstance, Task> _release;",
		},
		{
			name:    "Tags.cs",
			text:    sampleTags(),
			wantFP:  "/home/wooz/myGitProjects/simulation-equipment-platform/src/SimYard.Core/Tags.cs",
			wantOld: "    /// <summary>该点位是否为质量镜像点。</summary>\n    public bool IsQualityMirror => EffectiveSemantic == TagSemantic.Quality;\n",
			wantNew: "    /// <summary>该点位是否为质量镜像点。</summary>\n    public bool IsQualityMirror => EffectiveSemantic == TagSemantic.Quality;\n\n    public string? QualityMirrorOf { get; init; }\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			name, args, ok := parseToolCallText(tc.text, editTools())
			if !ok {
				t.Fatal("应解析出工具调用")
			}
			if name != "Edit" {
				t.Errorf("工具名 = %q，期望 Edit", name)
			}
			if got := args["file_path"]; got != tc.wantFP {
				t.Errorf("file_path = %q，期望 %q", got, tc.wantFP)
			}
			if got := args["old_string"]; got != tc.wantOld {
				t.Errorf("old_string = %q，期望 %q", got, tc.wantOld)
			}
			if got := args["new_string"]; got != tc.wantNew {
				t.Errorf("new_string = %q，期望 %q", got, tc.wantNew)
			}
			if got, ok := args["replace_all"].(bool); !ok || got {
				t.Errorf("replace_all = %v，期望布尔 false", args["replace_all"])
			}
		})
	}
}

// TestParseToolCallTextRejects 普通文本不能被误判成工具调用。
func TestParseToolCallTextRejects(t *testing.T) {
	if _, _, ok := parseToolCallText("我先看一下这个文件再改。", editTools()); ok {
		t.Error("普通文本不应被解析成工具调用")
	}
	if _, _, ok := parseToolCallText("<invoke name=\"NotDeclared\">x</invoke>", editTools()); ok {
		t.Error("未声明的工具不应被转换")
	}
	if looksLikeToolCallText("普通文本") {
		t.Error("普通文本不应被识别为文本形态工具调用")
	}
	if !looksLikeToolCallText("<invoke name=\"Edit\">") {
		t.Error("工具名标签应被识别")
	}
}
