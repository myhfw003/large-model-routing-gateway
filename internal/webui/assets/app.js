'use strict';

// llmgw 用量看板前端。
//
// 无外部依赖：网关常部署在无外网或内网环境，拉不到 CDN 就白屏。
// 数值一律按「万分位」分组（每四位一组），这是本看板的既定口径。

const state = {
  win: 'today',
  data: null,
  timer: null,
  hover: {},          // key -> 当前悬停的桶下标
};

// 分类色：固定顺序分配给模型，颜色跟随模型本身，不随排名或筛选变化。
const SERIES = [
  'var(--series-1)', 'var(--series-2)', 'var(--series-3)', 'var(--series-4)',
  'var(--series-5)', 'var(--series-6)', 'var(--series-7)',
];
const SERIES_OTHER = 'var(--series-other)';
const SERIES_MAX = 7; // 超过 7 个模型时，尾部折叠成「其他」

const CHART_H = 240;
const BAR_MAX = 24;   // 柱宽上限：留白给带宽，不要把槽位填满
const BAR_GAP = 2;    // 相邻柱之间、堆叠段之间统一 2px 表面色间隔
const RADIUS = 4;     // 数据端圆角，基线端保持直角

const $ = (id) => document.getElementById(id);

/* ---------- 格式化 ---------- */

// group4 按「万分位」分组：每四位一组，逗号隔开。
// 244021520 -> 2,4402,1520；10000 -> 1,0000。
function group4(intPart) {
  return intPart.replace(/\B(?=(\d{4})+(?!\d))/g, ',');
}

function fmtInt(n) {
  const v = Math.round(Number(n) || 0);
  return (v < 0 ? '-' : '') + group4(String(Math.abs(v)));
}

function fmtNum(v, digits) {
  const num = Number(v) || 0;
  const parts = Math.abs(num).toFixed(digits).split('.');
  return (num < 0 ? '-' : '') + group4(parts[0]) + (parts[1] ? '.' + parts[1] : '');
}

function fmtMoney(n) {
  const v = Number(n) || 0;
  if (v === 0) return '0';
  if (Math.abs(v) < 0.01) return v.toFixed(4);
  return fmtNum(v, 3);
}

function fmtPct(v, digits) {
  return fmtNum(v, digits === undefined ? 1 : digits) + '%';
}

function fmtMs(v) {
  return fmtInt(v) + ' ms';
}

function fmtTime(ts) {
  return new Date(ts).toLocaleString('zh-CN', { hour12: false });
}

function fmtClock(ts) {
  return new Date(ts).toLocaleTimeString('zh-CN', { hour12: false });
}

function fmtDuration(sec) {
  sec = Math.max(0, Math.floor(sec || 0));
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  if (d > 0) return d + ' 天 ' + h + ' 小时';
  if (h > 0) return h + ' 小时 ' + m + ' 分';
  return m + ' 分';
}

function windowLabel(label) {
  if (label === 'today') return '今天（自然日）';
  if (label === 'yesterday') return '昨天（自然日）';
  return '最近 ' + label;
}

/* ---------- DOM 小工具 ---------- */

// h 造一个元素。文本一律走 textContent：模型名、错误原文都是不可信数据。
function h(tag, props, children) {
  const node = document.createElement(tag);
  if (props) {
    Object.keys(props).forEach((k) => {
      const v = props[k];
      if (v === null || v === undefined || v === false) return;
      if (k === 'class') node.className = v;
      else if (k === 'text') node.textContent = String(v);
      else if (k === 'style') node.setAttribute('style', v);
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

function svgEl(name, attrs) {
  const node = document.createElementNS('http://www.w3.org/2000/svg', name);
  Object.keys(attrs || {}).forEach((k) => node.setAttribute(k, String(attrs[k])));
  return node;
}

/* ---------- 接口 ---------- */

async function api(path, opts) {
  const res = await fetch(path, Object.assign({ credentials: 'same-origin' }, opts || {}));
  let body = null;
  try { body = await res.json(); } catch (e) { body = null; }
  if (!res.ok) {
    const err = new Error((body && body.error) || ('请求失败 ' + res.status));
    err.status = res.status;
    throw err;
  }
  return body;
}

/* ---------- 会话 ---------- */

async function boot() {
  try {
    const s = await api('/ui/api/session');
    if (s.authenticated) {
      showApp();
      await load();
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
  if (state.timer) { clearInterval(state.timer); state.timer = null; }
}

function showApp() {
  $('login').classList.add('hidden');
  $('app').classList.remove('hidden');
  if (!state.timer) state.timer = setInterval(load, 30000);
}

$('login-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  $('login-error').textContent = '';
  try {
    await api('/ui/api/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ token: $('token').value }),
    });
    $('token').value = '';
    showApp();
    await load();
  } catch (e) {
    $('login-error').textContent = e.message;
  }
});

$('logout').addEventListener('click', async () => {
  try { await api('/ui/api/logout', { method: 'POST' }); } catch (e) { /* 忽略 */ }
  showLogin();
});

$('refresh').addEventListener('click', load);
$('window').addEventListener('change', (ev) => {
  state.win = ev.target.value;
  load();
});

document.querySelectorAll('[data-toggle]').forEach((btn) => {
  btn.addEventListener('click', () => {
    const key = btn.getAttribute('data-toggle');
    const chart = $('chart-' + key);
    const table = $('table-' + key);
    const showTable = table.classList.contains('hidden');
    table.classList.toggle('hidden', !showTable);
    chart.classList.toggle('hidden', showTable);
    btn.textContent = showTable ? '图表视图' : '表格视图';
  });
});

async function load() {
  const content = $('content');
  content.classList.add('loading');
  try {
    const data = await api('/ui/api/dashboard?since=' + encodeURIComponent(state.win));
    state.data = data;
    render(data);
  } catch (e) {
    if (e.status === 401) { showLogin(); return; }
    $('foot-meta').textContent = '加载失败：' + e.message;
  } finally {
    content.classList.remove('loading');
  }
}

/* ---------- 渲染 ---------- */

function render(d) {
  const w = d.window;
  $('range-text').textContent = fmtTime(w.since) + ' 至 ' + fmtTime(w.until);
  renderStatus(d);
  renderKpis(d);
  renderSubstats(d);
  renderQuota(d);
  renderChart(d, 'calls', 'calls');
  renderChart(d, 'cost', 'cost');
  renderByModel(d);
  renderByClient(d);
  renderKeys(d);
  renderModels(d);
  renderRecent(d);
  $('foot-meta').textContent = '数据生成于 ' + fmtTime(d.generated_at) + '，统计范围 ' + windowLabel(w.label);
}

function renderStatus(d) {
  const s = d.status;
  const parts = [
    ['版本', s.version || '-'],
    ['运行时长', fmtDuration(s.uptime_seconds)],
    ['路由模式', s.routing_mode],
    ['模型池', s.models.total + ' 个（strong ' + s.models.strong_enabled +
      ' / light ' + s.models.light_enabled + '）'],
  ];
  const strip = $('status-strip');
  clear(strip);
  parts.forEach((p) => {
    strip.appendChild(h('span', null, [p[0] + ' ', h('b', { text: p[1] })]));
  });
}

/* 三个核心指标：调用次数、token 消耗、费用估算 */
function renderKpis(d) {
  const host = $('kpis');
  clear(host);
  const u = d.usage;
  if (!u || !u.available) {
    host.appendChild(h('div', { class: 'tile' }, [
      h('div', { class: 'tile-label', text: '用量' }),
      h('div', { class: 'tile-value', text: '不可用' }),
      h('div', { class: 'tile-foot', text: (u && u.detail) || '未配置 usage_db' }),
    ]));
    return;
  }
  const t = u.total;
  const freeCalls = (u.by_model || [])
    .filter((r) => r.key && r.cost === 0)
    .reduce((acc, r) => acc + r.calls, 0);

  // 调用次数
  host.appendChild(h('article', { class: 'tile' }, [
    h('div', { class: 'tile-label', text: '调用次数' }),
    h('div', { class: 'tile-value', text: fmtInt(t.calls) }),
    sparklineEl(u.series),
    h('div', { class: 'tile-foot' }, [
      h('span', null, ['成功 ', h('b', { text: fmtInt(t.ok) })]),
      h('span', null, ['失败 ', h('b', { text: fmtInt(t.errors) })]),
      h('span', null, ['取消 ', h('b', { text: fmtInt(t.cancelled) })]),
    ]),
  ]));

  // token 消耗：请求与输出两块
  const inTok = t.input_tokens || 0;
  const outTok = t.output_tokens || 0;
  const sum = inTok + outTok;
  const seg = h('div', { class: 'segbar' });
  if (sum > 0) {
    seg.appendChild(h('i', { style: 'width:' + (inTok / sum * 100).toFixed(3) + '%;background:var(--series-1)' }));
    seg.appendChild(h('i', { style: 'width:' + (outTok / sum * 100).toFixed(3) + '%;background:var(--series-2)' }));
  }
  host.appendChild(h('article', { class: 'tile' }, [
    h('div', { class: 'tile-label', text: 'token 消耗' }),
    h('div', { class: 'tile-value', text: fmtInt(t.total_tokens) }),
    seg,
    h('div', { class: 'tile-foot' }, [
      h('span', null, [
        h('span', { class: 'swatch', style: 'background:var(--series-1)' }),
        '请求 ', h('b', { text: fmtInt(inTok) }),
      ]),
      h('span', null, [
        h('span', { class: 'swatch', style: 'background:var(--series-2)' }),
        '输出 ', h('b', { text: fmtInt(outTok) }),
      ]),
    ]),
  ]));

  // 费用估算
  const perCall = t.calls > 0 ? t.cost / t.calls : 0;
  host.appendChild(h('article', { class: 'tile' }, [
    h('div', { class: 'tile-label', text: '费用估算' }),
    h('div', { class: 'tile-value' }, [
      fmtMoney(t.cost), h('span', { class: 'unit', text: '元' }),
    ]),
    h('div', { class: 'tile-foot' }, [
      h('span', null, ['平均每次 ', h('b', { text: fmtMoney(perCall) }), ' 元']),
      freeCalls > 0 ? h('span', null, ['走订阅额度 ', h('b', { text: fmtInt(freeCalls) }), ' 次（0 元）']) : null,
    ]),
  ]));
}

/* 辅助指标：降低视觉权重 */
function renderSubstats(d) {
  const host = $('substats');
  clear(host);
  const u = d.usage;
  if (!u || !u.available) return;
  const t = u.total;
  const errRate = t.calls > 0 ? (t.errors / t.calls) * 100 : 0;
  const items = [
    { label: '失败率', value: fmtPct(errRate), note: fmtInt(t.errors) + ' 次失败' },
    { label: '平均耗时', value: fmtInt(t.avg_duration_ms), unit: 'ms', note: '请求从进入到完成' },
    { label: '平均首包', value: fmtInt(t.avg_ttft_ms), unit: 'ms', note: '流式响应首个数据块' },
  ];
  // 换模型的代价：上游的前缀缓存按模型存，换一次就要把整段上下文按全价重发。
  if (t.switched > 0) {
    items.push({
      label: '模型切换',
      value: fmtInt(t.switched),
      unit: '次',
      note: '换模型重发上下文，未命中缓存 ' + fmtInt(t.switched_uncached) + ' token',
    });
  }
  items.forEach((it) => {
    host.appendChild(h('div', { class: 'substat' }, [
      h('div', { class: 'label', text: it.label }),
      h('div', { class: 'value' }, [it.value, it.unit ? h('span', { class: 'unit', text: it.unit }) : null]),
      h('div', { class: 'note', text: it.note }),
    ]));
  });
}

/* 额度：每个套餐按窗口展示（当前 5 小时窗口 + 可选的周/月限额），一条比例对上限用计量条 */
function meterClass(pct) {
  return pct <= 5 ? 'bad' : (pct <= 20 ? 'warn' : '');
}

// fmtUntil 把重置时间写成「多久之后」，已过期返回空串。
function fmtUntil(ts) {
  const ms = new Date(ts).getTime() - Date.now();
  if (!isFinite(ms) || ms <= 0) return '';
  return fmtDuration(ms / 1000) + '后';
}

// quotaWindow 画一个额度窗口：标题、剩余比例（或「无限制」/「未知」）、计量条、重置时间。
function quotaWindow(opts) {
  const { label, pct, text, resetAt, note } = opts;
  let value;
  if (pct !== undefined) {
    value = h('span', { class: 'qpct' }, [fmtNum(pct, 0), h('span', { class: 'unit', text: '% 剩余' })]);
  } else {
    value = h('span', { class: 'qwin-value', text: text || '未知' });
  }
  const children = [
    h('div', { class: 'qwin-top' }, [h('span', { class: 'qwin-label', text: label }), value]),
  ];
  if (pct !== undefined) {
    const meter = h('div', { class: 'meter ' + meterClass(pct) });
    meter.appendChild(h('i', { style: 'width:' + Math.max(0, Math.min(100, pct)) + '%' }));
    children.push(meter);
  }
  const meta = [];
  if (resetAt) {
    const until = fmtUntil(resetAt);
    meta.push('重置 ' + fmtTime(resetAt) + (until ? '（' + until + '）' : ''));
  }
  if (note) meta.push(note);
  if (meta.length) children.push(h('div', { class: 'qwin-meta', text: meta.join(' · ') }));
  return h('div', { class: 'qwin' }, children);
}

// mainWindowLabel 根据官方窗口边界判断主窗口时长，拿不到时退回中性名称。
function mainWindowLabel(q) {
  if (q.window_start && q.reset_at) {
    const hrs = (new Date(q.reset_at).getTime() - new Date(q.window_start).getTime()) / 3600000;
    if (hrs > 0.01 && Math.abs(hrs - 5) < 0.5) return '5 小时窗口';
  }
  return '当前窗口';
}

function renderQuota(d) {
  const host = $('quota');
  clear(host);
  const list = d.quota || [];
  if (!list.length) {
    host.appendChild(h('div', { class: 'empty', text: '未配置订阅套餐' }));
    return;
  }
  list.forEach((q) => {
    const wins = [];
    if (q.pct_remaining !== undefined) {
      wins.push(quotaWindow({ label: mainWindowLabel(q), pct: q.pct_remaining, resetAt: q.reset_at }));
    } else {
      wins.push(quotaWindow({ label: '当前窗口', text: '未知', note: '尚无官方余量快照' }));
    }
    // 周/月限额是可选字段：接口没有提供就不展示这一格。
    if (q.week_unlimited) {
      wins.push(quotaWindow({ label: '周限额', text: '无限制', note: '该套餐周额度不限' }));
    } else if (q.weekly_pct_remaining !== undefined) {
      wins.push(quotaWindow({
        label: '周限额',
        pct: q.weekly_pct_remaining,
        resetAt: q.weekly_reset_at,
      }));
    }
    if (q.monthly_pct_remaining !== undefined) {
      wins.push(quotaWindow({
        label: '月限额',
        pct: q.monthly_pct_remaining,
        resetAt: q.monthly_reset_at,
      }));
    }

    const meta = [];
    if (q.synced_at) meta.push('同步于 ' + fmtClock(q.synced_at));
    if (q.inflight_pct) meta.push('在途 ' + q.inflight_pct.toFixed(2) + '%');
    if (q.cooldown_until) meta.push('冷却至 ' + fmtTime(q.cooldown_until));
    if (q.sync_error) meta.push('同步失败：' + q.sync_error);

    host.appendChild(h('div', { class: 'quota-row' }, [
      h('div', { class: 'qhead' }, [h('span', { class: 'qname', text: q.plan })]),
      h('div', { class: 'qwins' }, wins),
      meta.length ? h('div', { class: 'qmeta', text: meta.join('　') }) : null,
    ]));
  });
}

/* ---------- 颜色跟随实体 ---------- */

// seriesOrder 按固定顺序给出模型名：先模型池，再用量里出现过的。
function seriesOrder(d) {
  const order = [];
  (d.models || []).forEach((m) => { if (m.id && !order.includes(m.id)) order.push(m.id); });
  const rows = (d.usage && d.usage.by_model) || [];
  rows.forEach((r) => { if (r.key && !order.includes(r.key)) order.push(r.key); });
  return order;
}

// seriesKeyOf 把模型名映射到图表系列名：前 7 个保留原名，其余折叠成「其他」。
function seriesKeyOf(order, name) {
  if (!name) return '（未指定模型）';
  const idx = order.indexOf(name);
  if (idx >= 0 && idx < SERIES_MAX) return name;
  return '其他';
}

function seriesColor(order, key) {
  if (key === '其他' || key === '（未指定模型）') return SERIES_OTHER;
  const idx = order.indexOf(key);
  return SERIES[idx % SERIES.length];
}

/* ---------- 图表 ---------- */

const chartPayloads = new Map();

// buildChartPayload 把时间序列整理成按桶、按系列分组的数据。
function buildChartPayload(d, field) {
  const u = d.usage;
  if (!u || !u.available || !u.series || !u.series.rows || !u.series.rows.length) return null;

  const order = seriesOrder(d);
  const byBucket = new Map();
  const keys = [];
  for (const r of u.series.rows) {
    const key = seriesKeyOf(order, r.key);
    if (!byBucket.has(r.bucket)) byBucket.set(r.bucket, new Map());
    const stack = byBucket.get(r.bucket);
    stack.set(key, (stack.get(key) || 0) + (r[field] || 0));
    if (!keys.includes(key)) keys.push(key);
  }
  const buckets = Array.from(byBucket.keys()).sort((a, b) => a - b);
  const totals = buckets.map((b) => {
    let sum = 0;
    byBucket.get(b).forEach((v) => { sum += v; });
    return sum;
  });
  return {
    buckets, byBucket, keys, order, field,
    max: Math.max.apply(null, totals.concat([1])),
  };
}

function renderChart(d, key, field) {
  const host = $('chart-' + key);
  const payload = buildChartPayload(d, field);
  chartPayloads.set(key, payload);
  state.hover[key] = -1;

  renderLegend(key, payload);
  renderChartTable(key, payload);

  if (!payload) {
    clear(host);
    host.appendChild(h('div', { class: 'empty', text: '统计范围内没有数据' }));
    return;
  }
  drawChart(key, payload);
  observeChartResize(key);
}

// renderLegend 画图例：两个及以上系列必须有图例。
function renderLegend(key, payload) {
  const host = $('legend-' + key);
  clear(host);
  if (!payload || payload.keys.length < 2) return;
  payload.keys.forEach((k) => {
    host.appendChild(h('span', { class: 'item' }, [
      h('span', { class: 'swatch', style: 'background:' + seriesColor(payload.order, k) }),
      h('span', { text: k }),
    ]));
  });
}

// observeChartResize 在容器尺寸变化时重画，避免 SVG 被拉伸。
function observeChartResize(key) {
  const host = $('chart-' + key);
  if (host.dataset.observed) return;
  host.dataset.observed = '1';
  const redraw = () => {
    const payload = chartPayloads.get(key);
    if (!payload) return;
    if (String(host.clientWidth) === host.dataset.chartWidth) return;
    drawChart(key, payload);
  };
  if (typeof ResizeObserver !== 'undefined') {
    new ResizeObserver(redraw).observe(host);
  } else if (typeof window !== 'undefined' && window.addEventListener) {
    window.addEventListener('resize', redraw);
  }
}

// drawChart 按容器实际宽度绘制。
//
// viewBox 宽度必须等于渲染宽度，preserveAspectRatio 用 xMidYMid meet；
// 用 none 会让坐标系被强行拉伸，文字和柱子一起变形。
function drawChart(key, payload) {
  const host = $('chart-' + key);
  const { buckets, byBucket, keys, order, max, field } = payload;
  const measured = host.clientWidth || (host.getBoundingClientRect && host.getBoundingClientRect().width) || 0;
  const W = Math.max(320, Math.floor(measured) || 900);
  host.dataset.chartWidth = String(W);
  const narrow = W < 560;

  const H = CHART_H;
  const padL = narrow ? 44 : 58;
  const padR = narrow ? 8 : 14;
  const padT = 12;
  const padB = 26;
  const plotW = W - padL - padR;
  const plotH = H - padT - padB;
  const n = buckets.length;
  const slot = plotW / n;
  const fs = narrow ? 10 : 11;

  // 柱宽：不超过 24px，且相邻柱之间留 2px 间隔
  const barW = Math.max(1, Math.min(BAR_MAX, slot - BAR_GAP));
  // 每个桶能分到的像素太窄时改用堆叠面积
  const area = slot < 6;
  const colorOf = (k) => seriesColor(order, k);
  const yOf = (v) => padT + plotH - (v / max) * plotH;

  const svg = svgEl('svg', {
    width: '100%', height: H, viewBox: '0 0 ' + W + ' ' + H,
    preserveAspectRatio: 'xMidYMid meet', role: 'presentation',
  });

  // 悬停高亮列与十字线
  const hoverRect = svgEl('rect', { x: 0, y: padT, width: 0, height: plotH, fill: 'var(--ink)', opacity: '0.05' });
  const cross = svgEl('line', { x1: 0, x2: 0, y1: padT, y2: padT + plotH, stroke: 'var(--ink-2)', 'stroke-width': 1, opacity: 0 });
  svg.appendChild(hoverRect);

  // 网格与纵轴刻度：实线发丝线，不用虚线
  for (let i = 0; i <= 4; i++) {
    const y = padT + (plotH * i) / 4;
    const v = max - (max * i) / 4;
    svg.appendChild(svgEl('line', { x1: padL, y1: y, x2: W - padR, y2: y, stroke: 'var(--grid)', 'stroke-width': 1 }));
    const t = svgEl('text', {
      x: padL - 8, y: y + 4, fill: 'var(--ink-2)', 'font-size': fs, 'text-anchor': 'end',
    });
    t.textContent = formatAxis(v, field);
    svg.appendChild(t);
  }
  svg.appendChild(svgEl('line', { x1: padL, y1: padT + plotH, x2: W - padR, y2: padT + plotH, stroke: 'var(--axis)', 'stroke-width': 1 }));

  if (area) {
    // 堆叠面积：层间用 2px 表面色描边分隔
    const acc = new Array(n).fill(0);
    const step = plotW / Math.max(1, n - 1);
    keys.forEach((k) => {
      const bottom = [];
      const top = [];
      for (let i = 0; i < n; i++) {
        const v = byBucket.get(buckets[i]).get(k) || 0;
        bottom.push(yOf(acc[i]));
        acc[i] += v;
        top.push(yOf(acc[i]));
      }
      let d = 'M ' + padL + ' ' + bottom[0].toFixed(2);
      for (let i = 1; i < n; i++) d += ' L ' + (padL + i * step).toFixed(2) + ' ' + bottom[i].toFixed(2);
      for (let i = n - 1; i >= 0; i--) d += ' L ' + (padL + i * step).toFixed(2) + ' ' + top[i].toFixed(2);
      d += ' Z';
      svg.appendChild(svgEl('path', {
        d: d, fill: colorOf(k), 'fill-opacity': '0.72',
        stroke: 'var(--surface)', 'stroke-width': BAR_GAP,
      }));
    });
  } else {
    buckets.forEach((b, i) => {
      const x = padL + i * slot + (slot - barW) / 2;
      const stack = byBucket.get(b);
      const present = keys.filter((k) => (stack.get(k) || 0) > 0);
      let acc = 0;
      present.forEach((k, si) => {
        const v = stack.get(k) || 0;
        const top = yOf(acc + v);
        const bottom = yOf(acc);
        const isTop = si === present.length - 1;
        const isBottom = si === 0;
        // 段间留 2px 间隔：上边界向下收 1px，下边界向上收 1px
        const y0 = top + (isTop ? 0 : 1);
        const y1 = bottom - (isBottom ? 0 : 1);
        if (y1 > y0) {
          if (isTop) {
            svg.appendChild(svgEl('path', { d: topRoundedPath(x, y0, barW, y1 - y0, RADIUS), fill: colorOf(k) }));
          } else {
            svg.appendChild(svgEl('rect', { x: x.toFixed(2), y: y0.toFixed(2), width: barW.toFixed(2), height: (y1 - y0).toFixed(2), fill: colorOf(k) }));
          }
        }
        acc += v;
      });
    });
  }

  svg.appendChild(cross);

  // 横轴时间标签：按宽度控制密度
  const maxLabels = narrow ? 4 : 7;
  const stepLabel = Math.max(1, Math.ceil(n / maxLabels));
  buckets.forEach((b, i) => {
    if (i % stepLabel !== 0) return;
    const t = svgEl('text', {
      x: (padL + i * slot + slot / 2).toFixed(1), y: H - 8,
      fill: 'var(--ink-2)', 'font-size': fs, 'text-anchor': 'middle',
    });
    t.textContent = fmtClock(b);
    svg.appendChild(t);
  });

  clear(host);
  host.appendChild(svg);
  const tip = h('div', { class: 'chart-tip hidden' });
  host.appendChild(tip);

  payload.layout = { W: W, padL: padL, padR: padR, plotW: plotW, n: n, slot: slot, field: field };
  bindChartTip(key, svg, tip, hoverRect, cross);
}

// topRoundedPath 画上端圆角、下端直角的柱形路径。
function topRoundedPath(x, y, w, hgt, r) {
  const rr = Math.max(0, Math.min(r, w / 2, hgt));
  const bottom = y + hgt;
  return [
    'M', x.toFixed(2), bottom.toFixed(2),
    'L', x.toFixed(2), (y + rr).toFixed(2),
    'Q', x.toFixed(2), y.toFixed(2), (x + rr).toFixed(2), y.toFixed(2),
    'L', (x + w - rr).toFixed(2), y.toFixed(2),
    'Q', (x + w).toFixed(2), y.toFixed(2), (x + w).toFixed(2), (y + rr).toFixed(2),
    'L', (x + w).toFixed(2), bottom.toFixed(2),
    'Z',
  ].join(' ');
}

// bindChartTip 绑定悬停与键盘交互。
function bindChartTip(key, svg, tip, hoverRect, cross) {
  const host = $('chart-' + key);
  if (host.dataset.tipBound) return;
  host.dataset.tipBound = '1';

  const hide = () => {
    tip.classList.add('hidden');
    hoverRect.setAttribute('width', 0);
    cross.setAttribute('opacity', 0);
    state.hover[key] = -1;
  };

  const showAt = (idx, clientX, clientY) => {
    const payload = chartPayloads.get(key);
    if (!payload || !payload.layout) return;
    const L = payload.layout;
    state.hover[key] = idx;

    const bx = L.padL + idx * L.slot;
    hoverRect.setAttribute('x', bx.toFixed(2));
    hoverRect.setAttribute('width', L.slot.toFixed(2));
    cross.setAttribute('x1', (bx + L.slot / 2).toFixed(2));
    cross.setAttribute('x2', (bx + L.slot / 2).toFixed(2));
    cross.setAttribute('opacity', 0.5);

    fillTip(tip, payload, idx);
    tip.classList.remove('hidden');

    const hostRect = host.getBoundingClientRect();
    let left = clientX - hostRect.left + 14;
    if (left + tip.offsetWidth > hostRect.width) {
      left = clientX - hostRect.left - tip.offsetWidth - 14;
    }
    tip.style.left = Math.max(0, left) + 'px';
    tip.style.top = Math.max(0, clientY - hostRect.top - 8) + 'px';
  };

  host.addEventListener('mousemove', (ev) => {
    const payload = chartPayloads.get(key);
    if (!payload || !payload.layout) return;
    const L = payload.layout;
    const rect = svg.getBoundingClientRect();
    if (!rect.width) return;
    const x = (ev.clientX - rect.left) * (L.W / rect.width);
    if (x < L.padL - 8 || x > L.W - L.padR + 8) { hide(); return; }
    const idx = Math.min(L.n - 1, Math.max(0, Math.floor((x - L.padL) / L.slot)));
    showAt(idx, ev.clientX, ev.clientY);
  });
  host.addEventListener('mouseleave', hide);
  host.addEventListener('keydown', (ev) => {
    const payload = chartPayloads.get(key);
    if (!payload || !payload.layout) return;
    const cur = state.hover[key];
    let next = cur;
    if (ev.key === 'ArrowRight') next = Math.min(payload.layout.n - 1, cur + 1);
    else if (ev.key === 'ArrowLeft') next = Math.max(0, cur - 1);
    else if (ev.key === 'Escape') { hide(); return; }
    else return;
    ev.preventDefault();
    const L = payload.layout;
    const rect = host.getBoundingClientRect();
    const cx = rect.left + (L.padL + next * L.slot + L.slot / 2) * (rect.width / L.W);
    showAt(next, cx, rect.top + 40);
  });
}

// fillTip 填充提示内容：数值在前、标签在后，用短线做色键。
function fillTip(tip, payload, idx) {
  clear(tip);
  const bucket = payload.buckets[idx];
  const stack = payload.byBucket.get(bucket);
  const isCost = payload.field === 'cost';
  const val = (v) => (isCost ? fmtMoney(v) : fmtInt(v));
  const unit = isCost ? ' 元' : '';

  tip.appendChild(h('div', { class: 'tip-time', text: fmtTime(bucket) }));

  const rows = payload.keys
    .map((k) => ({ key: k, v: stack.get(k) || 0 }))
    .filter((r) => r.v > 0)
    .sort((a, b) => b.v - a.v);

  let total = 0;
  if (!rows.length) {
    tip.appendChild(h('div', { class: 'tip-row' }, [h('span', { class: 'name', text: '该时段没有数据' })]));
  }
  rows.forEach((r) => {
    total += r.v;
    tip.appendChild(h('div', { class: 'tip-row' }, [
      h('span', { class: 'key', style: 'background:' + seriesColor(payload.order, r.key) }),
      h('span', { class: 'val', text: val(r.v) + unit }),
      h('span', { class: 'name', text: r.key }),
    ]));
  });
  if (rows.length) {
    tip.appendChild(h('div', { class: 'tip-row tip-total' }, [
      h('span', { class: 'key' }),
      h('span', { class: 'val', text: val(total) + unit }),
      h('span', { class: 'name', text: '合计' }),
    ]));
  }
}

// formatAxis 是坐标轴刻度：轴上空间有限，大数用「万 / 亿」作单位缩写。
function formatAxis(v, field) {
  if (field === 'cost') return fmtMoney(v);
  if (v === 0) return '0';
  if (Math.abs(v) < 10) return fmtNum(v, 1);
  if (Math.abs(v) < 10000) return fmtNum(v, 0);
  if (Math.abs(v) < 100000000) return fmtNum(v / 10000, 1) + '万';
  return fmtNum(v / 100000000, 1) + '亿';
}

// renderChartTable 给出图表的表格视图：每个值都能不靠悬停读到。
function renderChartTable(key, payload) {
  const host = $('table-' + key);
  clear(host);
  if (!payload) {
    host.appendChild(h('div', { class: 'empty', text: '统计范围内没有数据' }));
    return;
  }
  const isCost = payload.field === 'cost';
  const head = h('tr', null, [h('th', { text: '时间' })]
    .concat(payload.keys.map((k) => h('th', { class: 'num', text: k })))
    .concat([h('th', { class: 'num', text: '合计' })]));
  const body = h('tbody');
  // 时间倒序，最新的在最上面
  payload.buckets.slice().reverse().forEach((b) => {
    const stack = payload.byBucket.get(b);
    let total = 0;
    const cells = payload.keys.map((k) => {
      const v = stack.get(k) || 0;
      total += v;
      return h('td', { class: 'num', text: isCost ? fmtMoney(v) : fmtInt(v) });
    });
    body.appendChild(h('tr', null, [h('td', { text: fmtTime(b) })]
      .concat(cells)
      .concat([h('td', { class: 'num', text: isCost ? fmtMoney(total) : fmtInt(total) })])));
  });
  host.appendChild(h('table', null, [h('thead', null, [head]), body]));
}

/* ---------- 表格 ---------- */

function chip(kind, dot, label) {
  return h('span', { class: 'chip ' + kind }, [
    h('span', { class: 'dot', text: dot }),
    h('span', { text: label }),
  ]);
}

function renderByModel(d) {
  const tbody = document.querySelector('#by-model tbody');
  clear(tbody);
  const u = d.usage;
  if (!u || !u.available || !u.by_model || !u.by_model.length) {
    tbody.appendChild(h('tr', null, [h('td', { class: 'empty', colSpan: 10, text: '统计范围内没有数据' })]));
    return;
  }
  const maxCalls = Math.max.apply(null, u.by_model.map((r) => r.calls).concat([1]));
  u.by_model.forEach((r) => {
    const share = r.calls / maxCalls * 100;
    tbody.appendChild(h('tr', null, [
      h('td', { text: r.key || '（未指定模型）' }),
      h('td', { class: 'num', text: fmtInt(r.calls) }),
      h('td', { class: 'share' }, [
        h('div', { class: 'share-cell' }, [
          h('div', { class: 'bar' }, [h('i', { style: 'width:' + share.toFixed(1) + '%' })]),
          h('span', { class: 'pct', text: fmtPct(r.calls / u.total.calls * 100) }),
        ]),
      ]),
      h('td', { class: 'num', text: fmtInt(r.errors) }),
      h('td', { class: 'num', text: fmtInt(r.switched || 0) }),
      h('td', { class: 'num', text: fmtInt(r.input_tokens) }),
      h('td', { class: 'num', text: fmtInt(r.output_tokens) }),
      h('td', { class: 'num', text: fmtInt(r.cache_read_tokens) }),
      h('td', { class: 'num', text: fmtMoney(r.cost) }),
      h('td', { class: 'num', text: fmtMs(r.avg_duration_ms) }),
    ]));
  });
}

function renderByClient(d) {
  const tbody = document.querySelector('#by-client tbody');
  clear(tbody);
  const u = d.usage;
  if (!u || !u.available || !u.by_client || !u.by_client.length) {
    tbody.appendChild(h('tr', null, [h('td', { class: 'empty', colSpan: 7, text: '统计范围内没有数据' })]));
    return;
  }
  u.by_client.forEach((r) => {
    tbody.appendChild(h('tr', null, [
      h('td', { text: r.key || '（未携带 Key）' }),
      h('td', { class: 'num', text: fmtInt(r.calls) }),
      h('td', { class: 'num', text: fmtInt(r.errors) }),
      h('td', { class: 'num', text: fmtInt(r.input_tokens) }),
      h('td', { class: 'num', text: fmtInt(r.output_tokens) }),
      h('td', { class: 'num', text: fmtMoney(r.cost) }),
      h('td', { class: 'num', text: fmtMs(r.avg_duration_ms) }),
    ]));
  });
}

function renderKeys(d) {
  const tbody = document.querySelector('#keys tbody');
  clear(tbody);
  const list = d.keys || [];
  if (!list.length) {
    tbody.appendChild(h('tr', null, [h('td', { class: 'empty', colSpan: 8, text: '没有虚拟 Key' })]));
    return;
  }
  list.forEach((k) => {
    const managed = k.source === 'managed';
    const status = k.expired ? chip('bad', '✕', '已过期') : chip('ok', '●', '有效');
    const secretCell = managed
      ? h('td', null, [h('code', { class: 'key-secret', text: k.secret || '' })])
      : h('td', { text: k.env ? 'env:' + k.env : '-' });
    const ops = h('td', { class: 'key-ops' });
    if (managed) {
      ops.appendChild(copyButton(k.secret || ''));
      ops.appendChild(buttonEl('撤销', 'btn ghost sm danger', () => revokeKey(k.name)));
    } else {
      ops.appendChild(h('span', { class: 'key-readonly', text: '配置文件' }));
    }
    tbody.appendChild(h('tr', null, [
      h('td', { text: k.name }),
      h('td', { text: managed ? '看板创建' : '配置文件' }),
      secretCell,
      h('td', { text: k.note || '-' }),
      h('td', { text: k.created_at ? fmtTime(k.created_at) : '-' }),
      h('td', { text: k.expires_at || '永不过期' }),
      h('td', null, [status]),
      ops,
    ]));
  });
}

function buttonEl(label, cls, onClick) {
  const btn = h('button', { class: cls, type: 'button', text: label });
  btn.addEventListener('click', onClick);
  return btn;
}

function copyButton(text) {
  const btn = buttonEl('复制', 'btn ghost sm', async () => {
    const ok = await copyText(text);
    btn.textContent = ok ? '已复制' : '复制失败';
    setTimeout(() => { btn.textContent = '复制'; }, 1500);
  });
  return btn;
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

async function revokeKey(name) {
  const ok = window.confirm('撤销 Key「' + name + '」？使用该 Key 的客户端会立即无法请求。');
  if (!ok) return;
  try {
    await api('/ui/api/keys/' + encodeURIComponent(name), { method: 'DELETE' });
    await load();
  } catch (e) {
    if (e.status === 401) { showLogin(); return; }
    window.alert('撤销失败：' + e.message);
  }
}

function showCreatedKey(created) {
  const host = $('key-created');
  clear(host);
  host.appendChild(h('span', { text: '已创建 Key「' + created.name + '」，请复制密钥配置到客户端：' }));
  host.appendChild(h('code', { class: 'key-secret', text: created.secret }));
  host.appendChild(copyButton(created.secret));
  host.classList.remove('hidden');
}

$('key-create').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  const errEl = $('key-error');
  errEl.textContent = '';
  const payload = {
    name: $('key-name').value.trim(),
    note: $('key-note').value.trim(),
    expires_at: $('key-expires').value,
  };
  if (!payload.name) { errEl.textContent = '请填写名称'; return; }
  try {
    const created = await api('/ui/api/keys', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    $('key-name').value = '';
    $('key-note').value = '';
    $('key-expires').value = '';
    showCreatedKey(created);
    await load();
  } catch (e) {
    if (e.status === 401) { showLogin(); return; }
    errEl.textContent = e.message;
  }
});

function renderModels(d) {
  const tbody = document.querySelector('#models tbody');
  clear(tbody);
  const list = d.models || [];
  if (!list.length) {
    tbody.appendChild(h('tr', null, [h('td', { class: 'empty', colSpan: 7, text: '模型池为空' })]));
    return;
  }
  list.forEach((m) => {
    let health = h('span', { class: 'chip off' }, [
      h('span', { class: 'dot', text: '·' }), h('span', { text: '未启用' }),
    ]);
    if (m.healthy === true) health = chip('ok', '●', '正常');
    else if (m.half_open) health = chip('warn', '◐', '半开');
    else if (m.healthy === false) health = chip('bad', '✕', '熔断');
    tbody.appendChild(h('tr', null, [
      h('td', { text: m.id }),
      h('td', { text: m.provider }),
      h('td', { text: m.tier }),
      h('td', { text: m.plan || '按量' }),
      h('td', { class: 'num', text: String(m.quality) }),
      h('td', null, [m.enabled ? chip('ok', '●', '启用') : chip('off', '○', '停用')]),
      h('td', null, [health]),
    ]));
  });
}

function renderRecent(d) {
  const tbody = document.querySelector('#recent tbody');
  clear(tbody);
  const list = d.recent || [];
  if (!list.length) {
    tbody.appendChild(h('tr', null, [h('td', { class: 'empty', colSpan: 8, text: '没有记录' })]));
    return;
  }
  list.forEach((r) => {
    let status = chip('ok', '●', '成功');
    if (r.status === 'error') status = chip('bad', '✕', '失败');
    else if (r.status === 'cancelled') status = chip('warn', '◐', '取消');
    tbody.appendChild(h('tr', null, [
      h('td', { text: fmtTime(r.ts) }),
      h('td', { text: r.model || '（未指定模型）' }),
      h('td', { text: r.client || '-' }),
      h('td', { text: r.mode || '-' }),
      h('td', null, [status]),
      h('td', { class: 'num', text: fmtMs(r.duration_ms) }),
      h('td', { class: 'num', text: fmtMoney(r.cost) }),
      h('td', { class: 'err-cell', text: r.error || '' }),
    ]));
  });
}

/* ---------- 迷你趋势线 ---------- */

// sparklineEl 用 12 个点画出调用量走势：线条用弱化灰，最新一段用强调色。
function sparklineEl(series) {
  const wrap = h('div', { class: 'sparkline' });
  if (!series || !series.rows || !series.rows.length) return wrap;

  const totals = new Map();
  series.rows.forEach((r) => {
    totals.set(r.bucket, (totals.get(r.bucket) || 0) + r.calls);
  });
  const points = Array.from(totals.keys()).sort((a, b) => a - b).map((b) => totals.get(b));
  const POINTS = 12;
  const buckets = [];
  for (let i = 0; i < POINTS; i++) {
    const from = Math.floor(i * points.length / POINTS);
    const to = Math.max(from + 1, Math.floor((i + 1) * points.length / POINTS));
    const seg = points.slice(from, to);
    buckets.push(seg.length ? seg.reduce((a, b) => a + b, 0) : 0);
  }
  const max = Math.max.apply(null, buckets.concat([1]));
  const W = 200, H = 36, pad = 4;
  const stepX = (W - pad * 2) / (POINTS - 1);
  const yOf = (v) => pad + (H - pad * 2) * (1 - v / max);

  const svg = svgEl('svg', {
    width: '100%', height: H, viewBox: '0 0 ' + W + ' ' + H,
    preserveAspectRatio: 'xMidYMid meet', role: 'presentation',
  });
  let d = '';
  buckets.forEach((v, i) => {
    d += (i === 0 ? 'M ' : ' L ') + (pad + i * stepX).toFixed(2) + ' ' + yOf(v).toFixed(2);
  });
  svg.appendChild(svgEl('path', {
    d: d, fill: 'none', stroke: 'var(--ink-3)', 'stroke-width': 2,
    'stroke-linejoin': 'round', 'stroke-linecap': 'round',
  }));
  // 最新一段用强调色，末端圆点带 2px 表面色环
  const last = POINTS - 1;
  svg.appendChild(svgEl('path', {
    d: 'M ' + (pad + (last - 1) * stepX).toFixed(2) + ' ' + yOf(buckets[last - 1]).toFixed(2) +
       ' L ' + (pad + last * stepX).toFixed(2) + ' ' + yOf(buckets[last]).toFixed(2),
    fill: 'none', stroke: 'var(--series-1)', 'stroke-width': 2, 'stroke-linecap': 'round',
  }));
  svg.appendChild(svgEl('circle', {
    cx: (pad + last * stepX).toFixed(2), cy: yOf(buckets[last]).toFixed(2), r: 4,
    fill: 'var(--series-1)', stroke: 'var(--surface)', 'stroke-width': 2,
  }));
  wrap.appendChild(svg);
  return wrap;
}

boot();
