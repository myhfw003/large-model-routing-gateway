#!/usr/bin/env bash
# 发布到码云 Gitee：在已推送的 tag 上创建发行版（Release）并上传各平台二进制附件。
#
# 用法：
#   GITEE_TOKEN=<私人令牌> scripts/release-gitee.sh v0.7.0
#
# 前置条件：
#   1. tag 已推送到 Gitee（git push gitee v0.7.0）
#   2. 产物已构建：scripts/build-dist.sh v0.7.0   → dist/
#   3. GITEE_TOKEN 已设置（Gitee「设置 → 私人令牌」，需具备仓库读写权限）
#
# 可选环境变量：
#   GITEE_OWNER（默认从 git remote 解析）  GITEE_REPO（默认从 git remote 解析）
#   GITEE_API（默认 https://gitee.com/api/v5）
#
# 接口依据 Gitee Open API 5.4.93 官方 swagger（/api/v5/swagger_doc）：
#   POST /repos/{owner}/{repo}/releases                       创建发行版
#   POST /repos/{owner}/{repo}/releases/{release_id}/attach_files   上传附件

set -euo pipefail

TAG="${1:-}"
if [[ -z "$TAG" ]]; then
  echo "用法: GITEE_TOKEN=<令牌> $0 <tag，如 v0.7.0>" >&2
  exit 1
fi
if [[ -z "${GITEE_TOKEN:-}" ]]; then
  echo "错误: 环境变量 GITEE_TOKEN 未设置（Gitee「设置 → 私人令牌」生成）" >&2
  exit 1
fi

API="${GITEE_API:-https://gitee.com/api/v5}"

# 从 git remote（名为 gitee 或 origin）解析 owner/repo。
parse_slug() {
  local url
  url="$(git remote get-url "${1}" 2>/dev/null || true)"
  [[ -z "$url" ]] && return 1
  url="${url%.git}"
  if [[ "$url" =~ ^git@[^:]+:(.+)$ ]]; then
    echo "${BASH_REMATCH[1]}"
  elif [[ "$url" =~ ^https?://[^/]+/(.+)$ ]]; then
    echo "${BASH_REMATCH[1]}"
  else
    return 1
  fi
}

OWNER="${GITEE_OWNER:-}"
REPO="${GITEE_REPO:-}"
if [[ -z "$OWNER" || -z "$REPO" ]]; then
  slug="$(parse_slug gitee || parse_slug origin || true)"
  if [[ -z "$slug" || "$slug" != */* ]]; then
    echo "错误: 无法从 git remote 解析 owner/repo，请显式设置 GITEE_OWNER 与 GITEE_REPO" >&2
    exit 1
  fi
  OWNER="${OWNER:-${slug%%/*}}"
  REPO="${REPO:-${slug#*/}}"
fi

DIST_DIR="dist"
if [[ ! -d "$DIST_DIR" ]]; then
  echo "错误: 产物目录 $DIST_DIR 不存在，请先运行 scripts/build-dist.sh $TAG" >&2
  exit 1
fi

# 收集附件：各平台压缩包 + 校验和文件。
shopt -s nullglob
assets=("$DIST_DIR"/*.tar.gz "$DIST_DIR"/*.zip "$DIST_DIR"/*_checksums.txt)
shopt -u nullglob
if [[ ${#assets[@]} -eq 0 ]]; then
  echo "错误: $DIST_DIR 下没有找到产物（*.tar.gz / *.zip / *_checksums.txt）" >&2
  exit 1
fi

echo "目标仓库: $OWNER/$REPO  tag: $TAG  附件数: ${#assets[@]}"

# tag 必须已存在于远端，否则创建发行版会失败。
if ! curl -fsS -H "Authorization: token $GITEE_TOKEN" \
    "$API/repos/$OWNER/$REPO/releases/tags/$TAG" -o /dev/null 2>/dev/null; then
  if ! git ls-remote --exit-code --tags origin "refs/tags/$TAG" >/dev/null 2>&1; then
    echo "错误: tag $TAG 在远端不存在，请先执行: git push origin $TAG" >&2
    exit 1
  fi
fi

# 发行版说明：优先用该 tag 的提交信息，否则用一句默认文案。
BODY="$(git tag -l --format='%(contents)' "$TAG" 2>/dev/null || true)"
if [[ -z "${BODY// /}" ]]; then
  BODY="llmgw $TAG 发布。各平台二进制见下方附件，校验和见 *_checksums.txt。"
fi

# 从 Release JSON 中精确取顶层 id。
# 注意：不能用 sed 正则抓 "id"，响应里 author.id（账号 id）也匹配，
# 且 author 排在 id 之前，贪婪匹配会抓错导致上传附件 404。
json_id() {
  python3 -I -c 'import json,sys
try:
    d = json.load(sys.stdin)
except Exception:
    sys.exit(0)
v = d.get("id") if isinstance(d, dict) else None
if isinstance(v, int):
    print(v)' 2>/dev/null || true
}

# 若同名发行版已存在则复用，避免重复创建失败。
release_id="$(curl -fsS -H "Authorization: token $GITEE_TOKEN" \
  "$API/repos/$OWNER/$REPO/releases/tags/$TAG" 2>/dev/null | json_id || true)"

if [[ -z "$release_id" ]]; then
  echo "创建发行版 ..."
  resp="$(curl -fsS -X POST -H "Authorization: token $GITEE_TOKEN" \
    -H 'Content-Type: application/json' \
    -d "$(printf '{"tag_name":"%s","name":"%s","body":"%s","target_commitish":"master","prerelease":false}' \
      "$TAG" "$TAG" "$(printf '%s' "$BODY" | sed 's/\\/\\\\/g; s/"/\\"/g' | awk '{printf "%s\\n", $0}' | sed 's/\\n$//')")" \
    "$API/repos/$OWNER/$REPO/releases")"
  release_id="$(printf '%s' "$resp" | json_id)"
  if [[ -z "$release_id" ]]; then
    echo "错误: 创建发行版失败，响应: $resp" >&2
    exit 1
  fi
  echo "发行版已创建，id=$release_id"
else
  echo "发行版已存在（id=$release_id），仅上传附件"
fi

# 逐个上传附件。
for f in "${assets[@]}"; do
  name="$(basename "$f")"
  printf '上传 %s ... ' "$name"
  if curl -fsS -X POST -H "Authorization: token $GITEE_TOKEN" \
      -F "file=@$f" \
      "$API/repos/$OWNER/$REPO/releases/$release_id/attach_files" -o /dev/null; then
    echo "成功"
  else
    echo "失败" >&2
    exit 1
  fi
done

echo "完成: https://gitee.com/$OWNER/$REPO/releases/tag/$TAG"
