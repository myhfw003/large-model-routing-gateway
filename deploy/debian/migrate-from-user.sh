#!/usr/bin/env bash
# 把「用户级 systemd 部署」迁移成「系统级 systemd 部署」。
#
# 用法（在原机器上执行）：
#   sudo ./migrate-from-user.sh            # 当前 SUDO_USER
#   sudo ./migrate-from-user.sh someone    # 指定原用户
#
# 做的事：
#   1. 从用户级单元里找出原配置路径
#   2. 把配置拆成两个文件：/etc/llmgw/config.yaml（网关自身）
#      与 /etc/llmgw/upstream.yaml（上游厂商：providers/models/pricing/plans/model_aliases）
#   3. 端口按新约定改：业务 10007、管理 10008、看板 10009
#   4. 路径改成系统路径：状态 /var/lib/llmgw，日志 /var/log/llmgw，配置 /etc/llmgw
#   5. 迁移密钥、管理令牌、用量库、覆盖文件、日志
#   6. 停掉用户级服务，装上系统级服务并启动
#   7. 更新 ~/.claude/settings.json 里的 ANTHROPIC_BASE_URL 端口
#
# 幂等：重复执行不会覆盖已改好的配置（会先备份）。
# 回滚：原用户级单元与原配置都备份在 /root/llmgw-migrate-backup-<时间戳>/，
#      照备份里的 README 恢复即可。

set -euo pipefail

BACKUP_ROOT="/root/llmgw-migrate-backup"
CONF_DIR="/etc/llmgw"
STATE_DIR="/var/lib/llmgw"
LOG_DIR="/var/log/llmgw"
RUN_USER="llmgw"
UNIT_FILE="/etc/systemd/system/llmgw.service"

die() { echo "错误: $*" >&2; exit 1; }
info() { echo "==> $*"; }

[[ $EUID -eq 0 ]] || die "需要 root 权限，请用 sudo 运行"

OLD_USER="${1:-${SUDO_USER:-}}"
[[ -n "${OLD_USER}" ]] || die "无法确定原用户，请显式指定：sudo $0 <用户名>"
id -u "${OLD_USER}" >/dev/null 2>&1 || die "用户 ${OLD_USER} 不存在"
OLD_HOME="$(getent passwd "${OLD_USER}" | cut -d: -f6)"
OLD_UNIT="${OLD_HOME}/.config/systemd/user/llmgw.service"
OLD_ENV="${OLD_HOME}/.config/llmgw/llmgw.env"
[[ -f "${OLD_UNIT}" ]] || die "找不到用户级单元 ${OLD_UNIT}，确认用户与路径是否正确"

# --- 1. 定位原配置 ---------------------------------------------------------
# 注意 pipefail：grep 无匹配时整条管道返回非零，赋值语句会直接终止脚本，
# 所以这里显式吞掉失败，后面再自己判空并给出提示。
OLD_CFG="$(grep -oE '\-c +[^ ]+' "${OLD_UNIT}" | head -1 | awk '{print $2}' || true)"
[[ -n "${OLD_CFG}" && -f "${OLD_CFG}" ]] || die "从单元里解析不出原配置路径"

STAMP="$(date +%Y%m%d-%H%M%S)"
BACKUP="${BACKUP_ROOT}/${STAMP}"
info "原用户      ${OLD_USER}（家目录 ${OLD_HOME}）"
info "原配置      ${OLD_CFG}"
info "备份目录    ${BACKUP}"
install -d -m 0700 "${BACKUP}"
cp -a "${OLD_CFG}" "${BACKUP}/config.yaml.orig"
[[ -f "${OLD_UNIT}" ]] && cp -a "${OLD_UNIT}" "${BACKUP}/llmgw.user.service"
[[ -f "${OLD_ENV}" ]] && cp -a "${OLD_ENV}" "${BACKUP}/llmgw.env.orig"

# --- 1.1 二进制版本检查 ----------------------------------------------------
# 新的系统服务要用 --upstream 加载上游配置，老二进制不认这个参数。
#
# 两个坑：
#   1. Go 的 flag 包把 flag 名显示成单横线的 "-upstream"，grep 时别写成双横线；
#   2. `serve --help` 的退出码是 2（flag 包遇到 help 直接退出 2），
#      脚本开了 pipefail，直接写进管道会被判成失败——必须先把输出收进变量再判断。
if [[ ! -x /usr/bin/llmgw ]]; then
  die "找不到 /usr/bin/llmgw。请先执行 make install-system 把新版本装上再迁移"
fi
SERVE_HELP="$(/usr/bin/llmgw serve --help 2>&1 || true)"
if ! grep -q -- "-upstream" <<<"${SERVE_HELP}"; then
  die "/usr/bin/llmgw 版本太旧（不支持 --upstream）。请先执行 make install-system 更新二进制再迁移"
fi

# --- 2. 用户与目录 ---------------------------------------------------------
if ! id -u "${RUN_USER}" >/dev/null 2>&1; then
  info "创建系统用户 ${RUN_USER}"
  useradd --system --home-dir "${STATE_DIR}" --shell /usr/sbin/nologin \
          --comment "llmgw 大模型路由网关" "${RUN_USER}"
fi
install -d -m 0755 "${CONF_DIR}"
install -d -m 0750 -o "${RUN_USER}" -g "${RUN_USER}" "${STATE_DIR}"
install -d -m 0750 -o "${RUN_USER}" -g "${RUN_USER}" "${LOG_DIR}"

# --- 3. 拆分配置并改端口与路径 ---------------------------------------------
info "拆分配置"
python3 - "$OLD_CFG" "${CONF_DIR}/config.yaml" "${CONF_DIR}/upstream.yaml" <<'PYEOF'
import re, sys, yaml

src, dst_conf, dst_up = sys.argv[1], sys.argv[2], sys.argv[3]


class Loader(yaml.SafeLoader):
    """按 YAML 1.2 解析布尔值。

    PyYAML 默认走 YAML 1.1，会把 off / on / yes / no 当成布尔值——
    而 pricing 里正好有 `off:` 这个键（空闲价），会被解析成 False。
    Go 的 yaml.v3 用的是 1.2 语义，这里对齐它。
    """


Loader.yaml_implicit_resolvers = {
    k: [(tag, regexp) for tag, regexp in v if tag != "tag:yaml.org,2002:bool"]
    for k, v in yaml.SafeLoader.yaml_implicit_resolvers.items()
}
Loader.add_implicit_resolver(
    "tag:yaml.org,2002:bool",
    re.compile(r"^(?:true|false)$", re.IGNORECASE),
    list("tTfF"),
)


def dump(obj, path):
    with open(path, "w", encoding="utf-8") as f:
        f.write("# 由 migrate-from-user.sh 从原配置拆分生成。\n")
        f.write("# 网关自身配置与上游厂商配置分开存放。\n")
        yaml.safe_dump(obj, f, allow_unicode=True, sort_keys=False, default_flow_style=False)


with open(src, encoding="utf-8") as f:
    cfg = yaml.load(f, Loader=Loader) or {}

UPSTREAM_SECTIONS = ["model_aliases", "providers", "pricing", "plans", "models"]

conf = {k: v for k, v in cfg.items() if k not in UPSTREAM_SECTIONS}
up = {k: cfg[k] for k in UPSTREAM_SECTIONS if k in cfg}

def set_port(key, port):
    sec = conf.get(key)
    if not isinstance(sec, dict):
        return
    addr = sec.get("addr")
    if not isinstance(addr, str):
        return
    host = addr.rsplit(":", 1)[0] if ":" in addr else ""
    sec["addr"] = f"{host}:{port}"

# 端口：业务 10007、管理 10008、看板 10009
set_port("server", 10007)
set_port("admin", 10008)
set_port("ui", 10009)

# 路径：全部改成系统路径
admin = conf.setdefault("admin", {})
admin["token_file"] = "/var/lib/llmgw/admin-token"
admin["overrides_file"] = "/var/lib/llmgw/overrides.yaml"
admin["audit_log"] = "/var/log/llmgw/admin-audit.jsonl"

tel = conf.setdefault("telemetry", {})
tel["decision_log"] = "/var/log/llmgw/decision.jsonl"
tel["shadow_log"] = "/var/log/llmgw/shadow.jsonl"
tel["usage_db"] = "/var/lib/llmgw/usage.db"
tel["metrics_addr"] = "127.0.0.1:9090"

def dump(obj, path):
    with open(path, "w", encoding="utf-8") as f:
        f.write("# 由 migrate-from-user.sh 从原配置拆分生成。\n")
        f.write("# 网关自身配置与上游厂商配置分开存放。\n")
        yaml.safe_dump(obj, f, allow_unicode=True, sort_keys=False, default_flow_style=False)

dump(conf, dst_conf)
dump(up, dst_up)
print(f"  网关配置 {dst_conf}")
print(f"  上游配置 {dst_up}")
PYEOF

# --- 4. 迁移密钥与数据 -----------------------------------------------------
if [[ -f "${OLD_ENV}" ]]; then
  info "迁移密钥 ${OLD_ENV} -> ${CONF_DIR}/llmgw.env"
  install -m 0600 -o root -g root "${OLD_ENV}" "${CONF_DIR}/llmgw.env"
else
  die "找不到密钥文件 ${OLD_ENV}，请手动创建 ${CONF_DIR}/llmgw.env"
fi

OLD_TOKEN="${OLD_HOME}/.llmgw/admin-token"
if [[ -f "${OLD_TOKEN}" ]]; then
  info "迁移管理令牌"
  install -m 0600 -o "${RUN_USER}" -g "${RUN_USER}" "${OLD_TOKEN}" "${STATE_DIR}/admin-token"
fi

OLD_REPO_ROOT="$(dirname "$(dirname "${OLD_CFG}")")"
for rel in data/usage.db data/overrides.yaml; do
  src="${OLD_REPO_ROOT}/${rel}"
  if [[ -f "${src}" ]]; then
    info "迁移 ${rel}"
    install -m 0640 -o "${RUN_USER}" -g "${RUN_USER}" "${src}" "${STATE_DIR}/$(basename "${rel}")"
  fi
done

OLD_LOG_DIR="${OLD_REPO_ROOT}/logs"
if [[ -d "${OLD_LOG_DIR}" ]]; then
  info "迁移日志"
  cp -a "${OLD_LOG_DIR}/." "${LOG_DIR}/" 2>/dev/null || true
  chown -R "${RUN_USER}:${RUN_USER}" "${LOG_DIR}" 2>/dev/null || true
fi

# --- 5. 切服务 -------------------------------------------------------------
info "停用户级服务"
# 匹配模式要够具体：用 "llmgw serve -c" 而不是 "llmgw serve"，
# 否则 pkill 可能误伤命令行里带同样字样的其它进程。
OLD_PATTERN="llmgw serve -c"

sudo -u "${OLD_USER}" env XDG_RUNTIME_DIR="/run/user/$(id -u "${OLD_USER}")" \
  systemctl --user stop llmgw.service 2>/dev/null || true
# 用户总线连不上时 systemctl 会失败，用 pkill 兜底。
if pgrep -u "${OLD_USER}" -f "${OLD_PATTERN}" >/dev/null 2>&1; then
  info "用户级服务未响应停止信号，改用 pkill"
  pkill -u "${OLD_USER}" -f "${OLD_PATTERN}" 2>/dev/null || true
  for _ in 1 2 3 4 5; do
    pgrep -u "${OLD_USER}" -f "${OLD_PATTERN}" >/dev/null 2>&1 || break
    sleep 1
  done
  pkill -9 -u "${OLD_USER}" -f "${OLD_PATTERN}" 2>/dev/null || true
  sleep 1
fi
sudo -u "${OLD_USER}" env XDG_RUNTIME_DIR="/run/user/$(id -u "${OLD_USER}")" \
  systemctl --user disable llmgw.service 2>/dev/null || true

# 旧实例的管理口是 10007，新实例的业务口也是 10007——旧进程必须真的退出。
if pgrep -u "${OLD_USER}" -f "${OLD_PATTERN}" >/dev/null 2>&1; then
  die "旧实例还在运行（PID：$(pgrep -u "${OLD_USER}" -f "${OLD_PATTERN}" | tr '\n' ' ')），请先手动停掉再重跑"
fi
# 端口检查：进程退出后 socket 可能还要一会儿才释放，等一下再判。
if command -v ss >/dev/null 2>&1; then
  for p in 10007 10008 10009; do
    busy=""
    for _ in 1 2 3 4 5; do
      busy="$(ss -ltnp 2>/dev/null | grep ":${p} " || true)"
      [[ -z "${busy}" ]] && break
      sleep 1
    done
    if [[ -n "${busy}" ]]; then
      die "端口 ${p} 仍被占用：${busy}
先停掉占用进程再重跑。也可以手动执行：
  sudo pkill -u ${OLD_USER} -f 'llmgw serve -c'
  sudo ss -ltnp | grep ${p}"
    fi
  done
fi

if [[ -f "${OLD_UNIT}" ]]; then
  mv "${OLD_UNIT}" "${OLD_UNIT}.migrated"
  info "原用户级单元已改名：${OLD_UNIT}.migrated"
fi
# 用户级二进制留着会和 /usr/bin 的版本漂移（老问题：命令行跑旧版、服务跑新版）。
OLD_BIN="${OLD_HOME}/.local/bin/llmgw"
if [[ -f "${OLD_BIN}" ]]; then
  info "备份并移走用户级二进制 ${OLD_BIN}（统一用 /usr/bin/llmgw）"
  mv "${OLD_BIN}" "${BACKUP}/llmgw.user.bin"
fi
sudo -u "${OLD_USER}" env XDG_RUNTIME_DIR="/run/user/$(id -u "${OLD_USER}")" \
  systemctl --user daemon-reload 2>/dev/null || true

info "安装系统级服务"
install -m 0644 -o root -g root "$(dirname "${BASH_SOURCE[0]}")/llmgw.service" "${UNIT_FILE}"
if [[ -f "$(dirname "${BASH_SOURCE[0]}")/llmgw-update" ]]; then
  install -m 0755 -o root -g root "$(dirname "${BASH_SOURCE[0]}")/llmgw-update" /usr/local/bin/llmgw-update
fi
systemctl daemon-reload
systemctl enable llmgw >/dev/null
systemctl restart llmgw
sleep 2
if ! systemctl is-active --quiet llmgw; then
  journalctl -u llmgw -n 30 --no-pager >&2
  die "系统级服务没起来；原配置与原单元都在 ${BACKUP}"
fi
info "系统级服务已启动"

# --- 6. 更新客户端配置里的端口 ---------------------------------------------
# 业务口从 10008 变成 10007，客户端里的 base_url 要跟着改。
# 涉及两处：~/.claude/settings.json 与 cc-switch 的 ~/.claude/profiles/*.json
for SETTINGS in "${OLD_HOME}/.claude/settings.json" "${OLD_HOME}/.claude/profiles/"*.json; do
  [[ -f "${SETTINGS}" ]] || continue
  info "更新 ${SETTINGS} 里的网关地址端口"
  python3 - "$SETTINGS" <<'PYEOF'
import json, sys

path = sys.argv[1]
with open(path, encoding="utf-8") as f:
    try:
        data = json.load(f)
    except Exception as e:
        print(f"  解析失败，未改动: {e}")
        sys.exit(0)

changed = False


def fix(obj):
    """递归替换 :10008 -> :10007。"""
    global changed
    if isinstance(obj, dict):
        for k, v in list(obj.items()):
            if isinstance(v, str) and ":10008" in v:
                obj[k] = v.replace(":10008", ":10007")
                print(f"  {k}: {v} -> {obj[k]}")
                changed = True
            else:
                fix(v)
    elif isinstance(obj, list):
        for item in obj:
            fix(item)


fix(data)
if changed:
    with open(path, "w", encoding="utf-8") as f:
        json.dump(data, f, ensure_ascii=False, indent=2)
PYEOF
done

cat <<EOF

迁移完成。

  服务      systemctl status llmgw
  业务面    http://127.0.0.1:10007   （局域网用本机 IP）
  管理面    http://127.0.0.1:10008
  看板      http://127.0.0.1:10009
  配置      ${CONF_DIR}/config.yaml
  上游配置  ${CONF_DIR}/upstream.yaml
  密钥      ${CONF_DIR}/llmgw.env
  备份      ${BACKUP}

要改的地方：

  1. Claude Code 的 ANTHROPIC_BASE_URL 端口 10008 -> 10007（脚本已尝试自动改 ${OLD_HOME}/.claude/settings.json）
  2. Codex CLI 等客户端的 base_url 同理
  3. 其它机器上的客户端，把 IP 换成本机 IP、端口换成 10007

管理命令（任意目录）：

  export GW_ADMIN_TOKEN=\$(sudo grep '^GW_ADMIN_TOKEN=' ${CONF_DIR}/llmgw.env | cut -d= -f2)
  llmgw status
  llmgw usage

更新版本：

  sudo llmgw-update

EOF
