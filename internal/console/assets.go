package console

import "embed"

// assetFS 是随二进制交付的管理端静态资源（不引外部 CDN）。
//
//go:embed assets
var assetFS embed.FS
