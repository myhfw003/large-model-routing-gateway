package ir

import (
	"encoding/json"
	"testing"
)

// TopLevelKeys 必须与完整解析给出的顶层键一致，
// 否则「未知字段被吸收」的判断会与实际解析结果对不上。
func TestTopLevelKeysMatchesJSON(t *testing.T) {
	cases := []string{
		`{}`,
		`{"model":"auto"}`,
		`{"model":"auto","messages":[{"role":"user","content":"你好"}],"stream":true}`,
		`{"a":{"b":{"c":[1,2,{"d":"e"}]}},"x":null,"y":true,"z":-1.5e+3}`,
		`{"text":"含有 } 和 ] 的字符串","n":[1,2,3]}`,
		`{"esc":"引号\"与反斜杠\\与换行\n"}`,
		`{"unicode":"键"}`,
	}
	for _, body := range cases {
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatalf("参考解析失败 %s: %v", body, err)
		}
		got, err := TopLevelKeys([]byte(body))
		if err != nil {
			t.Fatalf("TopLevelKeys(%s) 报错: %v", body, err)
		}
		if len(got) != len(m) {
			t.Fatalf("TopLevelKeys(%s) = %v，参考解析有 %d 个键", body, got, len(m))
		}
		seen := map[string]bool{}
		for _, k := range got {
			seen[k] = true
		}
		for k := range m {
			if !seen[k] {
				t.Errorf("TopLevelKeys(%s) 少了键 %q", body, k)
			}
		}
	}
}

func TestTopLevelKeysRejectsNonObject(t *testing.T) {
	for _, body := range []string{`[1,2]`, `"str"`, `123`, `{`, `{"a"}`, `{"a":}`} {
		if _, err := TopLevelKeys([]byte(body)); err == nil {
			t.Errorf("TopLevelKeys(%q) 应当报错", body)
		}
	}
}
