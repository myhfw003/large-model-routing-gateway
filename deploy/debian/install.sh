#!/usr/bin/env bash
# llmgw 在 Debian 12/13 上的系统级安装脚本。
#
# 做四件事：建用户与目录、装二进制到 /usr/bin、铺配置与密钥、注册 systemd 服务。
# 幂等：重复执行只补齐缺的东西，不覆盖已有的配置与密钥。
#
# 用法：
#   sudo ./install.sh                              # 从发行版下载安装（自动选源：国内 Gitee、国外 GitHub）
#   sudo ./install.sh --source gitee               # 指定下载源
#   sudo ./install.sh --version 0.7.0              # 指定版本
#   sudo ./install.sh /path/to/llmgw               # 用现成的二进制
#   sudo ./install.sh --from-source /path/to/repo  # 在本机从源码构建
#   sudo ./install.sh --upstream /path/to/up.yaml  # 用指定的上游配置（默认用包内的）
#
# 装完：
#   systemctl status llmgw
#   journalctl -u llmgw -f
#   llmgw status          # 任意目录都能执行；管理令牌见安装结束时的提示

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN_DEST="/usr/bin/llmgw"
CONF_DIR="/etc/llmgw"
CONF_FILE="${CONF_DIR}/config.yaml"
UPSTREAM_FILE="${CONF_DIR}/upstream.yaml"
ENV_FILE="${CONF_DIR}/llmgw.env"
UNIT_FILE="/etc/systemd/system/llmgw.service"
STATE_DIR="/var/lib/llmgw"
LOG_DIR="/var/log/llmgw"
RUN_USER="llmgw"

die() { echo "错误: $*" >&2; exit 1; }
info() { echo "==> $*"; }

# 生成随机密钥（base64url，无 padding，32 字符）。
gen_secret() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -base64 24 | tr -d '=+/' | cut -c1-32
  else
    head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n' | cut -c1-32
  fi
}

# --- 0. 参数 ---------------------------------------------------------------
SRC_BIN=""
FROM_SOURCE=""
SOURCE="auto"
# 发行版版本号不能叫 VERSION：下面第 1 步会 source /etc/os-release，
# 那个文件里 VERSION="12 (bookworm)"，同名变量会被覆盖，
# 拼出来的下载 URL 就成了 "12 (bookworm)"（curl: URL using bad/illegal format）。
WANT_VERSION=""
UPSTREAM_SRC=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --from-source) FROM_SOURCE="${2:-}"; shift 2 ;;
    --source) SOURCE="${2:-}"; shift 2 ;;
    --version) WANT_VERSION="${2:-}"; shift 2 ;;
    --upstream) UPSTREAM_SRC="${2:-}"; shift 2 ;;
    -h|--help) sed -n '2,18p' "$0"; exit 0 ;;
    *) SRC_BIN="$1"; shift ;;
  esac
done

[[ $EUID -eq 0 ]] || die "需要 root 权限，请用 sudo 运行"

# --- 1. 环境检查 -----------------------------------------------------------
if [[ -r /etc/os-release ]]; then
  # shellcheck disable=SC1091
  . /etc/os-release
  [[ "${ID:-}" == "debian" ]] || die "本脚本只支持 Debian，当前是 ${PRETTY_NAME:-未知}"
  case "${VERSION_ID:-}" in
    12|13) ;;
    *) echo "告警: 当前 Debian 版本是 ${VERSION_ID:-未知}，脚本按 12/13 编写，未在其它版本上验证过" >&2 ;;
  esac
fi

# --- 2. 用户与目录 ---------------------------------------------------------
if ! id -u "${RUN_USER}" >/dev/null 2>&1; then
  info "创建系统用户 ${RUN_USER}"
  useradd --system --home-dir "${STATE_DIR}" --shell /usr/sbin/nologin \
          --comment "llmgw 大模型路由网关" "${RUN_USER}"
fi

info "准备目录"
install -d -m 0755 "${CONF_DIR}"
install -d -m 0750 -o "${RUN_USER}" -g "${RUN_USER}" "${STATE_DIR}"
install -d -m 0750 -o "${RUN_USER}" -g "${RUN_USER}" "${LOG_DIR}"

# --- 3. 二进制 -------------------------------------------------------------
# 参数在文件开头已解析完（--from-source / --source / --version / --upstream / 二进制路径）。
if [[ -n "${FROM_SOURCE}" ]]; then
  info "从源码构建（${FROM_SOURCE}）"
  GO_BIN="$(command -v go || true)"
  if [[ -z "${GO_BIN}" ]]; then
    for c in "${HOME}/sdk/go1.27.4/go/bin/go" /usr/local/go/bin/go; do
      [[ -x "$c" ]] && { GO_BIN="$c"; break; }
    done
  fi
  [[ -n "${GO_BIN}" ]] || die "找不到 go 命令。go.mod 要求 Go 1.27.4 以上；Debian 12/13 自带的 golang-go 版本都偏低，需要单独装"
  command -v git >/dev/null 2>&1 || die "从源码构建需要 git"
  ( cd "${FROM_SOURCE}" && CGO_ENABLED=0 "${GO_BIN}" build -trimpath -ldflags "-s -w" -o /tmp/llmgw-install ./cmd/llmgw )
  SRC_BIN="/tmp/llmgw-install"
elif [[ -z "${SRC_BIN}" ]]; then
  # 默认从发行版下载：自动选源（国内 Gitee、国外 GitHub），下载后校验 sha256。
  info "从发行版下载安装（源：${SOURCE}）"
  FETCH="${SCRIPT_DIR}/llmgw-fetch"
  [[ -x "${FETCH}" ]] || die "缺少 ${FETCH}，无法下载安装"
  fetch_args=(--source "${SOURCE}" --dest /tmp/llmgw-install)
  [[ -n "${WANT_VERSION}" ]] && fetch_args+=(--version "${WANT_VERSION}")
  "${FETCH}" download "${fetch_args[@]}" || die "下载发行版失败。国内网络请用 --source gitee 强制走 Gitee；若 Gitee 上还没有发行版，改用 --from-source <源码目录> 从源码构建（需要 Go 1.27.4 以上）"
  SRC_BIN="/tmp/llmgw-install"
fi

[[ -f "${SRC_BIN}" ]] || die "找不到二进制 ${SRC_BIN}"

if [[ "${SRC_BIN}" != "${BIN_DEST}" ]]; then
  info "安装二进制到 ${BIN_DEST}"
  install -m 0755 -o root -g root "${SRC_BIN}" "${BIN_DEST}"
fi
"${BIN_DEST}" version

# --- 4. 配置与密钥 ---------------------------------------------------------
if [[ -f "${CONF_FILE}" ]]; then
  info "配置已存在，保留不覆盖：${CONF_FILE}"
else
  info "写入配置 ${CONF_FILE}"
  install -m 0644 -o root -g root "${SCRIPT_DIR}/config.yaml" "${CONF_FILE}"
fi

if [[ -f "${UPSTREAM_FILE}" ]]; then
  info "上游配置已存在，保留不覆盖：${UPSTREAM_FILE}"
else
  if [[ -n "${UPSTREAM_SRC}" ]]; then
    [[ -f "${UPSTREAM_SRC}" ]] || die "找不到上游配置 ${UPSTREAM_SRC}"
    info "写入上游配置 ${UPSTREAM_FILE}（来自 ${UPSTREAM_SRC}）"
    install -m 0644 -o root -g root "${UPSTREAM_SRC}" "${UPSTREAM_FILE}"
  else
    info "写入上游配置 ${UPSTREAM_FILE}"
    install -m 0644 -o root -g root "${SCRIPT_DIR}/upstream.yaml" "${UPSTREAM_FILE}"
  fi
fi

if [[ -f "${ENV_FILE}" ]]; then
  info "密钥文件已存在，保留不覆盖：${ENV_FILE}"
  info "请确认里面的 change-me- 占位值都已替换成真值"
else
  info "生成密钥文件 ${ENV_FILE}"
  tmp="$(mktemp)"
  trap 'rm -f "${tmp}"' EXIT
  while IFS= read -r line || [[ -n "${line}" ]]; do
    # 只替换未注释的 change-me- 占位行，注释掉的行保持原样，方便按需启用。
    if [[ "${line}" =~ ^([A-Z0-9_]+)=change-me ]]; then
      printf '%s=%s\n' "${BASH_REMATCH[1]}" "$(gen_secret)" >> "${tmp}"
    else
      printf '%s\n' "${line}" >> "${tmp}"
    fi
  done < "${SCRIPT_DIR}/llmgw.env"
  install -m 0600 -o root -g root "${tmp}" "${ENV_FILE}"
  rm -f "${tmp}"
  trap - EXIT
fi

# --- 5. systemd -------------------------------------------------------------
info "安装 systemd 单元"
install -m 0644 -o root -g root "${SCRIPT_DIR}/llmgw.service" "${UNIT_FILE}"
install -m 0755 -o root -g root "${SCRIPT_DIR}/llmgw-update" /usr/local/bin/llmgw-update
install -m 0755 -o root -g root "${SCRIPT_DIR}/llmgw-fetch" /usr/local/bin/llmgw-fetch
systemctl daemon-reload
systemctl enable llmgw >/dev/null
systemctl restart llmgw

sleep 1
if systemctl is-active --quiet llmgw; then
  info "服务已启动"
else
  echo "服务未启动，最近日志：" >&2
  journalctl -u llmgw -n 30 --no-pager >&2
  exit 1
fi

# --- 6. 收尾提示 -----------------------------------------------------------
LAN_IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
[[ -n "${LAN_IP}" ]] || LAN_IP="<新机器的局域网 IP>"

cat <<EOF

安装完成。

  二进制      ${BIN_DEST}（任意目录可执行 llmgw）
  配置        ${CONF_FILE}
  上游配置    ${UPSTREAM_FILE}
  密钥        ${ENV_FILE}（0600 root:root，记得把 change-me- 都换成真值后重启）
  状态目录    ${STATE_DIR}
  日志目录    ${LOG_DIR}

  业务面      http://${LAN_IP}:10007      局域网客户端接这里
  Web 看板    http://${LAN_IP}:10009      需管理令牌登录
  管理面      127.0.0.1:10008            只绑回环，局域网外不可达

虚拟 Key（分发给客户端用）：

  尚未创建。启动后在 Web 管理端（http://127.0.0.1:10008/console/，远程走 SSH
  隧道或反向代理）登录创建，或执行 llmgw key create <名称>
  （例如 llmgw key create laohu-mac），创建后立即生效。
  管理端首次启动会生成管理员账号 admin 与随机初始密码，见启动日志
  （journalctl -u llmgw | grep 初始密码）。
  不再使用环境变量里的默认客户端 Key。

管理令牌（CLI 与看板登录用）：

  ${STATE_DIR}/admin-token      本机任何用户都能读，CLI 直接用它认证

  llmgw status                 任意用户、任意目录执行都行，不需要 sudo
  llmgw payg on                临时放行按量模型（MiniMax 额度用尽时用 DeepSeek 顶上）
  llmgw quota status            看订阅额度余量

CLI 从 ${STATE_DIR}/admin-token 读令牌，连的是 127.0.0.1:10008（只绑回环），
所以任意目录执行都没问题，也不需要 sudo。

要收回「本机任何用户都能用」这个权限，把配置里的 admin.token_shared 改成 false
再重启：令牌文件会变回 0600、状态目录 0700，那时只有 root 能直接读令牌，
其他用户需要 sudo cp ${STATE_DIR}/admin-token ~/.llmgw/admin-token 自己复制一份，
或者 export GW_ADMIN_TOKEN=<token>。

更新版本：

  llmgw-update                  自动选源（国内 Gitee、国外 GitHub）
  llmgw-update --source gitee   强制走 Gitee
  llmgw-update --from-source    从源码拉最新提交重新构建

常用命令：

  systemctl status llmgw
  journalctl -u llmgw -f
  llmgw status
  llmgw usage
  llmgw doctor -c ${CONF_FILE} --upstream ${UPSTREAM_FILE}

EOF
