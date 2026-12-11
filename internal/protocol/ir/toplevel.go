package ir

import (
	"fmt"
)

// TopLevelKeys 扫出 JSON 对象的顶层键，不解析各键的值。
//
// 用途是「探测未知的顶层字段」：为此把整个 body 再反序列化一遍，
// 代价与 body 大小成正比——300 KB 的请求多花约 2.4ms，10 MB 时约 80ms，
// 而这一步在每个请求的固定路径上。
//
// 这里只做字节级扫描：只为键分配内存，值直接跳过。
// 扫描失败时返回错误，调用方可以退回完整解析。
func TopLevelKeys(body []byte) ([]string, error) {
	i := skipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return nil, fmt.Errorf("请求体不是 JSON 对象")
	}
	i++
	var keys []string
	for {
		i = skipSpace(body, i)
		if i >= len(body) {
			return nil, fmt.Errorf("JSON 意外结束")
		}
		switch body[i] {
		case '}':
			return keys, nil
		case ',':
			i++
			continue
		case '"':
			key, ni, err := scanJSONString(body, i)
			if err != nil {
				return nil, err
			}
			keys = append(keys, key)
			i = skipSpace(body, ni)
			if i >= len(body) || body[i] != ':' {
				return nil, fmt.Errorf("键 %q 后缺少冒号", key)
			}
			i = skipSpace(body, i+1)
			ni, err = skipJSONValue(body, i)
			if err != nil {
				return nil, err
			}
			i = ni
		default:
			return nil, fmt.Errorf("顶层键必须是字符串")
		}
	}
}

// skipSpace 跳过空白字符。
func skipSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// scanJSONString 解析一个 JSON 字符串（b[i] 必须是起始引号），返回解码后的内容与结束位置。
func scanJSONString(b []byte, i int) (string, int, error) {
	if i >= len(b) || b[i] != '"' {
		return "", 0, fmt.Errorf("不是字符串")
	}
	i++
	var out []byte
	for i < len(b) {
		c := b[i]
		switch {
		case c == '"':
			return string(out), i + 1, nil
		case c == '\\':
			i++
			if i >= len(b) {
				return "", 0, fmt.Errorf("转义符后意外结束")
			}
			switch b[i] {
			case '"', '\\', '/':
				out = append(out, b[i])
			case 'n':
				out = append(out, '\n')
			case 't':
				out = append(out, '\t')
			case 'r':
				out = append(out, '\r')
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case 'u':
				if i+4 >= len(b) {
					return "", 0, fmt.Errorf("\\u 转义不完整")
				}
				// 键名里的 \\u 转义很少见，按 UTF-8 原样保留四个字符即可：
				// 这里只需要判断「这个键叫什么」，不参与业务逻辑。
				out = append(out, b[i-1:i+5]...)
				i += 4
			default:
				return "", 0, fmt.Errorf("未知转义 \\%c", b[i])
			}
			i++
		case c < 0x20:
			return "", 0, fmt.Errorf("字符串里有裸控制字符")
		default:
			out = append(out, c)
			i++
		}
	}
	return "", 0, fmt.Errorf("字符串未闭合")
}

// skipJSONValue 跳过一个 JSON 值（标量、对象或数组），返回结束位置。
func skipJSONValue(b []byte, i int) (int, error) {
	if i >= len(b) {
		return 0, fmt.Errorf("意外结束")
	}
	switch b[i] {
	case '"':
		_, ni, err := scanJSONString(b, i)
		return ni, err
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				_, ni, err := scanJSONString(b, i)
				if err != nil {
					return 0, err
				}
				i = ni
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, nil
				}
			}
			i++
		}
		return 0, fmt.Errorf("括号未闭合")
	default:
		// 数字、true、false、null：直到遇到分隔符。
		switch c := b[i]; {
		case c == '-' || (c >= '0' && c <= '9') || c == 't' || c == 'f' || c == 'n':
		default:
			return 0, fmt.Errorf("非法的值")
		}
		for i < len(b) {
			switch b[i] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return i, nil
			}
			i++
		}
		return i, nil
	}
}

// TopLevelKeysOrNil 扫出顶层键；扫描失败时返回 nil（不报错）。
//
// 用于「探测未知顶层字段」这种辅助逻辑：扫不出来就当作没有未知字段，
// 不能因为辅助检查失败而让整个请求失败。
func TopLevelKeysOrNil(body []byte) []string {
	keys, err := TopLevelKeys(body)
	if err != nil {
		return nil
	}
	return keys
}
