#!/usr/bin/env bash
# 本地交叉编译各平台二进制并打包到 dist/，与 goreleaser 产物命名保持一致。
# 供 Gitee 发行版附件上传（scripts/release-gitee.sh）使用；
# GitHub Release 由 .github/workflows/release.yml 在云端用 goreleaser 构建。
#
# 用法：scripts/build-dist.sh v0.7.0
#
# 纯 Go（modernc.org/sqlite，无 CGO），因此 CGO_ENABLED=0 即可静态交叉编译。

set -euo pipefail

TAG="${1:-}"
if [[ -z "$TAG" ]]; then
  echo "用法: $0 <tag，如 v0.7.0>" >&2
  exit 1
fi
VERSION="${TAG#v}"
DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

LDFLAGS="-s -w -X main.version=${VERSION} -X main.buildTime=${DATE}"
OUT="dist"
OUT_ABS="$(pwd)/$OUT"
rm -rf "$OUT"
mkdir -p "$OUT"

# 平台矩阵：与 .goreleaser.yaml 一致（Windows 仅 amd64）。
targets=(
  "linux amd64"
  "linux arm64"
  "darwin amd64"
  "darwin arm64"
  "windows amd64"
)

for t in "${targets[@]}"; do
  read -r goos goarch <<<"$t"
  ext=""
  [[ "$goos" == "windows" ]] && ext=".exe"
  name="llmgw${ext}"
  echo "编译 ${goos}/${goarch} ..."
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
    go build -trimpath -ldflags "$LDFLAGS" -o "$OUT/$name" ./cmd/llmgw

  base="llmgw_${VERSION}_${goos}_${goarch}"
  work="$(mktemp -d)"
  mkdir -p "$work/$base"
  mv "$OUT/$name" "$work/$base/$name"
  cp README.md LICENSE "$work/$base/"
  cp configs/config.example.yaml "$work/$base/"
  # 带上 Debian 部署包：下载发行版压缩包就能直接跑 install.sh 装系统级服务。
  mkdir -p "$work/$base/deploy/debian"
  cp deploy/debian/config.yaml deploy/debian/upstream.yaml \
     deploy/debian/upstream-siliconflow.yaml \
     deploy/debian/install.sh deploy/debian/llmgw.service \
     deploy/debian/llmgw-update deploy/debian/llmgw-fetch \
     deploy/debian/llmgw.env \
     deploy/debian/migrate-from-user.sh deploy/debian/README.md \
     "$work/$base/deploy/debian/"
  if [[ "$goos" == "windows" ]]; then
    # 用 python3 标准库打包，避免依赖外部 zip 命令。
    python3 -I -c 'import os,sys,zipfile
work, out, base = sys.argv[1], sys.argv[2], sys.argv[3]
with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as z:
    for root, _, files in os.walk(os.path.join(work, base)):
        for f in files:
            p = os.path.join(root, f)
            z.write(p, os.path.relpath(p, work))' "$work" "$OUT_ABS/$base.zip" "$base"
  else
    (cd "$work" && tar -czf "$OUT_ABS/$base.tar.gz" "$base")
  fi
  rm -rf "$work"
done

# 生成校验和文件（与 goreleaser 命名一致）。
(cd "$OUT" && sha256sum ./*.tar.gz ./*.zip > "llmgw_${VERSION}_checksums.txt")

echo
echo "产物已输出到 $OUT/："
ls -1 "$OUT"
