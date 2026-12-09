package webui

import "embed"

// assetFS 是随二进制交付的看板静态资源。
//
// 不引外部 CDN：网关常部署在无外网或内网环境，
// 页面拉不到外部脚本就白屏，比样式简陋严重得多。
//
//go:embed assets
var assetFS embed.FS
