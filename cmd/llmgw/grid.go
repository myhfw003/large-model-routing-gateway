package main

import (
	"fmt"
	"io"
	"strings"
)

// printGrid 以框线字符输出带网格的表格，供 `llmgw usage` 使用。
//
// 列宽按终端显示宽度自动计算（东亚全角字符按 2 宽计），
// footer 非空时在它上方多画一条分隔线，用于「合计」行。
func printGrid(w io.Writer, header []string, rows [][]string, footer []string) {
	cols := len(header)
	widths := make([]int, cols)
	consider := func(cells []string) {
		for i := 0; i < cols && i < len(cells); i++ {
			if cw := displayWidth(cells[i]); cw > widths[i] {
				widths[i] = cw
			}
		}
	}
	consider(header)
	for _, r := range rows {
		consider(r)
	}
	if footer != nil {
		consider(footer)
	}

	border := func(left, mid, right string) {
		var b strings.Builder
		b.WriteString(left)
		for i, wd := range widths {
			b.WriteString(strings.Repeat("─", wd+2))
			if i < cols-1 {
				b.WriteString(mid)
			}
		}
		b.WriteString(right)
		fmt.Fprintln(w, b.String())
	}
	line := func(cells []string) {
		var b strings.Builder
		b.WriteString("│")
		for i := 0; i < cols; i++ {
			cell := ""
			if i < len(cells) {
				cell = cells[i]
			}
			b.WriteString(" ")
			b.WriteString(cell)
			b.WriteString(strings.Repeat(" ", widths[i]-displayWidth(cell)+1))
			b.WriteString("│")
		}
		fmt.Fprintln(w, b.String())
	}

	border("┌", "┬", "┐")
	line(header)
	border("├", "┼", "┤")
	for _, r := range rows {
		line(r)
	}
	if footer != nil {
		border("├", "┼", "┤")
		line(footer)
	}
	border("└", "┴", "┘")
}

// displayWidth 返回字符串的终端显示宽度：东亚全角字符按 2 计，其余按 1 计。
func displayWidth(s string) int {
	width := 0
	for _, r := range s {
		if isWideRune(r) {
			width += 2
		} else {
			width++
		}
	}
	return width
}

// isWideRune 判断是否为占两个终端格的东亚全角字符。
func isWideRune(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115F, // 谚文字母
		r >= 0x2E80 && r <= 0x303E,   // 中日韩部首与标点
		r >= 0x3041 && r <= 0x33FF,   // 假名、注音、CJK 兼容
		r >= 0x3400 && r <= 0x4DBF,   // CJK 扩展 A
		r >= 0x4E00 && r <= 0x9FFF,   // CJK 统一表意
		r >= 0xA000 && r <= 0xA4CF,   // 彝文
		r >= 0xAC00 && r <= 0xD7A3,   // 谚文音节
		r >= 0xF900 && r <= 0xFAFF,   // CJK 兼容表意
		r >= 0xFE30 && r <= 0xFE4F,   // CJK 兼容形式
		r >= 0xFF00 && r <= 0xFF60,   // 全角 ASCII
		r >= 0xFFE0 && r <= 0xFFE6,   // 全角符号
		r >= 0x20000 && r <= 0x3FFFD: // CJK 扩展 B 及以后
		return true
	}
	return false
}
