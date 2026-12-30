'use strict';

// llmgw 管理端前端：无外部依赖，所有管理操作经 /api/admin/* 代理到本机管理 API。

const state = { tab: 'overview', user: '', createdKey: null };

const $ = (id) => document.getElementById(id);

function basePath() {
  const p = location.pathname;
  if (p.endsWith('/')) return p;
  if (p.endsWith('.html')) return p.slice(0, p.lastIndexOf('/') + 1);
  return p + '/';
}
const BASE = basePath();

/* ---------- DOM 小工具 ---------- */

function h(tag, props, children) {
  const node = document.createElement(tag);
  if (props) {
    Object.keys(props).forEach((k) => {
      const v = props[k];
      if (v === null || v === undefined || v === false) return;
      if (k === 'class') node.className = v;
      else if (k === 'text') node.textContent = String(v);
      else node[k] = v;
    });
  }
  (children || []).forEach((c) => {
    if (c === null || c === undefined || c === false) return;
    node.appendChild(typeof c === 'string' ? document.createTextNode(c) : c);
  });
  return node;
}

function clear(node) {
  while (node.firstChild) node.removeChild(node.firstChild);
}

function chip(kind, dot, label) {
  return h('span', { class: 'chip ' + kind }, [
    h('span', { text: dot }),
    h('span', { text: label }),
  ]);
}

function btn(label, cls, onClick) {
  const b = h('button', { class: cls, type: 'button', text: label });
  b.addEventListener('click', onClick);
  return b;
}

function input(props) {
  return h('input', Object.assign({ type: 'text' }, props || {}));
}

function field(label, node) {
  return h('label', { class: 'field' }, [h('span', { text: label }), node]);
}

function card(title, sub, children) {
  return h('section', { class: 'card' }, [
    h('h2', { class: 'card-title', text: title }),
    sub ? h('p', { class: 'card-sub', text: sub }) : null,
  ].concat(children || []));
}

function tableEl(cols, rows) {
  const head = h('tr', null, cols.map((c) => h('th', { class: c.num ? 'num' : '', text: c.label })));
  const tbody = h('tbody');
  if (!rows.length) {
    tbody.appendChild(h('tr', null, [h('td', { class: 'empty', colSpan: cols.length, text: '暂无数据' })]));
  }
  rows.forEach((cells) => {
    const tr = h('tr');
    cells.forEach((cell, i) => {
      const td = h('td', { class: cols[i] && cols[i].num ? 'num' : '' });
      if (cell instanceof Node) td.appendChild(cell);
      else td.textContent = cell === null || cell === undefined ? '' : String(cell);
      tr.appendChild(td);
    });
    tbody.appendChild(tr);
  });
  return h('div', { class: 'table-wrap' }, [h('table', null, [h('thead', null, [head]), tbody])]);
}

function jsonBlock(obj) {
  return h('pre', { class: 'json', text: JSON.stringify(obj, null, 2) });
}

function fmtDuration(sec) {
  sec = Math.max(0, Math.floor(sec || 0));
  const d = Math.floor(sec / 86400);
  const hh = Math.floor((sec % 86400) / 3600);
  const mm = Math.floor((sec % 3600) / 60);
  if (d > 0) return d + ' 天 ' + hh + ' 小时';
  if (hh > 0) return hh + ' 小时 ' + mm + ' 分';
  return mm + ' 分';
}

function fmtTime(v) {
  if (!v) return '-';
  const d = new Date(v);
  if (isNaN(d.getTime()) || d.getFullYear() < 2000) return '-';
  return d.toLocaleString('zh-CN', { hour12: false });
}

function fmtNum(v, digits) {
  const n = Number(v) || 0;
  return n.toLocaleString('zh-CN', { maximumFractionDigits: digits === undefined ? 0 : digits });
}

/* ---------- 接口 ---------- */

async function api(method, path, body) {
  const opts = { method, credentials: 'same-origin', headers: {} };
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(BASE + path, opts);
  let data = null;
  try { data = await res.json(); } catch (e) { data = null; }
  if (!res.ok) {
    const err = new Error((data && (data.error || data.message)) || ('请求失败 ' + res.status));
    err.status = res.status;
    throw err;
  }
  return data;
}

function admin(method, path, body) {
  return api(method, 'api/admin/' + path, body);
}

function setPanel(nodes) {
  const p = $('panel');
  clear(p);
  (nodes || []).forEach((n) => { if (n) p.appendChild(n); });
}

function flash(msg) {
  $('foot-meta').textContent = msg;
}

async function loadTab(name) {
  state.tab = name;
  document.querySelectorAll('.tab').forEach((b) => {
    b.classList.toggle('active', b.dataset.tab === name);
  });
  $('global-error').textContent = '';
  const content = $('content');
  content.classList.add('loading');
  try {
    await renderers[name]();
  } catch (e) {
    if (e.status === 401) { showLogin(); return; }
    $('global-error').textContent = '加载失败：' + e.message;
  } finally {
    content.classList.remove('loading');
  }
}

/* ---------- 会话 ---------- */

async function boot() {
  try {
    const s = await api('GET', 'api/session');
    if (s.authenticated) {
      showApp(s.username);
      await loadTab('overview');
    } else {
      showLogin();
    }
  } catch (e) {
    showLogin();
  }
}

function showLogin() {
  $('login').classList.remove('hidden');
  $('app').classList.add('hidden');
}

function showApp(username) {
  state.user = username || '';
  $('whoami').textContent = state.user;
  $('login').classList.add('hidden');
  $('app').classList.remove('hidden');
}

$('login-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  $('login-error').textContent = '';
  try {
    const res = await api('POST', 'api/login', {
      username: $('login-user').value.trim(),
      password: $('login-pass').value,
    });
    $('login-pass').value = '';
    showApp(res.username);
    await loadTab('overview');
  } catch (e) {
    $('login-error').textContent = e.message;
  }
});

$('logout').addEventListener('click', async () => {
  try { await api('POST', 'api/logout'); } catch (e) { /* 忽略 */ }
  showLogin();
});

$('refresh').addEventListener('click', () => loadTab(state.tab));

document.querySelectorAll('.tab').forEach((b) => {
  b.addEventListener('click', () => loadTab(b.dataset.tab));
});

/* ---------- 概览 ---------- */

async function renderOverview() {
  const st = await admin('GET', 'status');
  const q = await admin('GET', 'quota').catch(() => null);
  const payg = await admin('GET', 'payg').catch(() => null);

  const kv = h('div', { class: 'kv' });
  const items = [
    ['版本', st.version || '-'],
    ['运行时长', fmtDuration(st.uptime_seconds)],
    ['路由模式', st.routing_mode + (st.alpha ? '（alpha=' + st.alpha + '）' : '')],
    ['模型池', st.models.total + ' 个（strong ' + st.models.strong_enabled + ' / light ' + st.models.light_enabled + '）'],
    ['用量丢弃条数', fmtNum(st.usage_dropped || 0)],
    ['决策日志', st.decision_log || '-'],
    ['管理 API', st.admin_addr || '-'],
    ['绕过自动路由', (st.bypass && st.bypass.available) ? fmtNum(st.bypass.total || 0) : '-'],
  ];
  items.forEach((it) => {
    kv.appendChild(h('div', { class: 'kv-item' }, [
      h('div', { class: 'kv-label', text: it[0] }),
      h('div', { class: 'kv-value', text: it[1] }),
    ]));
  });

  const nodes = [card('运行状态', '来自 /admin/status', [kv])];

  if (q && q.available) {
    const rows = (q.plans || []).map((p) => {
      const snap = p.snapshot || {};
      return [
        p.plan, p.mode,
        snap.pct_remaining !== undefined ? fmtNum(snap.pct_remaining, 1) + '%' : '未知',
        snap.weekly_available ? fmtNum(snap.weekly_pct_remaining, 1) + '%' : '-',
        snap.monthly_available ? fmtNum(snap.monthly_pct_remaining, 1) + '%' : '-',
        fmtNum(p.inflight_pct, 2) + '%',
        p.cooldown_until ? fmtTime(p.cooldown_until) : '-',
        p.sync_error || '-',
      ];
    });
    nodes.push(card('订阅额度', '额度模式：' + q.mode, [tableEl([
      { label: '套餐' }, { label: '模式' }, { label: '窗口剩余', num: true },
      { label: '周剩余', num: true }, { label: '月剩余', num: true },
      { label: '在途', num: true }, { label: '冷却至' }, { label: '同步错误' },
    ], rows)]));
  }

  if (payg && payg.available) {
    const text = payg.on
      ? '已开启，剩余 ' + fmtDuration(payg.remaining_second) + '（至 ' + fmtTime(payg.until) + '）'
      : '未开启';
    nodes.push(card('临时按量兜底', text, []));
  }
  setPanel(nodes);
}

/* ---------- 虚拟 Key ---------- */

async function renderKeys() {
  const res = await admin('GET', 'keys');
  const list = res.keys || [];

  const nameInput = input({ placeholder: '名称，如 laohu-mac', maxLength: 64 });
  const noteInput = input({ placeholder: '备注（可选）', maxLength: 128 });
  const expInput = input({ type: 'date', title: '到期日（可选）' });
  const form = h('form', { class: 'row' }, [
    field('名称', nameInput), field('备注', noteInput), field('到期日（可选）', expInput),
    btn('创建 Key', 'btn primary inline', () => {}),
  ]);
  form.querySelector('button').type = 'submit';
  form.addEventListener('submit', async (ev) => {
    ev.preventDefault();
    $('global-error').textContent = '';
    try {
      const created = await admin('POST', 'keys', {
        name: nameInput.value.trim(),
        note: noteInput.value.trim(),
        expires_at: expInput.value,
      });
      state.createdKey = created;
      await loadTab('keys');
    } catch (e) {
      if (e.status === 401) { showLogin(); return; }
      $('global-error').textContent = e.message;
    }
  });

  const nodes = [];
  if (state.createdKey) {
    const ck = state.createdKey;
    const banner = h('div', { class: 'key-created' }, [
      h('span', { text: '已创建 Key「' + ck.name + '」，请复制到客户端配置：' }),
      h('code', { class: 'key-secret', text: ck.secret }),
      copyButton(ck.secret),
      btn('关闭', 'btn ghost sm', () => { state.createdKey = null; loadTab('keys'); }),
    ]);
    nodes.push(banner);
  }

  const rows = list.map((k) => {
    const managed = k.source === 'managed';
    const status = k.expired ? chip('bad', '✕', '已过期') : chip('ok', '●', '有效');
    const secretCell = managed
      ? h('code', { class: 'key-secret', text: k.secret || '' })
      : 'env:' + (k.env || '-');
    const ops = h('div', { class: 'ops' });
    if (managed) {
      ops.appendChild(copyButton(k.secret || ''));
      ops.appendChild(btn('撤销', 'btn ghost sm danger', async () => {
        if (!window.confirm('撤销 Key「' + k.name + '」？使用该 Key 的客户端会立即无法请求。')) return;
        try { await admin('DELETE', 'keys/' + encodeURIComponent(k.name)); await loadTab('keys'); }
        catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
      }));
    } else {
      ops.textContent = '配置文件';
    }
    return [k.name, managed ? '看板创建' : '配置文件', secretCell, k.note || '-',
      fmtTime(k.created_at), k.expires_at || '永不过期', status, ops];
  });

  nodes.push(card('虚拟 Key', '每台主机/每个人一把，用量按 Key 归属；看板不再管理 Key，统一在这里创建与撤销', [
    form,
    tableEl([
      { label: '名称' }, { label: '来源' }, { label: '密钥 / 环境变量' }, { label: '备注' },
      { label: '创建时间' }, { label: '到期' }, { label: '状态' }, { label: '操作' },
    ], rows),
  ]));
  setPanel(nodes);
}

function copyButton(text) {
  const b = btn('复制', 'btn ghost sm', async () => {
    const ok = await copyText(text);
    b.textContent = ok ? '已复制' : '复制失败';
    setTimeout(() => { b.textContent = '复制'; }, 1500);
  });
  return b;
}

async function copyText(text) {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch (e) { /* 走兜底 */ }
  try {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.setAttribute('readonly', '');
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.select();
    const ok = document.execCommand('copy');
    document.body.removeChild(ta);
    return ok;
  } catch (e) {
    return false;
  }
}

/* ---------- 模型池 ---------- */

async function renderModels() {
  const res = await admin('GET', 'models');
  const rows = (res.models || []).map((m) => {
    const toggle = btn(m.enabled ? '停用' : '启用', 'btn ghost sm', async () => {
      try {
        await admin('POST', 'models/' + encodeURIComponent(m.provider) + '/' + encodeURIComponent(m.id),
          { enabled: !m.enabled });
        await loadTab('models');
      } catch (e) {
        if (e.status === 401) { showLogin(); return; }
        $('global-error').textContent = e.message;
      }
    });
    return [m.ref, m.provider, m.tier, fmtNum(m.quality, 2), m.plan || '按量',
      fmtNum(m.context_limit), m.max_output ? fmtNum(m.max_output) : '-',
      (m.capabilities || []).join(','), m.enabled ? chip('ok', '●', '启用') : chip('off', '○', '停用'),
      h('div', { class: 'ops' }, [toggle])];
  });
  setPanel([card('模型池', '启停即时生效，写入模型补丁只改这一项', [
    tableEl([
      { label: '模型' }, { label: '厂商' }, { label: '档位' }, { label: '质量', num: true },
      { label: '套餐' }, { label: '上下文', num: true }, { label: '最大输出', num: true },
      { label: '能力' }, { label: '状态' }, { label: '操作' },
    ], rows),
  ])]);
}

/* ---------- 固定模型 pin ---------- */

async function renderPin() {
  const pins = await admin('GET', 'pin');
  const models = await admin('GET', 'models').catch(() => ({ models: [] }));
  const agents = await admin('GET', 'agents').catch(() => ({ profiles: [] }));
  const keys = await admin('GET', 'keys').catch(() => ({ keys: [] }));

  const list = [];
  if (pins.global) list.push(['global', pins.global]);
  Object.keys(pins.agents || {}).forEach((n) => list.push(['agent:' + n, pins.agents[n]]));
  Object.keys(pins.clients || {}).forEach((n) => list.push(['client:' + n, pins.clients[n]]));

  const rows = list.map((p) => {
    const del = btn('取消', 'btn ghost sm danger', async () => {
      try { await admin('DELETE', 'pin?scope=' + encodeURIComponent(p[0])); await loadTab('pin'); }
      catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
    });
    return [p[0], p[1], h('div', { class: 'ops' }, [del])];
  });

  const scopeList = h('datalist', { id: 'pin-scope-list' });
  ['global'].forEach((v) => scopeList.appendChild(h('option', { value: v })));
  (agents.profiles || []).forEach((p) => scopeList.appendChild(h('option', { value: 'agent:' + p.name })));
  (keys.keys || []).forEach((k) => scopeList.appendChild(h('option', { value: 'client:' + k.name })));
  const modelList = h('datalist', { id: 'pin-model-list' });
  (models.models || []).forEach((m) => modelList.appendChild(h('option', { value: m.ref })));

  const scopeIn = input({ placeholder: 'global / agent:<name> / client:<name>' });
  scopeIn.setAttribute('list', 'pin-scope-list');
  const modelIn = input({ placeholder: 'provider/model' });
  modelIn.setAttribute('list', 'pin-model-list');
  const setBtn = btn('设置固定', 'btn primary inline', async () => {
    $('global-error').textContent = '';
    try {
      await admin('PUT', 'pin', { scope: scopeIn.value.trim(), model: modelIn.value.trim() });
      await loadTab('pin');
    } catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });

  setPanel([card('固定模型（pin）', '作用域：global 全局 / agent:<name> / client:<name>；apply_to_cheap=' + String(pins.apply_to_cheap || false), [
    tableEl([{ label: '作用域' }, { label: '模型' }, { label: '操作' }], rows),
    h('div', { class: 'row' }, [field('作用域', scopeIn), field('模型', modelIn), setBtn]),
    scopeList, modelList,
  ])]);
}

/* ---------- 额度 ---------- */

async function renderQuota() {
  const q = await admin('GET', 'quota');
  if (!q.available) {
    setPanel([card('订阅额度', q.detail || '额度管理器未启用', [])]);
    return;
  }
  const rows = (q.plans || []).map((p) => {
    const snap = p.snapshot || {};
    const pctIn = input({ type: 'number', placeholder: '0-100', style: 'width:90px' });
    pctIn.setAttribute('min', '0');
    pctIn.setAttribute('max', '100');
    const setBtn = btn('校准', 'btn ghost sm', async () => {
      const v = parseFloat(pctIn.value);
      if (isNaN(v)) { $('global-error').textContent = '请输入 0 到 100 的数字'; return; }
      try { await admin('PUT', 'quota', { plan: p.plan, pct_remaining: v }); await loadTab('quota'); }
      catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
    });
    const clearBtn = btn('清冷却', 'btn ghost sm', async () => {
      try { await admin('POST', 'quota/cooldown/clear', { plan: p.plan }); await loadTab('quota'); }
      catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
    });
    return [
      p.plan, p.mode,
      snap.pct_remaining !== undefined ? fmtNum(snap.pct_remaining, 1) + '%' : '未知',
      snap.weekly_available ? fmtNum(snap.weekly_pct_remaining, 1) + '%' : '-',
      snap.monthly_available ? fmtNum(snap.monthly_pct_remaining, 1) + '%' : '-',
      fmtNum(p.inflight_pct, 2) + '%',
      p.cooldown_until ? fmtTime(p.cooldown_until) : '-',
      p.sync_error || '-',
      h('div', { class: 'ops' }, [pctIn, setBtn, clearBtn]),
    ];
  });
  setPanel([card('订阅额度', '模式：' + q.mode + '；手动校准会写回后端并即时生效', [
    tableEl([
      { label: '套餐' }, { label: '模式' }, { label: '窗口剩余', num: true },
      { label: '周剩余', num: true }, { label: '月剩余', num: true },
      { label: '在途', num: true }, { label: '冷却至' }, { label: '同步错误' }, { label: '操作' },
    ], rows),
  ])]);
}

/* ---------- 按量兜底 ---------- */

async function renderPayg() {
  const p = await admin('GET', 'payg');
  if (!p.available) {
    setPanel([card('临时按量兜底', '该网关未启用临时按量兜底', [])]);
    return;
  }
  const ttlIn = input({ placeholder: '时长，如 2h', value: '2h', style: 'width:120px' });
  const onBtn = btn('开启', 'btn primary inline', async () => {
    try { await admin('POST', 'payg', { on: true, ttl: ttlIn.value.trim() }); await loadTab('payg'); }
    catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });
  const offBtn = btn('关闭', 'btn ghost', async () => {
    try { await admin('POST', 'payg', { on: false }); await loadTab('payg'); }
    catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });
  const status = p.on
    ? '已开启，剩余 ' + fmtDuration(p.remaining_second) + '（至 ' + fmtTime(p.until) + '）'
    : '未开启';
  setPanel([card('临时按量兜底', status, [
    h('div', { class: 'row' }, [field('时长（开启时）', ttlIn), onBtn, offBtn]),
  ])]);
}

/* ---------- 配置 ---------- */

function parseConfigValue(text) {
  const t = text.trim();
  if (t === '') return '';
  try { return JSON.parse(t); } catch (e) { return text; }
}

async function renderConfig() {
  const pathIn = input({ placeholder: '配置路径，如 routing.mode；留空 = 全部生效配置', style: 'width:320px' });
  const out = h('pre', { class: 'json hidden' });
  const readBtn = btn('读取', 'btn ghost', async () => {
    $('global-error').textContent = '';
    try {
      const p = pathIn.value.trim();
      const res = await admin('GET', 'config' + (p ? '?path=' + encodeURIComponent(p) : ''));
      out.textContent = JSON.stringify(res, null, 2);
      out.classList.remove('hidden');
    } catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });

  const setPath = input({ placeholder: '路径，如 routing.mode', style: 'width:260px' });
  const setValue = h('textarea', { placeholder: '值：数字/true/false/JSON 按字面解析，其余按字符串' });
  const persistSel = h('select', null, [
    h('option', { value: 'override', text: 'override（写覆盖文件，热生效）' }),
    h('option', { value: 'base', text: 'base（改主配置文件）' }),
    h('option', { value: 'upstream', text: 'upstream（改上游配置文件）' }),
  ]);
  const setBtn = btn('设置', 'btn primary inline', async () => {
    $('global-error').textContent = '';
    try {
      await admin('PUT', 'config', {
        path: setPath.value.trim(),
        value: parseConfigValue(setValue.value),
        persist: persistSel.value,
      });
      flash('配置已写入：' + setPath.value.trim());
    } catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });

  const delPath = input({ placeholder: '要删除覆盖的路径', style: 'width:260px' });
  const delBtn = btn('删除覆盖', 'btn ghost', async () => {
    $('global-error').textContent = '';
    try {
      await admin('DELETE', 'config?path=' + encodeURIComponent(delPath.value.trim()));
      flash('已删除覆盖：' + delPath.value.trim());
    } catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });

  const diffOut = h('pre', { class: 'json hidden' });
  const diffBtn = btn('查看差异', 'btn ghost', async () => {
    $('global-error').textContent = '';
    try {
      const res = await admin('GET', 'config/diff');
      diffOut.textContent = JSON.stringify(res, null, 2);
      diffOut.classList.remove('hidden');
    } catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });
  const reloadBtn = btn('热加载', 'btn ghost', async () => {
    $('global-error').textContent = '';
    try { await admin('POST', 'config/reload'); flash('已热加载'); }
    catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });

  let historyNodes = [h('div', { class: 'empty', text: '加载中…' })];
  const histCard = card('配置历史', '每次覆盖变更的快照，可查看内容或恢复（恢复失败会自动回滚）', historyNodes);

  try {
    const hres = await admin('GET', 'config/history');
    const items = hres.history || [];
    const rows = items.map((it) => {
      const viewBtn = btn('查看', 'btn ghost sm', async () => {
        try {
          const r = await admin('GET', 'config/history/' + encodeURIComponent(it.id));
          $('hist-content').textContent = '// ' + it.id + '\n' + (r.content || '');
          $('hist-content').classList.remove('hidden');
        } catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
      });
      const restoreBtn = btn('恢复', 'btn ghost sm danger', async () => {
        if (!window.confirm('把配置恢复到快照 ' + it.id + '？')) return;
        try { await admin('POST', 'config/restore', { id: it.id }); flash('已恢复 ' + it.id); await loadTab('config'); }
        catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
      });
      return [it.id, it.time, fmtNum(it.size), h('div', { class: 'ops' }, [viewBtn, restoreBtn])];
    });
    const histTable = tableEl([{ label: 'ID' }, { label: '时间' }, { label: '大小(字节)', num: true }, { label: '操作' }], rows);
    historyNodes = [histTable, h('pre', { class: 'json hidden', id: 'hist-content' })];
    clear(histCard);
    histCard.appendChild(h('h2', { class: 'card-title', text: '配置历史' }));
    histCard.appendChild(h('p', { class: 'card-sub', text: '每次覆盖变更的快照，可查看内容或恢复（恢复失败会自动回滚）' }));
    historyNodes.forEach((n) => histCard.appendChild(n));
  } catch (e) {
    if (e.status === 401) { showLogin(); return; }
    historyNodes = [h('div', { class: 'error', text: e.message })];
  }

  setPanel([
    card('读取配置', '读取当前生效配置（含覆盖与补丁）', [
      h('div', { class: 'row' }, [field('路径', pathIn), readBtn]), out,
    ]),
    card('修改配置', 'set 默认写 overrides 并热生效；数组字段建议用 base/upstream 编辑基线文件', [
      h('div', { class: 'row' }, [field('路径', setPath), field('持久化', persistSel)]),
      h('div', { class: 'row grow' }, [field('值', setValue)]),
      h('div', { class: 'row' }, [setBtn]),
      h('div', { class: 'row' }, [field('删除覆盖的路径', delPath), delBtn, reloadBtn, diffBtn]),
      diffOut,
    ]),
    histCard,
  ]);
}

/* ---------- 决策日志 ---------- */

async function renderDecisions() {
  const tailIn = input({ type: 'number', value: '20', min: 1, max: 500, style: 'width:100px' });
  const agentIn = input({ placeholder: '按 Agent 过滤（可选）' });
  const out = h('pre', { class: 'json', text: '点击「查询」加载决策日志' });
  const queryBtn = btn('查询', 'btn primary inline', async () => {
    $('global-error').textContent = '';
    try {
      const p = new URLSearchParams();
      p.set('tail', tailIn.value || '20');
      if (agentIn.value.trim()) p.set('agent', agentIn.value.trim());
      const res = await admin('GET', 'decisions?' + p.toString());
      out.textContent = JSON.stringify(res, null, 2);
    } catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });
  const replayBtn = btn('回放分档（tail=500）', 'btn ghost', async () => {
    $('global-error').textContent = '';
    try {
      const res = await admin('GET', 'decisions/replay?tail=500');
      out.textContent = JSON.stringify(res, null, 2);
    } catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });
  setPanel([card('决策日志', '查看最近请求的决策记录，或用当前权重重算历史请求的分档', [
    h('div', { class: 'row' }, [field('条数', tailIn), field('Agent', agentIn), queryBtn, replayBtn]),
    out,
  ])]);
}

/* ---------- 用量 ---------- */

async function renderUsage() {
  const sinceIn = input({ placeholder: '如 24h / 7d；留空=今天', value: '24h' });
  const groupSel = h('select', null, [
    ['model', '按模型'], ['provider', '按厂商'], ['client', '按 Key/客户端'],
    ['agent', '按 Agent'], ['session', '按会话'],
  ].map((o) => h('option', { value: o[0], text: o[1] })));
  const outHost = h('div');
  const queryBtn = btn('查询汇总', 'btn primary inline', async () => {
    $('global-error').textContent = '';
    try {
      const p = new URLSearchParams();
      if (sinceIn.value.trim()) p.set('since', sinceIn.value.trim());
      p.set('group_by', groupSel.value);
      const res = await admin('GET', 'usage/summary?' + p.toString());
      const rows = (res.rows || []).map((r) => [
        r.key || '-', fmtNum(r.calls), fmtNum(r.errors), fmtNum(r.input_tokens),
        fmtNum(r.output_tokens), fmtNum(r.cache_read_tokens), fmtNum(r.cost, 4),
        fmtNum(r.avg_duration_ms),
      ]);
      clear(outHost);
      const t = res.total || {};
      outHost.appendChild(h('p', { class: 'hint-line', text:
        '合计：调用 ' + fmtNum(t.calls) + '，token ' + fmtNum(t.total_tokens) +
        '，成本 ' + fmtNum(t.cost, 4) + ' 元' }));
      outHost.appendChild(tableEl([
        { label: '分组' }, { label: '调用', num: true }, { label: '失败', num: true },
        { label: '请求 token', num: true }, { label: '输出 token', num: true },
        { label: '缓存读', num: true }, { label: '成本(元)', num: true }, { label: '平均耗时(ms)', num: true },
      ], rows));
    } catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });

  const bySel = h('select', null, [
    h('option', { value: 'day', text: '按天' }),
    h('option', { value: 'week', text: '按周' }),
    h('option', { value: 'month', text: '按月' }),
  ]);
  const periodSinceIn = input({ placeholder: '如 30d 或 2026-11-01；留空=默认', value: '30d' });
  const periodHost = h('div');
  const periodBtn = btn('查询周期', 'btn ghost', async () => {
    $('global-error').textContent = '';
    try {
      const p = new URLSearchParams();
      p.set('by', bySel.value);
      if (periodSinceIn.value.trim()) p.set('since', periodSinceIn.value.trim());
      p.set('group_by', groupSel.value);
      const res = await admin('GET', 'usage/period?' + p.toString());
      const rows = (res.rows || []).map((r) => [
        r.period, r.key || '-', fmtNum(r.calls), fmtNum(r.errors),
        fmtNum(r.total_tokens), fmtNum(r.cost, 4),
      ]);
      clear(periodHost);
      periodHost.appendChild(tableEl([
        { label: '周期' }, { label: '分组' }, { label: '调用', num: true },
        { label: '失败', num: true }, { label: 'token', num: true }, { label: '成本(元)', num: true },
      ], rows));
    } catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });

  setPanel([card('用量汇总', '按时间窗与维度汇总（默认自然日；显式 since 为滚动窗口）', [
    h('div', { class: 'row' }, [field('时间窗', sinceIn), field('分组维度', groupSel), queryBtn]),
    outHost,
  ]), card('周期汇总', '按天/周/月切分的用量', [
    h('div', { class: 'row' }, [field('周期', bySel), field('起始', periodSinceIn), periodBtn]),
    periodHost,
  ])]);
}

/* ---------- Agent ---------- */

async function renderAgents() {
  const res = await admin('GET', 'agents');
  const rows = (res.profiles || []).map((p) => [
    p.name, p.protocol || '-', p.base_url_hint || '-', p.pin || '-',
    JSON.stringify(p.default_hints || {}), JSON.stringify(p.features || {}),
  ]);
  setPanel([card('Agent Profile', '客户端识别档案（只读）', [
    tableEl([{ label: '名称' }, { label: '协议' }, { label: 'base_url 提示' }, { label: 'pin' },
      { label: '默认画像' }, { label: '特性' }], rows),
  ])]);
}

/* ---------- 账号 ---------- */

async function renderAccount() {
  const oldIn = input({ type: 'password', autocomplete: 'current-password' });
  const newIn = input({ type: 'password', autocomplete: 'new-password' });
  const new2In = input({ type: 'password', autocomplete: 'new-password' });
  const msg = h('p', { class: 'ok-msg' });
  const submit = btn('修改密码', 'btn primary inline', async () => {
    $('global-error').textContent = '';
    msg.textContent = '';
    if (newIn.value !== new2In.value) { $('global-error').textContent = '两次输入的新密码不一致'; return; }
    try {
      await api('POST', 'api/password', { old_password: oldIn.value, new_password: newIn.value });
      oldIn.value = ''; newIn.value = ''; new2In.value = '';
      msg.textContent = '密码已修改';
    } catch (e) { if (e.status === 401) { showLogin(); return; } $('global-error').textContent = e.message; }
  });
  setPanel([card('管理员账号', '当前账号：' + state.user + '（单管理员账号，密码只存 bcrypt 哈希）', [
    h('div', { class: 'row' }, [field('原密码', oldIn), field('新密码（至少 8 位）', newIn), field('确认新密码', new2In), submit]),
    msg,
  ])]);
}

/* ---------- 路由 ---------- */

const renderers = {
  overview: renderOverview,
  keys: renderKeys,
  models: renderModels,
  pin: renderPin,
  quota: renderQuota,
  payg: renderPayg,
  config: renderConfig,
  decisions: renderDecisions,
  usage: renderUsage,
  agents: renderAgents,
  account: renderAccount,
};

boot();
