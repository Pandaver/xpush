'use strict';
// XPush admin console. Plain JS, no build step, served under a strict CSP
// (no inline scripts, no style attributes). User data only goes through
// textContent and attribute setters, never innerHTML.

const $ = id => document.getElementById(id);
const S = {
  server: null, pwSource: '', setupTimer: 0, module: undefined, page: '', overview: null, history: null, tokens: null, devices: null, icons: null,
  security: null, fcm: null, detail: null, deviceId: '', chartMode: 'api', loginOpts: null, pendingPw: '', codeMode: 'totp',
  timer: 0, ro: null, track: 0, sendForm: null, tableOpen: false, blobs: new Map(),
  update: undefined, updateBusy: false, updateManual: false, updateErr: '', updateAt: 0, updateHidden: '', updateGen: 0,
};

/* ---------------- DOM helpers ---------------- */
function h(tag, props, ...kids) {
  const el = document.createElement(tag);
  let value;
  for (const [k, v] of Object.entries(props || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') el.className = v;
    else if (k === 'text') el.textContent = v;
    else if (k === 'value') value = v;
    else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
    else if (['hidden', 'disabled', 'checked', 'required', 'open', 'multiple'].includes(k)) el[k] = Boolean(v);
    else el.setAttribute(k, v === true ? '' : String(v));
  }
  add(el, kids);
  if (value !== undefined) el.value = value;
  return el;
}
function add(el, kids) {
  for (const kid of [kids].flat(Infinity)) {
    if (kid == null || kid === false) continue;
    el.append(kid instanceof Node ? kid : String(kid));
  }
  return el;
}
const SVGNS = 'http://www.w3.org/2000/svg';
function sv(tag, attrs, text) {
  const el = document.createElementNS(SVGNS, tag);
  for (const [k, v] of Object.entries(attrs || {})) if (v != null) el.setAttribute(k, String(v));
  if (text != null) el.textContent = text;
  return el;
}

const ICONS = {
  auto: '<circle cx="12" cy="12" r="9"/><path d="M12 3a9 9 0 0 1 0 18Z" fill="currentColor" stroke="none"/>',
  sun: '<circle cx="12" cy="12" r="4"/><path d="M12 2v2m0 16v2M2 12h2m16 0h2M5 5l1.5 1.5m11 11L19 19M5 19l1.5-1.5m11-11L19 5"/>',
  moon: '<path d="M20.5 14a9 9 0 0 1-10.5-10.5A9 9 0 1 0 20.5 14Z"/>',
  overview: '<rect x="3" y="3" width="7" height="9" rx="1.6"/><rect x="14" y="3" width="7" height="5" rx="1.6"/><rect x="14" y="12" width="7" height="9" rx="1.6"/><rect x="3" y="16" width="7" height="5" rx="1.6"/>',
  history: '<path d="M3 5h17M3 10h9M3 15h5"/><circle cx="16.5" cy="15.5" r="5.5"/><path d="M16.5 12.5v3l2 1.5"/>',
  tokens: '<circle cx="7.5" cy="15.5" r="4.5"/><path d="m10.7 12.3 9.8-9.8M17.5 5.5l3 3M15 8l2 2"/>',
  devices: '<rect x="6" y="2.5" width="12" height="19" rx="2.6"/><path d="M11 18.5h2"/>',
  send: '<path d="M21.5 2.5 10.6 13.4M21.5 2.5l-6.9 19-4-8.1-8.1-4z"/>',
  icons: '<rect x="3" y="3" width="18" height="18" rx="3"/><circle cx="9" cy="9" r="2"/><path d="m21 15-4.5-4.5L5 21"/>',
  github: '<path fill="currentColor" stroke="none" transform="scale(1.5)" d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82a7.44 7.44 0 0 1 4 0c1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.01 8.01 0 0 0 16 8c0-4.42-3.58-8-8-8z"/>',
  logout: '<path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4M16 17l5-5-5-5M21 12H9"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  x: '<path d="M18 6 6 18M6 6l12 12"/>',
  copy: '<rect x="9" y="9" width="12" height="12" rx="2"/><path d="M5 15H4a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1h10a1 1 0 0 1 1 1v1"/>',
  check: '<path d="M20 6 9 17l-5-5"/>',
  alert: '<circle cx="12" cy="12" r="9"/><path d="M12 8v4.5M12 16h.01"/>',
  info: '<circle cx="12" cy="12" r="9"/><path d="M12 16v-4.5M12 8h.01"/>',
  warn: '<path d="M10.3 3.9 1.8 18a2 2 0 0 0 1.7 3h17a2 2 0 0 0 1.7-3L13.7 3.9a2 2 0 0 0-3.4 0zM12 9v4M12 17h.01"/>',
  clock: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>',
  minus: '<circle cx="12" cy="12" r="9"/><path d="M8 12h8"/>',
  refresh: '<path d="M21 12a9 9 0 1 1-2.6-6.4L21 8M21 3v5h-5"/>',
  chevron: '<path d="m9 6 6 6-6 6"/>',
  upload: '<path d="M12 16V4M7 9l5-5 5 5M4 20h16"/>',
  edit: '<path d="M12 20h9M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4z"/>',
  trash: '<path d="M3 6h18M8 6V4h8v2M19 6l-1 14H6L5 6M10 11v5M14 11v5"/>',
  rotate: '<path d="M3 12a9 9 0 0 1 15.5-6.2L21 8M21 3v5h-5M21 12a9 9 0 0 1-15.5 6.2L3 16M3 21v-5h5"/>',
  ban: '<circle cx="12" cy="12" r="9"/><path d="m5.6 5.6 12.8 12.8"/>',
  bell: '<path d="M6 8a6 6 0 0 1 12 0c0 7 3 9 3 9H3s3-2 3-9M10.3 21a1.9 1.9 0 0 0 3.4 0"/>',
  undo: '<path d="M9 14 4 9l5-5"/><path d="M4 9h10.5a5.5 5.5 0 0 1 0 11H11"/>',
  download: '<path d="M12 4v12M7 11l5 5 5-5M4 20h16"/>',
  lock: '<rect x="4" y="11" width="16" height="10" rx="2"/><path d="M8 11V7a4 4 0 0 1 8 0v4"/>',
  eye: '<path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12z"/><circle cx="12" cy="12" r="3"/>',
  shield: '<path d="M12 21.5s7.5-3.6 7.5-9.6V5.6L12 2.8 4.5 5.6v6.3c0 6 7.5 9.6 7.5 9.6z"/><path d="m9 12 2 2 4-4"/>',
  access: '<path d="M9 7V3M15 7V3M6 7h12v4a6 6 0 0 1-12 0zM12 17v4"/>',
  back: '<path d="m15 6-6 6 6 6"/>',
  passkey: '<circle cx="9" cy="7.5" r="4"/><path d="M2.5 20.5a6.5 6.5 0 0 1 10-5.5"/><circle cx="18" cy="13.5" r="2.5"/><path d="M18 16v5.5M18 19.5h2"/>',
};
function icon(name, size = 18) {
  const span = document.createElement('span');
  span.className = 'ic';
  span.innerHTML = `<svg width="${size}" height="${size}" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${ICONS[name]}</svg>`;
  return span;
}
const btn = (label, opts = {}) => h('button', { type: opts.type || 'button', class: 'btn ' + (opts.kind || ''), onclick: opts.onClick, disabled: opts.disabled, title: opts.title },
  opts.icon ? icon(opts.icon, 16) : null, opts.short ? h('span', { class: 'label' }, label) : label);
const badge = (tone, ic, text, title) => h('span', { class: 'badge ' + (tone || ''), title }, ic ? icon(ic) : null, text);
const field = (label, control, hint) => h('label', { class: 'field' }, h('span', { class: 'field-label' }, label), control, hint ? h('span', { class: 'field-hint' }, hint) : null);
const banner = (tone, ...kids) => h('div', { class: 'banner ' + (tone || '') }, icon(tone === 'warn' ? 'warn' : 'info'), h('div', {}, kids));
const empty = (ic, title, text, action) => h('div', { class: 'empty' }, icon(ic, 22), h('b', {}, title), text ? h('span', {}, text) : null, action);
const cardHead = (title, hint, extra) => h('header', { class: 'card-head' }, h('h2', {}, title), hint ? h('span', { class: 'hint' }, hint) : null, extra);
const opt = (value, label) => h('option', { value }, label);

/* ---------------- formatting ---------------- */
const pad = n => String(n).padStart(2, '0');
const sum = a => a.reduce((x, y) => x + (y || 0), 0);
function fmtDate(ms) { const d = new Date(ms); return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`; }
function fmtClock(ms) { const d = new Date(ms); return `${pad(d.getHours())}:${pad(d.getMinutes())}`; }
function fmtTime(ms) { const d = new Date(ms); return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${fmtClock(ms)}`; }
function fmtFull(ms) { return `${fmtDate(ms)} ${fmtClock(ms)}:${pad(new Date(ms).getSeconds())}`; }
function ago(ms) {
  if (ms == null) return '—';
  const s = Math.max(0, (Date.now() - ms) / 1000);
  if (s < 45) return '刚刚';
  if (s < 3600) return `${Math.max(1, Math.round(s / 60))} 分钟前`;
  if (s < 86400) return `${Math.floor(s / 3600)} 小时前`;
  if (s < 86400 * 30) return `${Math.floor(s / 86400)} 天前`;
  return fmtDate(ms);
}
function dur(ms) {
  const m = Math.floor(Math.max(0, ms) / 60000);
  if (m < 1) return '不到 1 分钟';
  if (m < 60) return `${m} 分钟`;
  const hh = Math.floor(m / 60);
  if (hh < 24) return m % 60 ? `${hh} 小时 ${m % 60} 分` : `${hh} 小时`;
  const d = Math.floor(hh / 24);
  return hh % 24 ? `${d} 天 ${hh % 24} 小时` : `${d} 天`;
}
function msParts(ms) {
  if (ms == null) return ['—', ''];
  if (ms < 1000) return [String(Math.round(ms)), 'ms'];
  return [(ms / 1000).toFixed(ms < 10000 ? 1 : 0), 's'];
}
const fmtMs = ms => (ms == null ? '—' : msParts(ms).join(' '));
function fmtInterval(ms) {
  if (ms == null) return '—';
  return ms < 60000 ? `${Math.round(ms / 1000)} 秒` : `${Math.round(ms / 60000)} 分钟`;
}
function fmtBytes(n) {
  if (n == null) return '—';
  if (n < 1024) return `${n} B`;
  if (n < 1048576) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1048576).toFixed(1)} MB`;
}
const fmtNum = n => (n == null ? '—' : Number(n).toLocaleString('zh-CN'));
function dayLabel(ms) {
  const d = new Date(ms), t = new Date();
  const days = Math.round((new Date(t.getFullYear(), t.getMonth(), t.getDate()) - new Date(d.getFullYear(), d.getMonth(), d.getDate())) / 86400000);
  return days === 0 ? '今天' : days === 1 ? '昨天' : `${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}
function hourRange(t) {
  const d = new Date(t), e = new Date(t + 3600000), day = dayLabel(t);
  return `${day === '今天' ? '' : day + ' '}${pad(d.getHours())}:00–${pad(e.getHours())}:00`;
}
const sleep = ms => new Promise(r => setTimeout(r, ms));

const APPS = {
  'org.telegram.messenger': 'Telegram', 'com.tencent.mm': '微信', 'com.tencent.mobileqq': 'QQ', 'tv.danmaku.bili': '哔哩哔哩',
  'com.netease.cloudmusic': '网易云音乐', 'com.zhihu.android': '知乎', 'com.eg.android.AlipayGphone': '支付宝', 'com.taobao.taobao': '淘宝',
  'com.xingin.xhs': '小红书', 'com.coolapk.market': '酷安', 'com.alibaba.android.rimet': '钉钉', 'com.ss.android.lark': '飞书',
  'com.sina.weibo': '微博', 'com.jingdong.app.mall': '京东', 'com.ss.android.ugc.aweme': '抖音', 'com.github.android': 'GitHub',
  'com.google.android.gm': 'Gmail', 'com.twitter.android': 'X', 'com.discord': 'Discord', 'com.whatsapp': 'WhatsApp',
  'com.azure.authenticator': 'Microsoft Authenticator', 'com.google.android.apps.authenticator2': 'Google 身份验证器',
  'com.paypal.android.p2pmobile': 'PayPal', 'com.openai.chatgpt': 'ChatGPT', 'com.anthropic.claude': 'Claude',
  'com.instagram.android': 'Instagram', 'com.facebook.orca': 'Messenger', 'org.thoughtcrime.securesms': 'Signal',
  'com.slack': 'Slack', 'com.google.android.youtube': 'YouTube', 'com.booking': 'Booking',
};
const appName = pkg => APPS[pkg] || (pkg ? pkg.split('.').pop() : '未知应用');
const RESULT = {
  notifications_disabled: '应用通知已关闭', channel_disabled: '推送类别已关闭', no_package: '应用未安装', not_allowed: '不在手机允许列表',
  gave_up: '多次失败已放弃', temporary: '临时错误', bad_request: '请求无效', revoked: '设备已作废',
  no_receiver: '应用不接收 FCM', inject_failed: '交给应用时出错', fcm_unsupported: '模块不支持 FCM',
};
const resultText = r => RESULT[r] || r || '失败';
const ERR = {
  network: '连不上服务器，请检查网络', unauthorized: '登录已失效，请重新登录', bad_password: '密码不对', admin_disabled: '后台尚未启用',
  bad_setup_token: '初始化口令有误，请核对最近一次启动日志中的口令。',
  setup_required: '请先设置管理员密码', setup_expired: '设置时间已过，请重启服务后再试', already_set: '管理员密码已经设置过了，请直接登录',
  invalid_password: '密码至少 10 个字符', password_managed_by_config: '密码由服务器 config.toml 的 admin_password_hash 管理，请在那里修改',
  bad_origin: '请求来源不正确，请刷新页面后重试', invalid_input: '输入格式不正确', unsupported_content_type: '请求格式不正确',
  invalid_name: '名称需为 1–40 个字符，且不能包含控制字符', invalid_packages: '包名格式不正确，或超过 50 个', invalid_expires_at: '到期时间必须晚于现在',
  name_taken: '已有同名的令牌', revoked: '该令牌已作废，不能修改',
  token_not_viewable: '这个令牌创建于旧版本，服务器只存了哈希，无法查看', invalid_id: '设备 ID 只能包含字母、数字、- 和 _，以字母或数字开头，最长 32 位',
  id_taken: '这个设备 ID 已被使用，作废的设备也占用 ID', invalid_to: '包名格式不正确', invalid_title: '标题不能为空，最长 256 个字符',
  invalid_body: '正文最长 4096 个字符', invalid_link: '链接最长 2048 个字符', invalid_channel: '类别名最长 40 个字符', invalid_importance: '重要性取值不正确',
  invalid_collapse_id: '替换标识最长 64 个字符，撤回时必填', invalid_user_id: '用户 ID 不正确', invalid_ttl: '有效期不正确',
  invalid_icon_name: '图标名只能包含字母、数字、. _ -，最长 64 位', unknown_icon: '图标不存在，请先上传', unknown_device: '设备不存在或已作废',
  no_devices: '还没有可用的设备，请先在“设备”页添加', invalid_png: '不是有效的 PNG，或宽高超过 512 像素', too_large: '文件太大，上限 64 KB',
  not_found: '要操作的对象不存在，可能已被删除', database_error: '服务器数据库出错，请稍后再试', invalid_body_size: '内容太长',
  unknown_id: '找不到这条推送，记录可能已过期',
  code_required: '请输入两步验证码', bad_code: '验证码不对，或已经用过', invalid_secret: '密钥格式不正确，请关闭后重新开启',
  totp_enabled: '两步验证已经开启了', totp_disabled: '两步验证没有开启', passkey_needs_domain: '用 IP 地址打开后台时不能使用通行密钥',
  bad_challenge: '操作超时，请重试', bad_passkey: '通行密钥验证没有通过', passkey_exists: '这个通行密钥已经添加过了',
  too_many_passkeys: '最多添加 20 个通行密钥',
  invalid_host: '打开后台用的地址格式不正确，请改用服务器的域名或 IP 地址打开',
};
class ApiError extends Error {
  constructor(code, status, data) { super(code); this.code = code; this.status = status; this.data = data || {}; }
}
function errText(e) {
  if (!(e instanceof ApiError)) return (e && e.message) || String(e);
  if (e.code === 'too_many_attempts') return `尝试次数过多，请 ${Math.max(1, Math.ceil((e.data.retry_after || 60) / 60))} 分钟后再试`;
  return ERR[e.code] || `请求失败（${e.code}）`;
}

/* ---------------- API ---------------- */
async function api(method, path, body) {
  const init = { method, headers: {}, credentials: 'same-origin', cache: 'no-store' };
  if (method !== 'GET') init.headers['X-XPush-Admin'] = '1';
  if (body instanceof Blob) { init.body = body; init.headers['Content-Type'] = 'image/png'; }
  else if (body !== undefined) { init.body = JSON.stringify(body); init.headers['Content-Type'] = 'application/json'; }
  let res;
  try { res = await fetch('api/' + path, init); } catch { throw new ApiError('network', 0); }
  if (res.status === 204) return null;
  let data = null;
  try { data = await res.json(); } catch { /* empty or non-JSON body */ }
  if (!res.ok) {
    const code = (data && data.error) || `http_${res.status}`;
    if (code === 'unauthorized' && path !== 'session' && path !== 'server' && path !== 'login') showLogin('登录已失效，请重新登录');
    if (code === 'setup_required' || code === 'setup_expired') showSetup(code, data);
    throw new ApiError(code, res.status, data);
  }
  return data;
}
async function iconURL(name, sha) {
  const key = name + '@' + sha;
  if (S.blobs.has(key)) return S.blobs.get(key);
  const res = await fetch('api/icons/' + encodeURIComponent(name), { credentials: 'same-origin', cache: 'no-store' });
  if (!res.ok) throw new ApiError('not_found', res.status);
  const url = URL.createObjectURL(await res.blob());
  S.blobs.set(key, url);
  return url;
}
function iconImg(i, cls) {
  const img = h('img', { class: cls, alt: '' });
  img.hidden = true;
  iconURL(i.name, i.sha).then(u => { img.src = u; img.hidden = false; }).catch(() => {});
  return img;
}

/* ---------------- UI primitives ---------------- */
let toastTimer = 0;
function toast(msg, tone = '') {
  const t = $('toast');
  t.textContent = msg;
  t.className = 'toast show ' + tone;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { t.className = 'toast'; }, tone === 'bad' ? 4200 : 2400);
}
async function copy(text, what = '已复制') {
  try { await navigator.clipboard.writeText(text); }
  catch {
    const ta = h('textarea', { class: 'sr-only', value: text });
    document.body.append(ta); ta.select(); document.execCommand('copy'); ta.remove();
  }
  toast(what);
}
function codeBox(text, cls = '') {
  const pre = h('pre', {}, text);
  const box = h('div', { class: 'code ' + cls }, pre,
    h('button', { type: 'button', class: 'icon-btn', title: '复制', 'aria-label': '复制', onclick: () => copy(box.dataset.text || '') }, icon('copy', 16)));
  box.dataset.text = text;
  box.set = t => { box.dataset.text = t; pre.textContent = t; };
  return box;
}
function setBusy(button, on) {
  button.classList.toggle('busy', on);
  button.disabled = on;
}

// Modal dialog. Actions: [{label, kind, primary, onClick(dlg) -> false keeps it open}]
function openDialog({ title, body, actions = [], wide = false }) {
  const err = h('p', { class: 'form-error', role: 'alert', hidden: true });
  const foot = h('footer', { class: 'dlg-foot' });
  const form = h('form', { class: 'dlg-box' },
    h('header', { class: 'dlg-head' }, h('h2', {}, title),
      h('button', { type: 'button', class: 'icon-btn', 'aria-label': '关闭', onclick: () => dlg.close() }, icon('x'))),
    h('div', { class: 'dlg-body' }, body, err), foot);
  // autofocus on the dialog itself: focus lands on the dialog, not on the close button.
  const dlg = h('dialog', { class: 'dlg' + (wide ? ' wide' : ''), autofocus: true }, form);
  const ctl = { el: dlg, close: () => dlg.close(), error(msg) { err.textContent = msg || ''; err.hidden = !msg; } };
  let primary = null;
  async function run(a, b) {
    ctl.error('');
    const all = [...foot.querySelectorAll('button')];
    all.forEach(x => { x.disabled = true; });
    b.classList.add('busy');
    try {
      const keep = a.onClick ? await a.onClick(ctl) : undefined;
      if (keep !== false) dlg.close();
    } catch (e) {
      ctl.error(errText(e));
    } finally {
      all.forEach(x => { x.disabled = false; });
      b.classList.remove('busy');
    }
  }
  for (const a of actions) {
    const b = h('button', { type: a.primary ? 'submit' : 'button', class: 'btn ' + (a.kind || (a.primary ? 'primary' : '')) }, a.label);
    if (a.primary) primary = { a, b };
    else b.addEventListener('click', () => (a.onClick ? run(a, b) : dlg.close()));
    foot.append(b);
  }
  form.addEventListener('submit', e => { e.preventDefault(); if (primary) run(primary.a, primary.b); });
  dlg.addEventListener('close', () => dlg.remove());
  document.body.append(dlg);
  dlg.showModal();
  // Start with focus on the dialog itself; forms move it to their first field afterwards.
  dlg.tabIndex = -1;
  dlg.focus();
  return ctl;
}
function confirmDialog({ title, text, ok, danger = true, onOk }) {
  return openDialog({
    title, body: h('p', { class: 'confirm-text' }, text),
    actions: [{ label: '取消' }, { label: ok, primary: true, kind: danger ? 'danger solid' : 'primary', onClick: onOk }],
  });
}
const strong = t => h('b', {}, t);

/* ---------------- pages & routing ---------------- */
const PAGES = {
  overview: {
    title: '概览', nav: '概览', ready: () => !!S.overview, load: loadOverview, render: renderOverview,
    actions: () => [btn('刷新', { icon: 'refresh', short: true, onClick: () => showPage('overview') })],
  },
  devices: {
    title: '设备', nav: '设备', ready: () => !!S.devices, load: loadDevices, render: renderDevices,
    actions: () => [S.module?.public_update && btn('下载升级包', { icon: 'download', short: true, onClick: showUpgradePackage }),
      btn('添加设备', { icon: 'plus', kind: 'primary', short: true, onClick: addDevice })].filter(Boolean),
  },
  // Device detail, #/devices/<id>; highlighted as "devices" in the navigation.
  device: {
    title: '设备', navAs: 'devices', ready: () => S.detail?.id === S.deviceId && !!S.devices, load: loadDevice, render: renderDevice,
    actions: () => [btn('刷新', { icon: 'refresh', short: true, onClick: () => showPage('device') })],
  },
  history: {
    title: '推送记录', nav: '记录', ready: () => S.history?.hash === location.hash, load: loadHistory, render: renderHistory,
    actions: () => [btn('刷新', { icon: 'refresh', short: true, onClick: () => showPage('history') })],
  },
  send: { title: '发送测试', nav: '发送', ready: () => !!(S.devices && S.icons), load: loadSend, render: renderSend, keepOnRefresh: true },
  // API tokens and notification icons: everything a script needs to send through XPush.
  access: {
    title: '接入', nav: '接入', ready: () => !!(S.tokens && S.icons), load: loadAccess, render: renderAccess,
    actions: () => accessTab() === 'tokens' ? [btn('新建令牌', { icon: 'plus', kind: 'primary', short: true, onClick: createToken })] : [],
  },
  security: { title: '账号安全', ready: () => !!S.security, load: loadSecurity, render: renderSecurity },
};
async function loadOverview() {
  S.overview = await api('GET', 'overview');
  // Not awaited: GitHub may be slow or unreachable and must not hold up the overview.
  if (!S.updateBusy && Date.now() - S.updateAt > UPDATE_RECHECK_MS) checkUpdate();
}
async function loadTokens() { S.tokens = (await api('GET', 'tokens')).tokens || []; }
// Device data is fetched by several pages at once. Each fetch takes a ticket when it
// starts and only a fetch newer than the one last applied may update the cache, so
// answers arriving out of order never put older data back.
let devicesTicket = 0, devicesApplied = 0;
async function fetchDevices() {
  const ticket = ++devicesTicket;
  const data = await Promise.all([
    api('GET', 'devices'),
    api('GET', 'module').catch(e => (e.code === 'no_module' ? null : undefined)),
    api('GET', 'fcm').catch(() => ({ available: false, devices: [] })),
  ]);
  return { ticket, data };
}
function commitDevices({ ticket, data: [list, mod, fcm] }) {
  if (ticket < devicesApplied) return;
  devicesApplied = ticket;
  S.devices = list.devices || [];
  if (mod !== undefined) S.module = mod;
  S.fcm = fcm;
}
async function loadDevices() { commitDevices(await fetchDevices()); }
let detailRequest = 0;
async function loadDevice() {
  const id = S.deviceId, request = ++detailRequest;
  const [devices, recent] = await Promise.all([fetchDevices(), api('GET', 'history?' + new URLSearchParams({ device: id, size: 5 }))]);
  const fcmList = devices.data[2];
  const entry = fcmList.available ? (fcmList.devices || []).find(x => x.device === id) : null;
  const fcm = entry ? await api('GET', 'fcm/' + encodeURIComponent(id)) : null;
  // Only the newest request may update the cache: an older one, for this device or
  // one the user already left, would put stale rules and state back on screen.
  if (request !== detailRequest) return;
  commitDevices(devices);
  S.detail = { id, recent: recent.items || [], fcm };
}
async function loadIcons() { S.icons = (await api('GET', 'icons')).icons || []; }
async function loadAccess() { await Promise.all([loadTokens(), loadIcons()]); }
async function loadSend() { await Promise.all([loadDevices(), loadIcons()]); }
async function loadSecurity() { S.security = await api('GET', 'security'); }

// Routes: #/<page>[?query]; #/devices/<id> is a device's detail page; the old
// #/tokens and #/icons pages are tabs of #/access now.
function currentPage() {
  const m = location.hash.match(/^#\/([a-z]+)(?:\/([^?]*))?(?:\?|$)/);
  if (!m) return 'overview';
  if (m[1] === 'devices' && m[2]) {
    try { S.deviceId = decodeURIComponent(m[2]); } catch { return 'devices'; }
    return 'device';
  }
  if (m[1] === 'tokens' || m[1] === 'icons') return 'access';
  return Object.hasOwn(PAGES, m[1]) && m[1] !== 'device' ? m[1] : 'overview';
}
const hashParams = () => new URLSearchParams(location.hash.split('?')[1] || '');
function repaint() {
  const p = PAGES[S.page];
  if (p && p.ready()) $('view').replaceChildren(...[p.render()].flat());
}
let pageRequest = 0;
async function showPage(name, { quiet = false } = {}) {
  const request = ++pageRequest;
  const p = PAGES[name];
  const key = name === 'device' ? 'device:' + S.deviceId : name;
  const first = S.pageKey !== key;
  S.page = name;
  S.pageKey = key;
  const navName = p.navAs || name;
  for (const a of document.querySelectorAll('[data-page]')) {
    a.classList.toggle('active', a.dataset.page === navName);
    if (a.dataset.page === navName) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
  }
  $('page-title').textContent = p.title;
  document.title = `${p.title} · XPush 管理后台`;
  $('top-actions').replaceChildren(...(p.actions ? p.actions() : []));
  const view = $('view');
  const had = p.ready();
  if (first || !had) {
    view.replaceChildren(...(had ? [p.render()].flat() : [h('div', { class: 'loading' }, '加载中…')]));
    window.scrollTo(0, 0);
  } else if (!quiet) view.classList.add('stale');
  try {
    await p.load();
    if (request !== pageRequest || S.page !== name) return;
    // Pages holding user input (send) are rendered once from cache and not replaced on refresh.
    if (!(p.keepOnRefresh && had)) repaint();
    // Some header buttons depend on data that just arrived (e.g. whether upgrade packages are public).
    if (p.actions) $('top-actions').replaceChildren(...p.actions());
  } catch (e) {
    if (request !== pageRequest || S.page !== name || ['unauthorized', 'setup_required', 'setup_expired'].includes(e.code)) return;
    if (!had) view.replaceChildren(h('div', { class: 'error-state' }, icon('alert', 28), h('span', {}, errText(e)), btn('重试', { onClick: () => { S.page = S.pageKey = ''; showPage(name); } })));
    else if (!quiet) toast(errText(e), 'bad');
  } finally {
    if (request === pageRequest) view.classList.remove('stale');
  }
}
async function reload(...loaders) {
  await Promise.all(loaders.map(f => f().catch(() => {})));
  repaint();
}

/* ---------------- session ---------------- */
// Auth screen modes: login, code (second step after the password), setup (first run,
// within the setup window), expired (window passed).
function authScreen(mode, message = '', info = false) {
  clearInterval(S.timer);
  clearInterval(S.setupTimer);
  S.page = S.pageKey = '';
  S.history = null;
  S.security = null;
  resetUpdate();
  if (mode !== 'code') S.pendingPw = '';
  document.querySelectorAll('dialog[open]').forEach(d => d.close());
  $('app').hidden = true;
  $('login').hidden = false;
  $('login-form').hidden = mode !== 'login';
  $('code-form').hidden = mode !== 'code';
  $('login-alt').hidden = mode !== 'login' || !passkeyCapable();
  $('passkey-err').hidden = true;
  $('setup-form').hidden = mode !== 'setup';
  $('setup-expired').hidden = mode !== 'expired';
  $('login-sub').textContent = { login: '请输入管理员密码', code: '两步验证', setup: '首次使用，请设置管理员密码', expired: '设置时间已过' }[mode];
  const err = $({ setup: 'setup-err', code: 'code-err' }[mode] || 'login-err');
  err.textContent = message; err.hidden = !message;
  err.classList.toggle('info', info);
  document.title = 'XPush 管理后台';
  const focus = { login: 'login-pw', setup: 'setup-token', code: 'code-input' }[mode];
  if (focus) setTimeout(() => $(focus).focus(), 0);
  // Fetch the challenge ahead of time: Safari only allows WebAuthn calls made directly from a tap.
  if (mode === 'login' && passkeyCapable()) loginOptions(true).catch(() => {});
}
function showLogin(message = '', info = false) { authScreen('login', message, info); }
function showSetup(code, data) {
  if (code === 'setup_expired' || !data || !data.setup_deadline) { authScreen('expired'); return; }
  if (!$('setup-form').hidden && !$('login').hidden) return;
  authScreen('setup');
  const deadline = data.setup_deadline;
  const tick = () => {
    const left = deadline - Date.now();
    if (left <= 0) { authScreen('expired'); return; }
    $('setup-deadline').textContent = `为防止被他人抢先设置，请在 ${fmtClock(deadline)} 前完成（还剩 ${Math.max(1, Math.ceil(left / 60000))} 分钟）。`;
  };
  tick();
  S.setupTimer = setInterval(tick, 15000);
}
function showApp() {
  // A password typed before switching to a passkey must not wait in the hidden form.
  $('login-pw').value = '';
  $('code-input').value = '';
  S.pendingPw = '';
  $('login').hidden = true;
  $('app').hidden = false;
  $('ver').textContent = `管理后台 · v${S.server.version}`;
  S.page = S.pageKey = '';
  showPage(currentPage());
  clearInterval(S.timer);
  S.timer = setInterval(() => {
    if (S.page === 'overview' && document.visibilityState === 'visible' && !document.querySelector('dialog[open]')) showPage('overview', { quiet: true });
  }, 15000);
}
function initThemeControls() {
  const choices = {
    system: { label: '跟随系统', icon: 'auto', next: 'light' },
    light: { label: '浅色', icon: 'sun', next: 'dark' },
    dark: { label: '深色', icon: 'moon', next: 'system' },
  };
  const theme = window.xpTheme;
  const group = $('theme-options');
  const cycles = document.querySelectorAll('.theme-cycle');
  for (const [pref, choice] of Object.entries(choices)) {
    group.append(h('button', {
      type: 'button', 'data-pref': pref, 'aria-label': choice.label, title: choice.label,
      onclick: () => theme.set(pref),
    }, icon(choice.icon, 16)));
  }
  function sync() {
    const pref = theme.pref();
    const label = '外观：' + choices[pref].label;
    for (const button of group.children) button.setAttribute('aria-pressed', button.dataset.pref === pref);
    for (const button of cycles) {
      button.replaceChildren(icon(choices[pref].icon, 20));
      button.title = label;
      button.setAttribute('aria-label', label);
    }
  }
  for (const button of cycles) button.addEventListener('click', () => {
    theme.set(choices[theme.pref()].next);
    toast(button.title);
  });
  window.addEventListener('xpush-theme-change', sync);
  sync();
}
async function boot() {
  initThemeControls();
  for (const el of [$('nav'), $('tabbar')]) {
    el.replaceChildren(...Object.entries(PAGES).filter(([, p]) => p.nav).map(([k, p]) => h('a', { href: '#/' + k, 'data-page': k }, icon(k, 20), h('span', {}, p.nav))));
  }
  for (const link of document.querySelectorAll('.github')) link.prepend(icon('github', 20));
  $('logout').prepend(icon('logout'));
  $('logout-m').append(icon('logout', 20));
  $('sec').prepend(icon('shield'));
  $('sec-m').append(icon('shield', 20));
  $('passkey-btn').prepend(icon('passkey'));
  for (const b of [$('logout'), $('logout-m')]) b.addEventListener('click', logout);
  $('login-form').addEventListener('submit', login);
  $('code-form').addEventListener('submit', verifyCode);
  $('code-input').addEventListener('input', e => {
    if (S.codeMode === 'totp' && /^\d{6}$/.test(e.target.value.replace(/\s/g, '')) && !$('code-btn').disabled) $('code-form').requestSubmit();
  });
  $('code-switch').addEventListener('click', () => codeMode(S.codeMode === 'totp' ? 'recovery' : 'totp'));
  $('code-back').addEventListener('click', () => showLogin());
  $('passkey-btn').addEventListener('click', passkeyLogin);
  $('setup-form').addEventListener('submit', setup);
  window.addEventListener('hashchange', () => { if (!$('app').hidden) showPage(currentPage()); });
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible' && S.page === 'overview' && !$('app').hidden) showPage('overview', { quiet: true });
  });
  try {
    await enterApp();
  } catch (e) {
    if (e.code === 'setup_required' || e.code === 'setup_expired') return; // api() already switched screens
    showLogin(e.code === 'unauthorized' ? '' : errText(e));
  }
}
async function enterApp() {
  const [s, server] = await Promise.all([api('GET', 'session'), api('GET', 'server')]);
  S.server = server;
  S.pwSource = s.password_source || '';
  showApp();
}
async function login(e) {
  e.preventDefault();
  const b = $('login-btn'), pw = $('login-pw'), err = $('login-err');
  err.hidden = true;
  $('passkey-err').hidden = true;
  setBusy(b, true);
  try {
    await api('POST', 'login', { password: pw.value });
    pw.value = '';
    await enterApp();
  } catch (x) {
    if (x.code === 'setup_required' || x.code === 'setup_expired') return;
    err.classList.remove('info');
    if (x.code === 'code_required') {
      const password = pw.value;
      pw.value = '';
      authScreen('code');
      S.pendingPw = password;
      codeMode('totp');
      return;
    }
    err.textContent = errText(x); err.hidden = false;
    pw.select();
  } finally {
    setBusy(b, false);
  }
}
function codeMode(mode) {
  S.codeMode = mode;
  const totp = mode === 'totp', input = $('code-input');
  $('code-label').textContent = totp ? '验证码' : '恢复码';
  $('code-hint').textContent = totp ? '打开验证器 App，输入 XPush 的 6 位验证码。' : '输入保存的恢复码，每个只能用一次。';
  $('code-switch').textContent = totp ? '改用恢复码' : '改用验证码';
  input.inputMode = totp ? 'numeric' : 'text';
  input.autocomplete = totp ? 'one-time-code' : 'off';
  input.maxLength = totp ? 7 : 16;
  input.classList.toggle('recovery-input', !totp);
  input.value = '';
  $('code-err').hidden = true;
  setTimeout(() => input.focus(), 0);
}
async function verifyCode(e) {
  e.preventDefault();
  const b = $('code-btn'), input = $('code-input'), err = $('code-err');
  if (b.disabled) return;
  err.hidden = true;
  setBusy(b, true);
  try {
    const res = await api('POST', 'login', { password: S.pendingPw, code: input.value });
    S.pendingPw = '';
    input.value = '';
    await enterApp();
    if (res && res.recovery_codes_left != null) {
      const n = res.recovery_codes_left;
      if (n > 3) toast(`已用恢复码登录，还剩 ${n} 个`);
      else toast(`已用恢复码登录，只剩 ${n} 个，请在“账号安全”里重新生成`, 'bad');
    }
  } catch (x) {
    if (x.code === 'setup_required' || x.code === 'setup_expired') return;
    if (x.code === 'bad_password') { showLogin('密码已经变了，请重新输入'); return; }
    err.textContent = x.code !== 'bad_code' ? errText(x)
      : S.codeMode === 'totp' ? '验证码不对。请输入 App 里最新的验证码，并确认手机时间准确。' : '恢复码不对，或已经用过';
    err.hidden = false;
    input.select();
  } finally {
    setBusy(b, false);
  }
}

/* ---------------- passkeys (WebAuthn) ---------------- */
const b64e = buf => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
const b64d = s => Uint8Array.from(atob(s.replace(/-/g, '+').replace(/_/g, '/') + '==='.slice((s.length + 3) % 4)), c => c.charCodeAt(0));
// Browsers reject IP addresses as WebAuthn relying party IDs; location.hostname keeps the brackets of IPv6.
const ipHost = host => /^\d+\.\d+\.\d+\.\d+$/.test(host) || host.startsWith('[');
const passkeyCapable = () => !!(window.PublicKeyCredential && navigator.credentials && window.isSecureContext) && !ipHost(location.hostname);
function passkeyError(e, creating) {
  if (e instanceof ApiError) return errText(e);
  switch (e && e.name) {
    case 'NotAllowedError': return creating ? '已取消，或等待超时' : '已取消，或这台设备上没有这个后台的通行密钥';
    case 'InvalidStateError': return '这台设备或这个密码管理器里已经有这个后台的通行密钥了';
    case 'SecurityError': return '当前地址不能使用通行密钥，需要用域名和受信任的证书打开后台';
    case 'AbortError': return '已取消';
    default: return (e && e.message) || String(e);
  }
}
async function loginOptions(fresh = false) {
  const o = S.loginOpts;
  if (!fresh && o && Date.now() - o.at < 240000) return o.data;
  const data = await api('POST', 'login-options');
  S.loginOpts = { data, at: Date.now() };
  return data;
}
async function passkeyLogin() {
  const b = $('passkey-btn'), err = $('passkey-err');
  err.hidden = true;
  $('login-err').hidden = true;
  setBusy(b, true);
  try {
    const o = await loginOptions();
    const cred = await navigator.credentials.get({
      publicKey: { challenge: b64d(o.challenge), rpId: o.rpId, timeout: o.timeout, userVerification: o.userVerification },
    });
    const r = cred.response;
    const passkey = { id: b64e(cred.rawId), client_data: b64e(r.clientDataJSON), authenticator_data: b64e(r.authenticatorData), signature: b64e(r.signature) };
    if (r.userHandle && r.userHandle.byteLength) passkey.user_handle = b64e(r.userHandle);
    S.loginOpts = null;
    await api('POST', 'login', { passkey });
    await enterApp();
  } catch (x) {
    if (x.code === 'setup_required' || x.code === 'setup_expired') return;
    err.textContent = passkeyError(x, false); err.hidden = false;
  } finally {
    setBusy(b, false);
    if (!$('login').hidden && !S.loginOpts) loginOptions().catch(() => {});
  }
}
async function setup(e) {
  e.preventDefault();
  const b = $('setup-btn'), pw = $('setup-pw'), pw2 = $('setup-pw2'), err = $('setup-err');
  const fail = msg => { err.textContent = msg; err.hidden = false; };
  err.hidden = true;
  if ([...pw.value].length < 10) return fail(ERR.invalid_password);
  if (pw.value !== pw2.value) return fail('两次输入的密码不一致');
  setBusy(b, true);
  try {
    const res = await api('POST', 'setup', { password: pw.value, token: $('setup-token').value.trim() });
    $('setup-token').value = '';
    pw.value = pw2.value = '';
    clearInterval(S.setupTimer);
    // With two-step verification still on, setup only saves the password; log in with it plus a code.
    if (res && res.login_required) { showLogin('密码已设置。两步验证仍然开启，请用新密码和验证码登录。', true); return; }
    await enterApp();
    toast('管理员密码已设置');
  } catch (x) {
    if (x.code === 'already_set') showLogin(ERR.already_set);
    else if (x.code === 'setup_expired') authScreen('expired');
    else fail(errText(x));
  } finally {
    setBusy(b, false);
  }
}
function changePassword() {
  const pw = () => h('input', { type: 'password', required: true, autocomplete: 'new-password', minlength: 10 });
  const cur = h('input', { type: 'password', required: true, autocomplete: 'current-password' });
  const code = S.security && S.security.totp.enabled ? codeInput() : null;
  const next = pw(), again = pw();
  openDialog({
    title: '修改管理员密码',
    body: h('div', { class: 'stack' }, field('当前密码', cur), code ? field('两步验证码', code, CODE_HINT) : null,
      field('新密码', next, '至少 10 个字符。'), field('再输入一次新密码', again),
      h('p', { class: 'field-hint' }, '修改后，其他浏览器和设备上的登录会全部失效。')),
    actions: [{ label: '取消' }, {
      label: '修改', primary: true, onClick: async () => {
        if ([...next.value].length < 10) throw new Error(ERR.invalid_password);
        if (next.value !== again.value) throw new Error('两次输入的新密码不一致');
        await api('POST', 'password', code ? { current: cur.value, new: next.value, code: code.value } : { current: cur.value, new: next.value });
        toast('密码已修改，其他设备上的登录已失效');
        reload(loadSecurity);
      },
    }],
  });
  setTimeout(() => cur.focus(), 0);
}
async function logout() {
  try { await api('POST', 'logout'); } catch { /* cookie is cleared server-side either way */ }
  S.overview = S.tokens = S.devices = S.icons = S.security = null;
  showLogin();
}

/* ---------------- account security ---------------- */
const CODE_HINT = '验证器 App 里的 6 位验证码，也可以输入恢复码。';
const codeInput = () => h('input', { type: 'text', class: 'mono', required: true, autocomplete: 'one-time-code', maxlength: 16, spellcheck: 'false' });
// Password, plus a code once two-step verification is on: required for every security change.
function reauthFields() {
  const pw = h('input', { type: 'password', required: true, autocomplete: 'current-password' });
  const code = S.security && S.security.totp.enabled ? codeInput() : null;
  return {
    el: [field('管理员密码', pw), code ? field('两步验证码', code, CODE_HINT) : null],
    value: () => (code ? { password: pw.value, code: code.value } : { password: pw.value }),
    focus: () => setTimeout(() => pw.focus(), 0),
  };
}
function renderSecurity() {
  const s = S.security;
  return h('div', { class: 'sec' }, passwordCard(s), totpCard(s), passkeyCard(s));
}
function passwordCard(s) {
  const config = s.password_source === 'config';
  return h('section', { class: 'card' }, cardHead('管理员密码'),
    h('div', { class: 'sec-body' },
      h('p', { class: 'sec-text' }, config
        ? ['密码由服务器 ', h('code', {}, 'config.toml'), ' 里的 ', h('code', {}, 'admin_password_hash'), ' 管理，请在那里修改。']
        : '用于登录后台，也用于确认下面这些安全设置的修改。改密码后，其他浏览器和设备上的登录会失效。'),
      config ? null : h('div', { class: 'sec-actions' }, btn('修改密码', { icon: 'lock', onClick: changePassword }))));
}
function totpCard(s) {
  const t = s.totp;
  const head = cardHead('两步验证', null, t.enabled ? badge('ok', 'check', '已开启') : badge('', null, '未开启'));
  if (!t.enabled) {
    return h('section', { class: 'card' }, head, h('div', { class: 'sec-body' },
      h('p', { class: 'sec-text' }, '开启后，用密码登录还要输入手机验证器 App 里的 6 位验证码，即使密码泄露，别人也登录不了。Google Authenticator、Microsoft Authenticator、1Password 等都可以用。'),
      h('div', { class: 'sec-actions' }, btn('开启两步验证', { kind: 'primary', icon: 'shield', onClick: enableTotp }))));
  }
  const left = t.recovery_codes_left;
  return h('section', { class: 'card' }, head, h('div', { class: 'sec-body' },
    h('p', { class: 'sec-text' }, '用密码登录时需要输入验证码，用通行密钥登录不需要。'),
    h('p', { class: 'sec-text' }, '剩余恢复码 ', strong(String(left)), ' 个。手机丢失或换机时，可以用恢复码代替验证码登录，每个只能用一次。'),
    left <= 3 ? banner('warn', left ? `恢复码只剩 ${left} 个，建议重新生成。` : '恢复码已经用完。手机丢失时将无法用密码登录，请重新生成。') : null,
    h('div', { class: 'sec-actions' },
      btn('重新生成恢复码', { icon: 'rotate', onClick: regenCodes }),
      btn('关闭两步验证', { kind: 'danger', onClick: disableTotp }))));
}
function passkeyCard(s) {
  let blocker = null, warning = null;
  if (!s.passkey_rp_id) blocker = '用 IP 地址打开后台时不能使用通行密钥。请从域名入口打开后台，比如 nginx 反代的地址，再来添加。';
  else if (!passkeyCapable()) blocker = '这个浏览器不支持通行密钥。';
  else if (S.server && S.server.access && S.server.access.tls === 'pinned') {
    warning = '当前地址用的是服务器自签的证书。除非这台设备已经信任这张证书，浏览器不允许在这里使用通行密钥，请从有正式证书的域名入口打开后台。';
  }
  const list = s.passkeys;
  const can = !blocker && list.length < 20;
  return h('section', { class: 'card' }, cardHead('通行密钥', list.length ? `${list.length} 个` : null),
    h('div', { class: 'sec-body' },
      h('p', { class: 'sec-text' }, '用指纹、面容或设备锁屏密码直接登录，不用输入密码和验证码。通行密钥保存在你的设备或密码管理器里，只能在添加时所用的域名上使用。'),
      blocker ? banner('', blocker) : warning ? banner('warn', warning) : null),
    list.length ? h('div', { class: 'pk-list' }, list.map(p => passkeyRow(p, s))) : null,
    can ? h('div', { class: 'sec-foot' }, btn('添加通行密钥', { kind: list.length ? '' : 'primary', icon: 'plus', onClick: addPasskey })) : null);
}
function passkeyRow(p, s) {
  const current = !!s.session && s.session.passkey_id === p.id;
  const meta = [`添加于 ${fmtDate(p.created_at)}`, p.last_used_at ? `最近使用 ${ago(p.last_used_at)}` : '从未使用', p.backup_eligible ? '可同步' : '仅存于一台设备'];
  return h('div', { class: 'pk' },
    h('div', { class: 'pk-icon' }, icon('passkey', 20)),
    h('div', { class: 'pk-main' },
      h('div', { class: 'row-title' }, h('span', {}, p.name), current ? badge('accent', null, '当前登录') : null),
      h('small', {}, meta.join(' · ')),
      p.rp_id !== s.passkey_rp_id ? h('small', {}, `只能在 ${p.rp_id} 上使用`) : null),
    h('div', { class: 'pk-actions' },
      btn('重命名', { kind: 'sm', icon: 'edit', onClick: () => renamePasskey(p) }),
      btn('删除', { kind: 'sm danger', onClick: () => deletePasskey(p, current) })));
}
async function enableTotp() {
  let sec;
  try { sec = await api('POST', 'totp/secret'); } catch (e) { toast(errText(e), 'bad'); return; }
  if ($('app').hidden) return;
  const code = h('input', { type: 'text', class: 'mono', inputmode: 'numeric', autocomplete: 'one-time-code', maxlength: 7, required: true, spellcheck: 'false' });
  const pw = h('input', { type: 'password', required: true, autocomplete: 'current-password' });
  const key = codeBox(sec.secret.replace(/(.{4})(?=.)/g, '$1 '), 'secret');
  key.dataset.text = sec.secret;
  const touch = window.matchMedia('(pointer: coarse)').matches;
  let qr = null;
  try { qr = qrSVG(sec.uri, 168, '两步验证二维码'); } catch { /* very long host names do not fit; the key below still works */ }
  openDialog({
    title: '开启两步验证', wide: true,
    body: [
      h('div', { class: 'totp-setup' + (qr ? '' : ' no-qr') },
        qr ? h('div', { class: 'pkg-qr' }, qr) : null,
        h('div', { class: 'stack' },
          h('ol', { class: 'steps' },
            h('li', {}, qr ? '在手机上打开验证器 App，扫描二维码添加 XPush。' : '在手机上打开验证器 App，用下面的密钥添加 XPush。'),
            h('li', {}, '在下面输入 App 显示的 6 位验证码和管理员密码。')),
          field('无法扫码时，在 App 里手动输入密钥', key),
          touch ? h('a', { class: 'btn sm', href: sec.uri }, '用这台设备上的验证器打开') : null)),
      h('div', { class: 'form-grid' }, field('验证码', code), field('管理员密码', pw)),
      h('p', { class: 'field-hint' }, '开启后，其他浏览器和设备上的登录会失效，需要重新登录。'),
    ],
    actions: [{ label: '取消' }, {
      label: '开启', primary: true, onClick: async () => {
        let res;
        try {
          res = await api('POST', 'totp', { password: pw.value, secret: sec.secret, code: code.value });
        } catch (e) {
          if (e.code === 'bad_code') throw new Error('验证码不对。请输入 App 里最新的验证码，并确认手机时间准确。');
          throw e;
        }
        reload(loadSecurity);
        setTimeout(() => showRecoveryCodes(res.recovery_codes, true), 0);
      },
    }],
  });
  setTimeout(() => code.focus(), 0);
}
function download(text, name) {
  const url = URL.createObjectURL(new Blob([text], { type: 'text/plain;charset=utf-8' }));
  const a = h('a', { href: url, download: name });
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}
function showRecoveryCodes(codes, enabled) {
  if ($('app').hidden) return; // logged out while the request was in flight
  const text = codes.join('\n');
  const file = `XPush 管理后台恢复码\n${location.host}\n生成于 ${fmtFull(Date.now())}\n\n${text}\n\n每个恢复码只能用一次。重新生成后，这些码全部作废。\n`;
  openDialog({
    title: enabled ? '两步验证已开启' : '新的恢复码',
    body: [
      banner('warn', strong('恢复码只显示这一次。'), '手机丢失或换机时，可以用恢复码代替验证码登录，每个只能用一次。请存进密码管理器或打印出来，不要和手机放在一起。'),
      h('div', { class: 'recovery' }, codes.map(c => h('span', {}, c))),
      h('div', { class: 'sec-actions' },
        btn('复制', { kind: 'sm', icon: 'copy', onClick: () => copy(text, '恢复码已复制') }),
        btn('下载', { kind: 'sm', icon: 'download', onClick: () => download(file, `xpush-recovery-codes-${location.hostname}.txt`) })),
    ],
    actions: [{ label: '我已保存', primary: true }],
  });
}
function disableTotp() {
  const f = reauthFields();
  openDialog({
    title: '关闭两步验证',
    body: [h('p', { class: 'confirm-text' }, '关闭后，只用密码就能登录，现有的恢复码全部作废。'), f.el],
    actions: [{ label: '取消' }, {
      label: '关闭两步验证', primary: true, kind: 'danger solid', onClick: async () => {
        await api('POST', 'totp/disable', f.value());
        toast('两步验证已关闭');
        reload(loadSecurity);
      },
    }],
  });
  f.focus();
}
function regenCodes() {
  const f = reauthFields();
  openDialog({
    title: '重新生成恢复码',
    body: [h('p', { class: 'confirm-text' }, '生成 10 个新的恢复码，旧的恢复码立即作废。'), f.el],
    actions: [{ label: '取消' }, {
      label: '生成', primary: true, onClick: async () => {
        const res = await api('POST', 'totp/recovery-codes', f.value());
        reload(loadSecurity);
        setTimeout(() => showRecoveryCodes(res.recovery_codes, false), 0);
      },
    }],
  });
  f.focus();
}
function defaultPasskeyName() {
  const ua = navigator.userAgent;
  if (/iPhone/.test(ua)) return 'iPhone';
  if (/iPad/.test(ua)) return 'iPad';
  if (/Android/.test(ua)) return 'Android 手机';
  if (/Macintosh/.test(ua)) return 'Mac';
  if (/Windows/.test(ua)) return 'Windows 电脑';
  if (/Linux/.test(ua)) return 'Linux 电脑';
  return '通行密钥';
}
function addPasskey() {
  const name = h('input', { type: 'text', maxlength: 40, required: true, value: defaultPasskeyName(), autocomplete: 'off' });
  const f = reauthFields();
  openDialog({
    title: '添加通行密钥',
    body: [field('名称', name, '方便以后辨认，比如设备或密码管理器的名字。'), f.el],
    actions: [{ label: '取消' }, {
      label: '下一步', primary: true, onClick: async () => {
        const label = name.value.trim();
        if (!label) throw new Error(ERR.invalid_name);
        const options = await api('POST', 'passkeys/options', f.value());
        setTimeout(() => createPasskey(label, options), 0);
      },
    }],
  });
  setTimeout(() => name.select(), 0);
}
// Second step in its own dialog: navigator.credentials.create() must run straight from a click.
function createPasskey(name, o) {
  if ($('app').hidden) return;
  openDialog({
    title: '添加通行密钥',
    body: h('p', { class: 'confirm-text' }, '点“创建”后，按浏览器的提示用指纹、面容或设备锁屏密码完成。也可以选择存到手机或密码管理器里。'),
    actions: [{ label: '取消' }, {
      label: '创建', primary: true, onClick: async () => {
        let cred;
        try {
          cred = await navigator.credentials.create({
            publicKey: {
              ...o, challenge: b64d(o.challenge), user: { ...o.user, id: b64d(o.user.id) },
              excludeCredentials: (o.excludeCredentials || []).map(c => ({ ...c, id: b64d(c.id) })),
            },
          });
        } catch (e) {
          throw new Error(passkeyError(e, true));
        }
        const r = cred.response;
        const pub = r.getPublicKey ? r.getPublicKey() : null;
        if (!pub) throw new Error('浏览器没有给出这个通行密钥的公钥，可能是浏览器版本太旧，或密钥算法不受支持。');
        const credential = {
          id: b64e(cred.rawId), client_data: b64e(r.clientDataJSON), authenticator_data: b64e(r.getAuthenticatorData()),
          public_key: b64e(pub), algorithm: r.getPublicKeyAlgorithm(),
        };
        if (r.getTransports) credential.transports = r.getTransports();
        try {
          await api('POST', 'passkeys', { name, credential });
        } catch (e) {
          // The server retires the challenge once it sees it, so retrying this dialog cannot succeed.
          if (e.code === 'unauthorized') return;
          toast(`没有添加成功：${errText(e)}`, 'bad');
          return;
        }
        toast('通行密钥已添加');
        reload(loadSecurity);
      },
    }],
  });
}
function renamePasskey(p) {
  const name = h('input', { type: 'text', maxlength: 40, required: true, value: p.name, autocomplete: 'off' });
  openDialog({
    title: '重命名通行密钥', body: field('名称', name),
    actions: [{ label: '取消' }, {
      label: '保存', primary: true, onClick: async () => {
        await api('PATCH', `passkeys/${p.id}`, { name: name.value.trim() });
        toast('已保存');
        reload(loadSecurity);
      },
    }],
  });
  setTimeout(() => name.select(), 0);
}
function deletePasskey(p, current) {
  confirmDialog({
    title: '删除通行密钥', ok: '删除',
    text: ['删除“', strong(p.name), '”后就不能再用它登录，用它登录的会话也会退出', current ? '，包括当前这个' : '',
      '。设备或密码管理器里存的通行密钥不会跟着删除，可以在那里手动移除。'],
    onOk: async () => {
      await api('DELETE', `passkeys/${p.id}`);
      if (current) { showLogin('通行密钥已删除，请重新登录。', true); return; }
      toast('通行密钥已删除');
      reload(loadSecurity);
    },
  });
}

/* ---------------- overview ---------------- */
function tile(label, [value, unit], sub, tone) {
  return h('section', { class: 'card tile' },
    h('div', { class: 'tile-label' }, label),
    h('div', { class: 'tile-value' }, value, unit ? h('small', {}, unit) : null),
    h('div', { class: 'tile-sub ' + (tone || '') }, sub));
}
function renderOverview() {
  const o = S.overview, st = o.stats, lat = st.latency_ms || {};
  const failed = sum(Object.values(st.failures || {}));
  const pending = sum(o.devices.map(d => d.pending - (d.pending_fcm || 0)));
  const online = o.devices.filter(d => d.online).length;
  const rate = st.sent ? Math.min(1, st.delivered / st.sent) : null;
  const pct = rate == null ? ['—', ''] : [rate === 1 ? '100' : (rate * 100).toFixed(1), '%'];
  const notice = updateBanner();
  // FCM relays are counted apart from API pushes; the chart can switch between the two.
  const fcm = o.fcm?.available && (o.fcm.devices || []).length ? o.fcm : null;
  const mode = fcm && S.chartMode === 'fcm' ? 'fcm' : 'api';
  // Receipts and their outcomes land in different hours, so the FCM view plots receipts only.
  const series = mode === 'fcm' ? fcm.series.map(x => ({ t: x.t, sent: x.recv, delivered: x.recv, failed: 0, removed: 0 })) : o.series;
  const toggle = fcm && segmented([['api', 'API 推送'], ['fcm', 'FCM 代收']], mode, v => { S.chartMode = v; repaint(); }, '图表内容');
  return [
    h('div', { id: 'update-banner', hidden: !notice.length }, notice),
    h('div', { class: 'tiles' },
      tile('24 小时推送', [fmtNum(st.sent), '条'], `送达 ${fmtNum(st.delivered)} · 失败 ${fmtNum(failed)}` + (st.removed ? ` · 发送前撤回 ${fmtNum(st.removed)}` : '')),
      tile('送达率', pct, pending ? `${pending} 条等待送达` : '没有积压', pending ? 'warn' : ''),
      tile('送达延迟中位数', msParts(lat.p50), `95% 在 ${fmtMs(lat.p95)} 内 · 最长 ${fmtMs(lat.max)}`),
      tile('设备在线', [String(online), `/ ${o.devices.length}`],
        !o.devices.length ? '还没有设备' : online === o.devices.length ? '全部在线' : `${o.devices.length - online} 台离线`,
        !o.devices.length ? '' : online === o.devices.length ? 'ok' : 'warn')),
    // Two independent columns so a short card never leaves a gap beside a tall one.
    h('div', { class: 'ov' },
      h('div', { class: 'col' },
        h('section', { class: 'card' }, cardHead('最近 24 小时', toggle ? null : `共 ${fmtNum(sum(series.map(d => d.sent)))} 条`, toggle),
          chart24(series, mode === 'fcm' ? { total: '代收', empty: '最近 24 小时没有代收 FCM 消息', single: true } : undefined)),
        recentCard(o.recent)),
      h('div', { class: 'col' }, devicesCard(o.devices, o.fcm), failuresCard(st.failures), serverCard(o.server, o.fcm))),
  ];
}
// Segmented control: one pressed button out of a few; used for chart modes, tabs and FCM rules.
function segmented(choices, value, onPick, label, disabled = false) {
  return h('div', { class: 'seg', role: 'group', 'aria-label': label }, choices.map(([v, text, title]) => h('button', {
    type: 'button', 'aria-pressed': String(v === value), title, disabled,
    onclick: e => { if (v !== value && !e.currentTarget.disabled) onPick(v, e.currentTarget); },
  }, text)));
}
// Devices with their FCM takeover state. Every row opens the device; the FCM line jumps
// straight to its takeover section.
function devicesCard(devs, fcm) {
  const entries = fcm?.available ? fcm.devices || [] : [];
  const relayed = sum(entries.map(e => e.totals?.recv));
  const card = h('section', { class: 'card' }, cardHead(entries.length ? '设备与 FCM' : '设备',
    entries.length ? `24 小时代收 ${fmtNum(relayed)} 条` : null, entries.length ? null : h('a', { href: '#/devices', class: 'hint' }, '管理')));
  if (!devs.length) {
    card.append(empty('devices', '还没有设备', '添加一台手机后才能收到推送。', h('a', { class: 'btn primary', href: '#/devices' }, '去添加')));
    return card;
  }
  const now = Date.now();
  for (const d of devs) {
    const e = entries.find(x => x.device === d.id);
    const href = '#/devices/' + encodeURIComponent(d.id);
    card.append(h('a', { class: 'mini', href: fcmTrouble(e) ? href + '?s=fcm' : href },
      h('span', { class: 'dot ' + (d.online ? 'ok' : ''), title: d.online ? '在线' : '离线' }),
      h('div', { class: 'mini-main' }, h('b', {}, d.name || d.id),
        h('small', {}, d.online ? `在线 · 已连接 ${dur(now - d.connected_since)}`
          : lastSeen(d) ? `离线 · 最后在线 ${ago(lastSeen(d))}` : '离线 · 从未连接', d.client?.version ? ' · ' + versionLabel(d.client.version) : ''),
        fcm?.available && h('span', { class: 'mini-fcm' }, fcmBadge(e ? fcmState(e) : 'off'), e?.enabled ? h('small', {}, `代收 ${fmtNum(e.totals?.recv || 0)} 条`) : null)),
      h('div', { class: 'mini-side' }, h('small', {}, apiPending(d) ? '待送达' : '平均心跳'),
        h('b', {}, apiPending(d) ? `${apiPending(d)} 条` : fmtInterval(d.avg_interval_ms)))));
  }
  return card;
}
// Pushes still queued for a device, without relayed FCM (normal-priority ones wait for a heartbeat).
const apiPending = d => Math.max(0, (d.pending || 0) - (d.pending_fcm || 0));
function stateBadge(r, cancel) {
  if (r.recall_result === 'replaced') return badge('', 'minus', '已被替换');
  switch (r.state) {
    case 'recalled': return badge('', 'undo', '已撤回', recallText[r.recall_result]);
    case 'delivered': return badge('ok', 'check', `${cancel ? '已撤回' : '已送达'} · ${fmtMs(r.latency_ms)}`);
    case 'failed': return badge('bad', 'alert', resultText(r.result), r.result);
    case 'pending': return badge('warn', 'clock', '等待送达');
    default: return badge('', 'minus', '未送达', '已过期、被同一替换标识的新消息替换，或设备已作废');
  }
}
const recallText = {
  removed: '已从服务器删除，手机不会收到',
  recalled: '已排入撤回指令，手机连接后执行',
  replaced: '已被新通知替换，无需撤回',
  not_delivered: '没有送达过，无需撤回',
};
async function recallPush(id, button) {
  setBusy(button, true);
  try {
    const res = await api('POST', 'cancel', { id });
    const counts = new Map();
    for (const state of Object.values(res.devices)) counts.set(state, (counts.get(state) || 0) + 1);
    toast([...counts].map(([state, n]) => `${n} 台设备：${recallText[state]}`).join('；'));
    if (S.page) await showPage(currentPage());
  } catch (e) {
    toast(errText(e), 'bad');
  } finally {
    setBusy(button, false);
  }
}
function recentCard(items) {
  return h('section', { class: 'card' }, cardHead('最近推送', null, h('a', { class: 'hint', href: '#/history?source=api' }, '全部记录')),
    items.length ? historyFeed(items, false) : emptyHistory());
}
function emptyHistory() {
  return empty('bell', '还没有推送记录', '发一条测试推送看看效果。', h('a', { class: 'btn primary', href: '#/send' }, '去发送'));
}
function historyFeed(items, allowRecall) {
  return h('div', { class: 'feed' }, items.map(r => {
    const cancel = r.op === 'cancel', relayed = r.op === 'fcm';
    const name = r.pkg ? appName(r.pkg) : '未记录应用';
    const details = [r.pkg, relayed ? 'FCM 代收' : r.token && `来自 ${r.token}`, `${r.device} #${r.seq}`, r.state === 'failed' && r.result].filter(Boolean).join(' · ');
    const canRecall = allowRecall && r.op === 'post' && r.id && !r.recall_result && ['delivered', 'pending'].includes(r.state);
    return h('div', { class: 'feed-item' },
      h('div', { class: 'feed-time', title: fmtFull(r.ts) }, fmtClock(r.ts), h('small', {}, dayLabel(r.ts))),
      h('div', { class: 'feed-main' }, h('b', { class: r.pkg ? null : 'none' }, cancel ? '撤回 · ' + name : name, relayed && h('span', { class: 'tag' }, 'FCM')),
        h('small', { title: details }, details)),
      h('div', { class: 'feed-actions' }, stateBadge(r, cancel), canRecall && btn('撤回', {
        kind: 'sm', title: '撤回这条推送在所有目标设备上的通知', onClick: e => recallPush(r.id, e.currentTarget),
      })));
  }));
}

const historyStates = { delivered: '已送达', failed: '失败', pending: '等待送达', recalled: '已撤回', dropped: '未送达' };
const historySources = { api: 'API 推送', fcm: 'FCM 代收' };
function historyParams() {
  const input = new URLSearchParams(location.hash.split('?')[1]);
  const params = new URLSearchParams();
  const page = Number(input.get('page'));
  params.set('page', Number.isSafeInteger(page) && page > 0 ? page : 1);
  for (const key of ['device', 'state', 'pkg', 'source']) {
    const value = input.get(key);
    if (value && (key !== 'state' || Object.hasOwn(historyStates, value)) && (key !== 'source' || Object.hasOwn(historySources, value))) params.set(key, value);
  }
  return params;
}
async function loadHistory() {
  const hash = location.hash, request = pageRequest, params = historyParams();
  const [data, list] = await Promise.all([api('GET', 'history?' + params), api('GET', 'devices')]);
  if (request !== pageRequest || S.page !== 'history' || hash !== location.hash) return;
  const pages = Math.max(1, Math.ceil(data.total / data.size));
  if (data.page > pages) {
    params.set('page', pages);
    location.replace('#/history?' + params);
    return;
  }
  S.history = { hash, data, devices: list.devices, pages };
}
function renderHistory() {
  const { data, devices, pages } = S.history;
  const params = historyParams();
  function go(page, key, value) {
    const next = new URLSearchParams(params);
    next.set('page', page);
    if (key) {
      if (value) next.set(key, value);
      else next.delete(key);
    }
    location.hash = '#/history?' + next;
  }
  function filter(key, label, choices) {
    const selected = params.get(key) || '';
    if (selected && !choices.some(([v]) => v === selected)) choices.push([selected, selected]);
    return h('select', { 'aria-label': label, value: selected, onchange: e => go(1, key, e.target.value) },
      opt('', '全部' + label), choices.map(([v, text]) => opt(v, text)));
  }
  const filtered = ['device', 'state', 'pkg', 'source'].some(k => params.has(k));
  const source = segmented([['', '全部'], ...Object.entries(historySources)], params.get('source') || '', v => go(1, 'source', v), '来源');
  return [h('section', { class: 'card' },
    h('div', { class: 'history-source' }, source,
      h('span', { class: 'field-hint' }, 'API 推送是你通过接口或后台发的；FCM 代收是服务器替手机收下、再转给应用的 Google 推送。')),
    h('div', { class: 'history-filters' },
      filter('device', '设备', devices.map(d => [d.id, d.name || d.id])),
      filter('state', '状态', Object.entries(historyStates)),
      filter('pkg', '应用', data.packages.map(pkg => [pkg, appName(pkg)]))),
    data.items.length ? historyFeed(data.items, true) : filtered
      ? empty('history', '没有符合条件的记录', '', h('a', { class: 'btn', href: '#/history' }, '清除筛选')) : emptyHistory(),
    data.total > 0 && h('footer', { class: 'history-pages' }, h('span', {}, `第 ${data.page} / ${pages} 页 · 共 ${fmtNum(data.total)} 条`),
      pages > 1 && h('div', { class: 'form-actions' },
        btn('上一页', { kind: 'sm', disabled: data.page === 1, onClick: () => go(data.page - 1) }),
        btn('下一页', { kind: 'sm', disabled: data.page === pages, onClick: () => go(data.page + 1) })))),
    h('small', { class: 'field-hint' }, `记录保留 ${data.retention_days} 天`)];
}
function failuresCard(f) {
  const entries = Object.entries(f || {}).sort((a, b) => b[1] - a[1]);
  const card = h('section', { class: 'card' }, cardHead('失败原因', '24 小时'));
  if (!entries.length) card.append(h('div', { class: 'card-body' }, h('div', { class: 'ok-line' }, icon('check'), '没有失败')));
  else card.append(h('div', { class: 'reasons' }, entries.map(([k, v]) => h('div', { class: 'reason' }, h('span', {}, resultText(k)), h('code', {}, k), h('b', {}, fmtNum(v))))));
  return card;
}
const accessErrors = {
  unknown_certificate: '从这个地址看到的证书既不是本服务的，也不是公共 CA 签发的有效证书，手机无法校验。请改用服务器 IP 地址打开后台，或检查反代的证书。',
  tls13_required: '这个地址不支持 TLS 1.3，手机无法连接。请在反代上开启 TLS 1.3。',
};
const fallbackNote = '未能连回本地址确认证书，按地址类型判断';
function serverCard(s, fcm) {
  const access = S.server.access;
  const address = access.error ? accessErrors[access.error]
    : access.tls === 'pinned' ? '直连，按公钥指纹校验' : '经反代，按公共证书校验';
  return h('section', { class: 'card' }, cardHead('服务器'), h('div', { class: 'card-body' }, h('dl', { class: 'kv' },
    h('dt', {}, '当前地址'), h('dd', {}, address, !access.checked && h('small', { class: 'fingerprint-hint' }, fallbackNote)),
    h('dt', {}, '版本'), h('dd', {}, `v${S.server.version}`, updateStatus()),
    h('dt', {}, '公钥指纹'), h('dd', {}, h('span', { class: 'fingerprint' }, S.server.pin),
      btn('复制', { kind: 'sm', icon: 'copy', onClick: () => copy(S.server.pin, '已复制公钥指纹') })),
    h('dt', {}, '证书指纹'), h('dd', {}, h('span', { class: 'fingerprint' }, S.server.cert_sha256),
      h('small', { class: 'fingerprint-hint' }, '直连时可与浏览器证书详情中的 SHA-256 指纹核对。')),
    h('dt', {}, 'FCM 接管'), h('dd', {}, fcm?.available ? '已启用' : ['服务器未启用 ', h('button', { type: 'button', class: 'link-btn', onclick: showFCMSetup }, '如何启用')]),
    h('dt', {}, '已运行'), h('dd', { title: fmtFull(s.started_at) }, dur(Date.now() - s.started_at)),
    h('dt', {}, '接口限流'), h('dd', {}, `每个令牌 ${fmtNum(s.rate_limit_per_min)} 次/分钟`),
    h('dt', {}, '队列上限'), h('dd', {}, `每台设备 ${fmtNum(s.queue_limit)} 条`),
    h('dt', {}, '数据库'), h('dd', {}, fmtBytes(s.db_bytes)))));
}

/* ---------------- update check ---------------- */
// The server asks GitHub for new releases only when this page requests it and caches the
// answer, so the overview fires one request per load at most once an hour.
const UPDATE_RECHECK_MS = 3600000;
const UPDATE_DISMISSED_KEY = 'xpush.updateDismissed';
const updateErrors = { network: '连不上 GitHub', rate_limited: 'GitHub 限制了这台服务器的查询次数，稍后再试', bad_response: 'GitHub 返回的内容无法识别' };
async function checkUpdate(refresh = false) {
  if (S.updateBusy) return;
  const gen = S.updateGen;
  S.updateBusy = true;
  S.updateManual = refresh;
  syncUpdate();
  try {
    const r = await api('GET', refresh ? 'update?refresh=1' : 'update');
    if (gen !== S.updateGen) return;
    // A proxy error page can arrive as 200 without JSON; keep the previous answer then.
    if (!r || typeof r.enabled !== 'boolean') throw new Error('服务器返回的内容无法识别');
    S.update = r;
    S.updateErr = '';
  } catch (e) {
    if (gen !== S.updateGen) return;
    S.updateErr = errText(e);
    if (S.update === undefined) S.update = null;
  } finally {
    if (gen === S.updateGen) {
      S.updateBusy = S.updateManual = false;
      S.updateAt = Date.now();
      syncUpdate();
    }
  }
}
// A new session asks again; answers still in flight from the old one are dropped.
function resetUpdate() {
  S.updateGen++;
  S.update = undefined;
  S.updateBusy = S.updateManual = false;
  S.updateErr = '';
  S.updateAt = 0;
}
// Status after the version number. Nothing is shown until the first answer arrives, so a
// server with the check turned off never flashes a "checking" note.
function updateStatus() {
  const note = h('span', { class: 'update-note' });
  const check = btn('检查', { kind: 'sm', icon: 'rotate', title: '向 GitHub 查询新版本', onClick: () => checkUpdate(true) });
  const el = h('span', { class: 'update-status', id: 'update-status' }, note, check);
  fillUpdateStatus(el);
  return el;
}
function fillUpdateStatus(el) {
  const u = S.update, [note, check] = el.children;
  el.hidden = u === undefined || u?.enabled === false;
  // Stay enabled while busy so keyboard focus is kept; checkUpdate ignores repeated clicks.
  // The hourly recheck runs quietly and keeps showing the previous answer.
  const checking = S.updateBusy && S.updateManual;
  check.classList.toggle('busy', checking);
  check.setAttribute('aria-disabled', String(S.updateBusy));
  if (checking) note.replaceChildren(h('small', { class: 'muted' }, '正在检查更新…'));
  else if (u?.newer && u.latest) note.replaceChildren(h('button', { type: 'button', class: 'link-btn update-link', onclick: showUpdate }, '有新版本 ' + versionLabel(u.latest)));
  else if (S.updateErr || u?.error) note.replaceChildren(h('small', { class: 'muted', title: S.updateErr || updateErrors[u.error] || u.error }, '检查更新失败'));
  else if (!u?.latest) note.replaceChildren(h('small', { class: 'muted' }, '没有查到正式版'));
  else note.replaceChildren(h('small', { class: 'muted' }, '已是最新'));
}
function updateDismissed(version) {
  if (S.updateHidden === version) return true;
  try { return localStorage.getItem(UPDATE_DISMISSED_KEY) === version; } catch { return false; }
}
function updateBanner() {
  const u = S.update;
  if (!u?.newer || !u.latest || updateDismissed(u.latest)) return [];
  return [h('div', { class: 'banner update-banner' }, icon('info'),
    h('span', { class: 'update-banner-text' }, `XPush ${versionLabel(u.latest)} 已发布`),
    btn('查看更新', { kind: 'sm primary', onClick: showUpdate }),
    h('button', { type: 'button', class: 'icon-btn', title: '不再提示这个版本', 'aria-label': '不再提示这个版本', onclick: () => dismissUpdate(u.latest) }, icon('x', 16)))];
}
function dismissUpdate(version) {
  S.updateHidden = version;
  try { localStorage.setItem(UPDATE_DISMISSED_KEY, version); } catch { /* Hidden for this page only. */ }
  syncUpdate();
}
// Update the overview in place: a full repaint would reset the cards' state.
function syncUpdate() {
  const status = $('update-status');
  if (status) fillUpdateStatus(status);
  const slot = $('update-banner');
  if (slot) {
    const kids = updateBanner();
    slot.replaceChildren(...kids);
    slot.hidden = !kids.length;
  }
}
function showUpdate() {
  const u = S.update;
  if (!u?.newer || !u.latest) return;
  const releases = (u.releases || []).filter(r => r && r.version);
  const body = [];
  // The server lists at most 10 newer releases.
  if (releases.length >= 10) {
    body.push(h('p', { class: 'confirm-text' }, `当前是 ${versionLabel(u.current)}，之后发布的版本较多，这里只列出最近 10 个，更早版本的说明请到 `,
      h('a', { href: 'https://github.com/Pandaver/xpush/releases', target: '_blank', rel: 'noopener noreferrer' }, 'GitHub 发布页'), '查看。升级前请逐个看各版本的说明。'));
  } else if (releases.length > 1) {
    body.push(h('p', { class: 'confirm-text' }, `当前是 ${versionLabel(u.current)}，之后发布了 ${releases.length} 个版本，升级前请逐个看各版本的说明。`));
  }
  for (const r of releases) {
    body.push(h('section', { class: 'release' },
      h('header', { class: 'release-head' }, h('h3', {}, versionLabel(r.version)),
        r.published_at ? h('small', {}, fmtDate(r.published_at)) : null,
        /^https:\/\//.test(r.url || '') ? h('a', { href: r.url, target: '_blank', rel: 'noopener noreferrer' }, '在 GitHub 查看') : null),
      h('div', { class: 'md' }, r.notes ? mdNodes(r.notes, r.version) : h('p', { class: 'muted' }, '这个版本没有写说明。'))));
  }
  body.push(h('section', { class: 'release' },
    h('header', { class: 'release-head' }, h('h3', {}, '升级方法')),
    codeBox('docker compose pull\ndocker compose up -d'),
    h('p', { class: 'field-hint' }, '在服务器上 docker-compose.yml 所在目录运行。升级前先备份 data 目录，数据库升级后不能直接回退到旧版本。用源码构建部署的，拉取新代码后运行 docker compose up -d --build。')));
  openDialog({ title: `更新到 ${versionLabel(u.latest)}`, wide: true, body, actions: [{ label: '关闭', primary: true }] });
}

// Release notes are a CHANGELOG.md section fetched from the network. Render only the
// Markdown subset that file uses and build the nodes directly: nothing is parsed as HTML.
function mdNodes(src, version) {
  const base = /^\d+\.\d+\.\d+$/.test(version || '') ? `https://github.com/Pandaver/xpush/blob/v${version}/` : null;
  const out = [];
  let para = null, lists = [], fence = null, blank = false;
  for (const line of String(src ?? '').replace(/\r\n?/g, '\n').replace(/\t/g, '    ').split('\n')) {
    if (fence) {
      const end = /^ {0,3}(`{3,}|~{3,}) *$/.exec(line);
      if (end && end[1][0] === fence.mark[0] && end[1].length >= fence.mark.length) {
        fence.pre.textContent = fence.lines.join('\n');
        fence = null;
      } else fence.lines.push(line);
      continue;
    }
    const open = /^ {0,3}(`{3,}|~{3,})/.exec(line);
    if (open) {
      fence = { mark: open[1], lines: [], pre: h('pre', {}) };
      out.push(fence.pre);
      para = null; lists = []; blank = false;
      continue;
    }
    if (!line.trim()) { para = null; blank = true; continue; }
    const head = /^ {0,3}(#{1,6}) +(.*?)(?: +#+)? *$/.exec(line);
    const item = /^( *)[-*+] +(.*)$/.exec(line);
    if (head) {
      out.push(h('h4', {}, mdInline(head[2], base)));
      para = null; lists = [];
    } else if (item) {
      const indent = item[1].length;
      let top = lists.at(-1);
      if (top && top.li && indent >= top.indent + 2) {
        const ul = h('ul', {});
        top.li.append(ul);
        lists.push(top = { indent, ul, li: null });
      } else {
        while (lists.length > 1 && indent < lists.at(-1).indent) lists.pop();
        top = lists.at(-1);
        if (!top) {
          const ul = h('ul', {});
          out.push(ul);
          lists.push(top = { indent, ul, li: null });
        }
      }
      top.li = h('li', {}, mdInline(item[2], base));
      top.ul.append(top.li);
      para = null;
    } else if (lists.length && (!blank || /^ {2,}/.test(line))) {
      // Continuation of a list item: indented lines go to the item they are indented under,
      // an unindented line right after an item continues that item.
      const lead = line.length - line.trimStart().length;
      const target = lead ? [...lists].reverse().find(l => lead > l.indent) || lists[0] : lists.at(-1);
      const kids = mdInline(line.trim(), base);
      if (blank) target.li.append(h('p', {}, kids));
      else target.li.append(' ', ...kids);
    } else {
      lists = [];
      if (para) para.append(' ', ...mdInline(line.trim(), base));
      else out.push(para = h('p', {}, mdInline(line.trim(), base)));
    }
    blank = false;
  }
  if (fence) fence.pre.textContent = fence.lines.join('\n');
  return out;
}
function mdInline(text, base) {
  const out = [], re = /\*\*(.+?)\*\*|`([^`]+)`|\[([^\]]+)\]\(([^\s()]+)\)/g;
  let at = 0;
  for (let m; (m = re.exec(text));) {
    out.push(text.slice(at, m.index));
    if (m[1] != null) out.push(h('b', {}, mdInline(m[1], base)));
    else if (m[2] != null) out.push(h('code', {}, m[2]));
    else {
      const href = mdLink(m[4], base);
      out.push(href ? h('a', { href, target: '_blank', rel: 'noopener noreferrer' }, m[3]) : m[3]);
    }
    at = re.lastIndex;
  }
  out.push(text.slice(at));
  return out.filter(x => x !== '');
}
// https links as written; repository-relative links (CHANGELOG.md uses docs/…) point at the
// release's files on GitHub; any other scheme stays plain text.
function mdLink(url, base) {
  if (/^https:\/\/[^\s]+$/i.test(url)) return url;
  if (!base || /^[a-z][a-z0-9+.-]*:|^[/\\#]/i.test(url)) return null;
  try {
    const href = new URL(url, base).href;
    return href.startsWith('https://github.com/Pandaver/xpush/') ? href : null;
  } catch { return null; }
}

/* 24 hourly stacked columns: delivered / failed / unconfirmed. */
function niceMax(v) {
  if (v <= 4) return 4;
  const raw = v / 2, mag = 10 ** Math.floor(Math.log10(raw));
  return [1, 2, 5, 10].map(m => m * mag).find(s => s >= raw) * 2;
}
function roundTop(x, y, w, hh, r) {
  return `M${x},${y + hh}V${y + r}Q${x},${y} ${x + r},${y}H${x + w - r}Q${x + w},${y} ${x + w},${y + r}V${y + hh}Z`;
}
function chart24(series, labels = { total: '发送', empty: '最近 24 小时没有推送' }) {
  const rows = series.map(d => ({ t: d.t, sent: d.sent, removed: d.removed, ok: d.delivered, fail: d.failed, other: Math.max(0, d.sent - d.delivered - d.failed) }));
  const total = sum(rows.map(r => r.sent));
  const sw = cls => h('i', { class: 'sw ' + cls });
  const plot = h('div', { class: 'chart-plot' });
  const tip = h('div', { class: 'chart-tip', hidden: true });
  const table = h('details', { class: 'chart-table', open: S.tableOpen, ontoggle: e => { S.tableOpen = e.currentTarget.open; } },
    h('summary', {}, icon('chevron', 14), '查看数据表'),
    h('div', { class: 'table-scroll' }, h('table', { class: 'data' },
      h('thead', {}, h('tr', {}, (labels.single ? ['时段', labels.total] : ['时段', labels.total, '已送达', '失败', '未确认', '发送前撤回']).map(t => h('th', { scope: 'col' }, t)))),
      h('tbody', {}, rows.slice().reverse().map(r => h('tr', {}, h('td', {}, hourRange(r.t)), h('td', {}, r.sent),
        !labels.single && [h('td', {}, r.ok), h('td', {}, r.fail), h('td', {}, r.other), h('td', {}, r.removed)]))))));
  const wrap = h('div', { class: 'chart' },
    labels.single ? h('div', { class: 'legend' }, h('span', {}, sw('sw-ok'), labels.total))
      : h('div', { class: 'legend' }, h('span', {}, sw('sw-ok'), '已送达'), h('span', {}, sw('sw-fail'), '失败'), h('span', {}, sw('sw-other'), '未确认')),
    plot, tip, table);
  let active = -1, geo = null;

  function draw() {
    const W = Math.floor(plot.clientWidth - 18);
    if (W < 200) return;
    const H = 196, L = 34, R = 4, T = 10, B = 26, pw = W - L - R, ph = H - T - B;
    const top = niceMax(Math.max(0, ...rows.map(r => r.ok + r.fail + r.other)));
    const slot = pw / rows.length, bw = Math.min(24, Math.max(4, slot * 0.6));
    const y = v => T + ph - (v / top) * ph;
    const svg = sv('svg', { viewBox: `0 0 ${W} ${H}`, width: W, height: H, role: 'img', tabindex: 0, 'aria-label': `最近 24 小时每小时的${labels.total}数量，共 ${total} 条。用左右方向键逐小时查看。` });
    const band = sv('rect', { class: 'band', y: T - 4, width: slot, height: ph + 4, rx: 6 });
    svg.append(band);
    for (const v of [0, top / 2, top]) {
      const yy = Math.round(y(v)) + 0.5;
      svg.append(sv('line', { class: v ? 'grid' : 'axis', x1: L, x2: W - R, y1: yy, y2: yy }));
      svg.append(sv('text', { x: L - 8, y: yy + 3.5, 'text-anchor': 'end' }, fmtNum(v)));
    }
    rows.forEach((r, i) => {
      const x = L + i * slot + (slot - bw) / 2;
      const segs = [['seg-ok', r.ok], ['seg-fail', r.fail], ['seg-other', r.other]].filter(s => s[1] > 0);
      let base = T + ph;
      segs.forEach(([cls, v], k) => {
        const gap = k ? 2 : 0;
        const hh = Math.max(1.5, (v / top) * ph - gap);
        const yTop = base - gap - hh;
        svg.append(k === segs.length - 1
          ? sv('path', { class: cls, d: roundTop(x, yTop, bw, hh, Math.min(4, hh, bw / 2)) })
          : sv('rect', { class: cls, x, y: yTop, width: bw, height: hh }));
        base = yTop;
      });
      const d = new Date(r.t);
      if (d.getHours() % 6 === 0) svg.append(sv('text', { x: x + bw / 2, y: H - 7, 'text-anchor': 'middle' }, `${pad(d.getHours())}:00`));
      const hit = sv('rect', { class: 'hit', x: L + i * slot, y: 0, width: slot, height: H });
      hit.addEventListener('mouseenter', () => show(i));
      svg.append(hit);
    });
    if (!total) svg.append(sv('text', { class: 'chart-empty', x: L + pw / 2, y: T + ph / 2, 'text-anchor': 'middle' }, labels.empty));
    svg.addEventListener('mouseleave', hide);
    svg.addEventListener('blur', hide);
    svg.addEventListener('focus', () => show(active < 0 ? rows.length - 1 : active));
    svg.addEventListener('keydown', e => {
      if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
      e.preventDefault();
      const cur = active < 0 ? rows.length - 1 : active;
      show(Math.max(0, Math.min(rows.length - 1, cur + (e.key === 'ArrowLeft' ? -1 : 1))));
    });
    geo = { svg, band, L, slot };
    plot.replaceChildren(svg);
    if (active >= 0) show(active);
  }
  function tipRow(cls, label, v) { return h('div', { class: 'tip-row' }, sw(cls), h('span', {}, label), h('em', {}, fmtNum(v))); }
  function show(i) {
    if (!geo) return;
    active = i;
    const r = rows[i];
    geo.band.setAttribute('x', geo.L + i * geo.slot);
    geo.band.classList.add('on');
    tip.replaceChildren(h('b', {}, hourRange(r.t)),
      ...(labels.single ? [] : [tipRow('sw-ok', '已送达', r.ok), tipRow('sw-fail', '失败', r.fail), tipRow('sw-other', '未确认', r.other)]),
      h('div', { class: 'tip-total' }, h('span', {}, labels.total), h('em', {}, fmtNum(r.sent))));
    tip.hidden = false;
    const sr = geo.svg.getBoundingClientRect(), wr = wrap.getBoundingClientRect();
    const scale = sr.width / Number(geo.svg.getAttribute('width'));
    const colL = sr.left - wr.left + (geo.L + i * geo.slot) * scale, colR = colL + geo.slot * scale;
    const tw = tip.offsetWidth;
    let left = colR + 8;
    if (left + tw > wr.width - 4) left = colL - 8 - tw;
    tip.style.left = `${Math.max(4, left)}px`;
    tip.style.top = `${sr.top - wr.top + 4}px`;
  }
  function hide() {
    active = -1;
    tip.hidden = true;
    if (geo) geo.band.classList.remove('on');
  }
  if (S.ro) S.ro.disconnect();
  S.ro = new ResizeObserver(() => draw());
  S.ro.observe(plot);
  return wrap;
}

/* ---------------- QR code (byte mode, ECC level M, versions 1-10) ---------------- */
/* QR-BEGIN */
function qrMatrix(text) {
  const data = [...new TextEncoder().encode(text)];
  const ECC = [0, 10, 16, 26, 18, 24, 16, 18, 22, 22, 26];  // ECC codewords per block, level M
  const BLOCKS = [0, 1, 1, 1, 2, 2, 4, 4, 4, 5, 5];        // number of blocks, level M
  const rawModules = v => { let r = (16 * v + 128) * v + 64; if (v >= 2) { const n = Math.floor(v / 7) + 2; r -= (25 * n - 10) * n - 55; if (v >= 7) r -= 36; } return r; };
  const dataCodewords = v => Math.floor(rawModules(v) / 8) - ECC[v] * BLOCKS[v];
  let ver = 1;
  while (ver <= 10 && 4 + (ver < 10 ? 8 : 16) + data.length * 8 > dataCodewords(ver) * 8) ver++;
  if (ver > 10) throw new Error('text too long for QR');
  // Bit stream: mode, length, bytes, terminator, padding.
  const bits = [];
  const put = (val, len) => { for (let i = len - 1; i >= 0; i--) bits.push((val >>> i) & 1); };
  put(4, 4); put(data.length, ver < 10 ? 8 : 16); data.forEach(b => put(b, 8));
  const cap = dataCodewords(ver) * 8;
  put(0, Math.min(4, cap - bits.length));
  put(0, (8 - bits.length % 8) % 8);
  for (let pad = 0xEC; bits.length < cap; pad ^= 0xEC ^ 0x11) put(pad, 8);
  const words = [];
  for (let i = 0; i < bits.length; i += 8) words.push(bits.slice(i, i + 8).reduce((a, b) => (a << 1) | b, 0));
  // Reed-Solomon over GF(256) with polynomial 0x11D.
  const mul = (x, y) => { let z = 0; for (let i = 7; i >= 0; i--) { z = (z << 1) ^ ((z >>> 7) * 0x11D); z ^= ((y >>> i) & 1) * x; } return z & 0xFF; };
  const degree = ECC[ver], divisor = new Array(degree).fill(0);
  divisor[degree - 1] = 1;
  for (let i = 0, root = 1; i < degree; i++, root = mul(root, 2)) {
    for (let j = 0; j < degree; j++) { divisor[j] = mul(divisor[j], root); if (j + 1 < degree) divisor[j] ^= divisor[j + 1]; }
  }
  const remainder = d => { const r = new Array(degree).fill(0); for (const b of d) { const f = b ^ r.shift(); r.push(0); divisor.forEach((c, i) => { r[i] ^= mul(c, f); }); } return r; };
  // Split into blocks, append ECC, interleave.
  const numBlocks = BLOCKS[ver], raw = Math.floor(rawModules(ver) / 8);
  const numShort = numBlocks - raw % numBlocks, shortLen = Math.floor(raw / numBlocks);
  const blocks = [];
  for (let i = 0, k = 0; i < numBlocks; i++) {
    const len = shortLen - degree + (i < numShort ? 0 : 1);
    const dat = words.slice(k, k + len); k += len;
    const ecc = remainder(dat);
    if (i < numShort) dat.push(0);
    blocks.push(dat.concat(ecc));
  }
  const stream = [];
  for (let i = 0; i < blocks[0].length; i++) blocks.forEach((b, j) => { if (i !== shortLen - degree || j >= numShort) stream.push(b[i]); });
  // Function patterns.
  const size = ver * 4 + 17;
  const mods = Array.from({ length: size }, () => new Array(size).fill(false));
  const fn = Array.from({ length: size }, () => new Array(size).fill(false));
  const set = (x, y, dark) => { mods[y][x] = dark; fn[y][x] = true; };
  for (let i = 0; i < size; i++) { set(6, i, i % 2 === 0); set(i, 6, i % 2 === 0); }
  const finder = (cx, cy) => {
    for (let dy = -4; dy <= 4; dy++) for (let dx = -4; dx <= 4; dx++) {
      const x = cx + dx, y = cy + dy, d = Math.max(Math.abs(dx), Math.abs(dy));
      if (x >= 0 && x < size && y >= 0 && y < size) set(x, y, d !== 2 && d !== 4);
    }
  };
  finder(3, 3); finder(size - 4, 3); finder(3, size - 4);
  if (ver > 1) {
    const n = Math.floor(ver / 7) + 2, step = Math.ceil((ver * 4 + 4) / (n * 2 - 2)) * 2, pos = [6];
    for (let p = size - 7; pos.length < n; p -= step) pos.splice(1, 0, p);
    pos.forEach((a, i) => pos.forEach((b, j) => {
      if ((i === 0 && j === 0) || (i === 0 && j === n - 1) || (i === n - 1 && j === 0)) return;
      for (let dy = -2; dy <= 2; dy++) for (let dx = -2; dx <= 2; dx++) set(a + dx, b + dy, Math.max(Math.abs(dx), Math.abs(dy)) !== 1);
    }));
  }
  const bit = (v, i) => ((v >>> i) & 1) !== 0;
  const formatBits = mask => {
    const d = (0 << 3) | mask;  // level M = 0b00
    let r = d;
    for (let i = 0; i < 10; i++) r = (r << 1) ^ ((r >>> 9) * 0x537);
    const b = ((d << 10) | r) ^ 0x5412;
    for (let i = 0; i <= 5; i++) set(8, i, bit(b, i));
    set(8, 7, bit(b, 6)); set(8, 8, bit(b, 7)); set(7, 8, bit(b, 8));
    for (let i = 9; i < 15; i++) set(14 - i, 8, bit(b, i));
    for (let i = 0; i < 8; i++) set(size - 1 - i, 8, bit(b, i));
    for (let i = 8; i < 15; i++) set(8, size - 15 + i, bit(b, i));
    set(8, size - 8, true);
  };
  formatBits(0);
  if (ver >= 7) {
    let r = ver;
    for (let i = 0; i < 12; i++) r = (r << 1) ^ ((r >>> 11) * 0x1F25);
    const b = (ver << 12) | r;
    for (let i = 0; i < 18; i++) { const a = size - 11 + i % 3, c = Math.floor(i / 3); set(a, c, bit(b, i)); set(c, a, bit(b, i)); }
  }
  // Data in zigzag order.
  for (let right = size - 1, i = 0; right >= 1; right -= 2) {
    if (right === 6) right = 5;
    for (let vert = 0; vert < size; vert++) for (let j = 0; j < 2; j++) {
      const x = right - j, up = ((right + 1) & 2) === 0, y = up ? size - 1 - vert : vert;
      if (!fn[y][x] && i < stream.length * 8) { mods[y][x] = bit(stream[i >>> 3], 7 - (i & 7)); i++; }
    }
  }
  // Pick the mask with the lowest penalty.
  const MASKS = [(x, y) => (x + y) % 2 === 0, (x, y) => y % 2 === 0, x => x % 3 === 0, (x, y) => (x + y) % 3 === 0,
    (x, y) => (Math.floor(x / 3) + Math.floor(y / 2)) % 2 === 0, (x, y) => (x * y) % 2 + (x * y) % 3 === 0,
    (x, y) => ((x * y) % 2 + (x * y) % 3) % 2 === 0, (x, y) => ((x + y) % 2 + (x * y) % 3) % 2 === 0];
  const applyMask = m => { for (let y = 0; y < size; y++) for (let x = 0; x < size; x++) if (!fn[y][x] && MASKS[m](x, y)) mods[y][x] = !mods[y][x]; };
  const penalty = () => {
    let p = 0, dark = 0;
    const line = get => {
      for (let i = 0; i < size; i++) {
        let run = 1;
        for (let j = 1; j <= size; j++) {
          if (j < size && get(i, j) === get(i, j - 1)) run++;
          else { if (run >= 5) p += run - 2; run = 1; }
        }
        for (let j = 0; j + 11 <= size; j++) {
          const s = Array.from({ length: 11 }, (_, k) => (get(i, j + k) ? 1 : 0)).join('');
          if (s === '10111010000' || s === '00001011101') p += 40;
        }
      }
    };
    line((r, c) => mods[r][c]); line((r, c) => mods[c][r]);
    for (let y = 0; y < size - 1; y++) for (let x = 0; x < size - 1; x++) {
      const c = mods[y][x];
      if (c === mods[y][x + 1] && c === mods[y + 1][x] && c === mods[y + 1][x + 1]) p += 3;
    }
    mods.forEach(row => row.forEach(v => { if (v) dark++; }));
    return p + Math.floor(Math.abs(dark * 20 - size * size * 10) / (size * size)) * 10;
  };
  let best = 0, bestScore = Infinity;
  for (let m = 0; m < 8; m++) {
    applyMask(m); formatBits(m);
    const score = penalty();
    if (score < bestScore) { best = m; bestScore = score; }
    applyMask(m);
  }
  applyMask(best); formatBits(best);
  return mods;
}
/* QR-END */
function qrSVG(text, px = 176, label = '下载链接二维码') {
  const m = qrMatrix(text), n = m.length + 8;
  let d = '';
  m.forEach((row, y) => row.forEach((on, x) => { if (on) d += 'M' + (x + 4) + ' ' + (y + 4) + 'h1v1h-1z'; }));
  const svg = sv('svg', { class: 'qr', viewBox: '0 0 ' + n + ' ' + n, width: px, height: px, role: 'img', 'aria-label': label, 'shape-rendering': 'crispEdges' });
  svg.append(sv('rect', { width: n, height: n, fill: '#fff' }), sv('path', { d, fill: '#000' }));
  return svg;
}

/* ---------------- tokens ---------------- */
const PKG_RE = /^[a-zA-Z][a-zA-Z0-9_]*(\.[a-zA-Z0-9_]+)+$/;
const DEFAULT_PKG = 'com.tencent.mm';
function renderTokens() {
  const list = S.tokens;
  const active = list.filter(t => !t.revoked_at), revoked = list.filter(t => t.revoked_at);
  const out = [h('p', { class: 'page-intro' }, '调用接口时把令牌放在请求头 ', h('code', {}, 'Authorization: Bearer <令牌>'),
    ' 里。需要时可以点“查看”找回完整令牌，查看前要再输入一次管理员密码。')];
  out.push(h('section', { class: 'card' }, active.length ? h('div', { class: 'rows' }, active.map(tokenRow))
    : empty('tokens', '还没有可用的令牌', '新建一个令牌，给脚本或服务调用推送接口。', btn('新建令牌', { icon: 'plus', kind: 'primary', onClick: createToken }))));
  if (revoked.length) {
    out.push(h('details', { class: 'fold' }, h('summary', {}, icon('chevron', 14), `已作废的令牌 · ${revoked.length}`),
      h('section', { class: 'card' }, h('div', { class: 'rows' }, revoked.map(tokenRow)))));
  }
  out.push(usageCard());
  return out;
}
// Docs link pinned to the running release so field names match this server; dev builds use main.
function usageDocsUrl() {
  const v = S.server.version;
  return `https://github.com/Pandaver/xpush/blob/${/^\d+\.\d+\.\d+$/.test(v || '') ? 'v' + v : 'main'}/docs/usage.md#发消息`;
}
function usageCard() {
  const hint = curlHint();
  return h('section', { class: 'card' }, cardHead('调用示例'),
    h('div', { class: 'card-body stack' },
      codeBox(curlExample('<令牌>')),
      h('p', { class: 'field-hint' }, '把 <令牌> 换成你的令牌。', hint,
        '表单格式、图标、通知类别、撤回、状态查询等完整用法见',
        h('a', { href: usageDocsUrl(), target: '_blank', rel: 'noopener noreferrer' }, '使用说明'), '。')));
}
function tokenRow(t) {
  const now = Date.now();
  const expired = !t.revoked_at && t.expires_at != null && t.expires_at <= now;
  const daysLeft = t.expires_at != null ? Math.ceil((t.expires_at - now) / 86400000) : null;
  const status = t.revoked_at ? badge('', 'ban', '已作废') : expired ? badge('bad', 'alert', '已过期') : null;
  let expiry, expiryTone = '';
  if (t.expires_at == null) expiry = ['永不过期'];
  else if (expired) { expiry = ['已过期', `于 ${fmtDate(t.expires_at)}`]; expiryTone = 'bad'; }
  else { expiry = [`${fmtDate(t.expires_at)} 到期`, `还剩 ${daysLeft} 天`]; if (daysLeft <= 7) expiryTone = 'warn'; }
  const scope = t.packages.length
    ? h('div', { class: 'chips' }, t.packages.slice(0, 3).map(p => h('span', { class: 'chip', title: p }, APPS[p] || p)),
      t.packages.length > 3 ? h('span', { class: 'chip', title: t.packages.slice(3).join('\n') }, `+${t.packages.length - 3}`) : null)
    : h('div', { class: 'cell-value' }, '全部应用', h('small', {}, '可以调用所有接口'));
  return h('div', { class: 'row' + (t.revoked_at ? ' dim' : '') },
    h('div', {},
      h('div', { class: 'row-title' }, h('span', {}, t.name), status),
      h('div', { class: 'row-meta' }, h('span', { class: 'mono' }, `${t.prefix}…`),
        h('span', {}, t.revoked_at ? `作废于 ${fmtDate(t.revoked_at)}` : `创建于 ${fmtDate(t.created_at)}`))),
    h('div', {}, h('div', { class: 'cell-label' }, '可发送的应用'), scope),
    h('div', {}, h('div', { class: 'cell-label' }, '有效期'), h('div', { class: 'cell-value ' + expiryTone }, expiry[0], expiry[1] ? h('small', {}, expiry[1]) : null)),
    h('div', {}, h('div', { class: 'cell-label' }, '使用情况'),
      h('div', { class: 'cell-value' }, t.last_used_at ? `最近使用 ${ago(t.last_used_at)}` : '从未使用',
        h('small', {}, `24 小时发送 ${fmtNum(t.sent_24h)}${t.failed_24h ? ` · 失败 ${fmtNum(t.failed_24h)}` : ''}`),
        h('small', {}, `累计请求 ${fmtNum(t.uses)} 次`))),
    t.revoked_at ? h('div', { class: 'row-actions' }) : h('div', { class: 'row-actions' },
      btn('查看', { kind: 'sm', icon: 'eye', onClick: () => viewToken(t) }),
      btn('编辑', { kind: 'sm', icon: 'edit', onClick: () => editToken(t) }),
      btn('作废', { kind: 'sm danger', onClick: () => revokeToken(t) })));
}
function tokenForm(t = {}) {
  const name = h('input', { type: 'text', maxlength: 40, required: true, value: t.name || '', placeholder: '例如：监控脚本、家里的 NAS', autocomplete: 'off' });
  const pkgs = h('textarea', { class: 'mono', rows: 3, spellcheck: 'false', placeholder: 'com.tencent.mm\norg.telegram.messenger', value: (t.packages || []).join('\n') });
  const exp = h('select', {}, opt('', '永不过期'), opt('7', '7 天'), opt('30', '30 天'), opt('90', '90 天'), opt('365', '1 年'), opt('date', '指定日期…'));
  const date = h('input', { type: 'date', min: fmtDate(Date.now() + 86400000) });
  if (t.expires_at != null) { exp.value = 'date'; date.value = fmtDate(t.expires_at); }
  const sync = () => { date.hidden = exp.value !== 'date'; date.required = exp.value === 'date'; };
  exp.addEventListener('change', sync);
  sync();
  const el = h('div', { class: 'stack' },
    field('名称', name),
    field('可发送的应用', pkgs, '每行一个包名。留空表示可以以任何应用的名义发送；填了以后，这个令牌只能调用发送和撤回接口。'),
    field('有效期', h('div', { class: 'inline' }, exp, date)));
  function value() {
    const packages = [...new Set(pkgs.value.split(/[\s,，]+/).map(x => x.trim()).filter(Boolean))];
    const bad = packages.find(p => !PKG_RE.test(p));
    if (bad) throw new Error(`包名格式不正确：${bad}`);
    if (packages.length > 50) throw new Error('最多填 50 个包名');
    let expires_at = null;
    if (exp.value === 'date') {
      const [y, m, d] = date.value.split('-').map(Number);
      expires_at = new Date(y, m - 1, d, 23, 59, 59, 999).getTime();
      if (!(expires_at > Date.now())) throw new Error('到期日期必须晚于今天');
    } else if (exp.value) expires_at = Date.now() + Number(exp.value) * 86400000;
    return { name: name.value.trim(), packages, expires_at };
  }
  return { el, value, focus: () => setTimeout(() => name.focus(), 0) };
}
function curlEndpoint() {
  const url = location.origin + '/api/send';
  return S.server.access.tls === 'pinned' ? `${url} -k --pinnedpubkey '${S.server.pin}'` : url;
}
function curlHint() {
  return S.server.access.tls === 'pinned' ? '自签证书没有 CA 可校验：-k 跳过 CA 校验，--pinnedpubkey 只认这台服务器的公钥，两者一起用。' : '';
}
function curlExample(token, pkg) {
  const body = JSON.stringify({ to: pkg || DEFAULT_PKG, title: '你好', body: '来自 XPush 的推送' });
  return `curl ${curlEndpoint()} \\\n  -H 'Authorization: Bearer ${token}' \\\n  -H 'Content-Type: application/json' \\\n  -d '${body}'`;
}
function createToken() {
  const f = tokenForm();
  openDialog({
    title: '新建令牌', body: f.el,
    actions: [{ label: '取消' }, {
      label: '创建', primary: true, onClick: async () => {
        const res = await api('POST', 'tokens', f.value());
        reload(loadTokens);
        setTimeout(() => showToken('令牌已创建', res.token, res.item, '以后也可以在令牌列表里点“查看”找回。'), 0);
      },
    }],
  });
  f.focus();
}
function showToken(title, token, item, hint) {
  if ($('app').hidden) return; // logged out while the request was in flight
  openDialog({
    title, wide: true,
    body: [field('令牌', codeBox(token, 'secret'), hint),
      field('调用示例', codeBox(curlExample(token, item.packages[0])), curlHint())],
    actions: [{ label: '完成', primary: true }],
  });
}
async function viewToken(t) {
  if (!t.viewable) {
    openDialog({
      title: '无法查看令牌',
      body: h('p', { class: 'confirm-text' }, '“', strong(t.name), '”创建于旧版本，服务器只存了它的哈希，找不回完整令牌。需要完整令牌时，新建一个令牌换给调用方，再作废这个。'),
      actions: [{ label: '知道了', primary: true }],
    });
    return;
  }
  // Fresh state: the code field appears only when two-step verification is on,
  // and another tab may have turned it on since the security page was loaded.
  try { await loadSecurity(); } catch (e) { toast(errText(e), 'bad'); return; }
  const f = reauthFields();
  openDialog({
    title: '查看令牌',
    body: [h('p', { class: 'confirm-text' }, '输入管理员密码后显示“', strong(t.name), '”的完整令牌。'), f.el],
    actions: [{ label: '取消' }, {
      label: '查看', primary: true, onClick: async dlg => {
        const res = await api('POST', `tokens/${t.id}/reveal`, f.value());
        // Closed while the request was in flight: the user no longer wants it shown.
        if (dlg.el.isConnected) setTimeout(() => showToken(t.name, res.token, t), 0);
      },
    }],
  });
  f.focus();
}
function editToken(t) {
  const f = tokenForm(t);
  openDialog({
    title: '编辑令牌', body: f.el,
    actions: [{ label: '取消' }, {
      label: '保存', primary: true, onClick: async () => {
        await api('PATCH', `tokens/${t.id}`, f.value());
        toast('已保存');
        reload(loadTokens);
      },
    }],
  });
}
function revokeToken(t) {
  confirmDialog({
    title: '作废令牌', ok: '作废',
    text: ['作废“', strong(t.name), '”后，用它调用接口会立即返回 401。此操作无法撤销。'],
    onOk: async () => { await api('POST', `tokens/${t.id}/revoke`); toast('令牌已作废'); reload(loadTokens); },
  });
}

/* ---------------- devices ---------------- */
const DEV_RE = /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$/;
const wsURL = () => `wss://${location.host}/ws`;
function renderDevices() {
  const active = S.devices.filter(d => !d.revoked_at), revoked = S.devices.filter(d => d.revoked_at);
  const out = [];
  if (S.module === null) out.push(banner('warn', '服务器上还没有模块模板 ', h('code', {}, 'data/module.zip'), '，添加设备后只能手动填写配置。'));
  const outdated = active.filter(canUpgrade);
  if (outdated.length) {
    out.push(h('div', { class: 'banner update-banner' }, icon('info'),
      h('span', { class: 'update-banner-text' }, `${outdated.map(d => d.name || d.id).join('、')} 可以升级到 ${versionLabel(S.module.version)}`,
        S.module.public_update ? '' : h('small', {}, '服务器没有开放升级包，在设备详情里重新生成安装包即可升级，会更换令牌')),
      S.module.public_update && btn('获取升级包', { kind: 'sm primary', onClick: showUpgradePackage })));
  }
  out.push(active.length ? h('div', { class: 'dev-grid' }, active.map(deviceCard))
    : h('section', { class: 'card' }, empty('devices', '还没有设备', '添加一台手机，它才能收到推送。', btn('添加设备', { icon: 'plus', kind: 'primary', onClick: addDevice }))));
  if (revoked.length) {
    out.push(h('details', { class: 'fold' }, h('summary', {}, icon('chevron', 14), `已作废的设备 · ${revoked.length}`),
      h('div', { class: 'dev-grid' }, revoked.map(deviceCard))));
  }
  return out;
}
const versionLabel = v => v.startsWith('v') ? v : 'v' + v;
function semverParts(version) {
  const match = /^v?(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([\w.-]+))?(?:\+([\w.-]+))?$/.exec(version);
  if (!match) return null;
  const pre = match[4]?.split('.') || [], build = match[5]?.split('.') || [];
  if ([...pre, ...build].some(id => !/^[0-9A-Za-z-]+$/.test(id)) || pre.some(id => /^0\d+$/.test(id))) return null;
  return { core: match.slice(1, 4), pre };
}
function olderVersion(installed, available) {
  const a = semverParts(installed), b = semverParts(available);
  if (!a || !b) return false;
  function compare(x, y) {
    const xn = /^\d+$/.test(x), yn = /^\d+$/.test(y);
    if (xn !== yn) return xn ? -1 : 1;
    if (xn && x.length !== y.length) return x.length - y.length;
    return x < y ? -1 : x > y ? 1 : 0;
  }
  for (let i = 0; i < 3; i++) {
    const diff = compare(a.core[i], b.core[i]);
    if (diff) return diff < 0;
  }
  if (!a.pre.length || !b.pre.length) return a.pre.length > 0 && !b.pre.length;
  for (let i = 0; i < Math.min(a.pre.length, b.pre.length); i++) {
    const diff = compare(a.pre[i], b.pre[i]);
    if (diff) return diff < 0;
  }
  return a.pre.length < b.pre.length;
}
function systemLabel(client) {
  const roots = { kernelsu: 'KernelSU', apatch: 'APatch', magisk: 'Magisk' };
  return [client.android && 'Android ' + client.android, Object.hasOwn(roots, client.root) && roots[client.root]]
    .filter(Boolean).join(' · ') || '未知';
}
// Heartbeats alone miss a device that connected briefly; its client report also proves it was online.
const lastSeen = d => Math.max(d.last_heartbeat || 0, d.client?.seen_at || 0);
const canUpgrade = d => !!(d.client?.version && S.module && olderVersion(d.client.version, S.module.version));
const deviceHref = id => '#/devices/' + encodeURIComponent(id);
const modelLabel = c => c ? [c.brand, c.model].filter(Boolean).join(' ') : '';
function connText(d) {
  if (d.revoked_at) return `作废于 ${fmtTime(d.revoked_at)}`;
  if (d.online) return `已连接 ${dur(Date.now() - d.connected_since)}`;
  return lastSeen(d) ? `最后在线 ${ago(lastSeen(d))}` : '从未连接';
}
const onlineBadge = d => d.revoked_at ? badge('', 'ban', '已作废') : d.online ? badge('ok', 'check', '在线') : badge('warn', 'clock', '离线');
// A device in the list: only what decides whether it needs attention. The whole card
// opens the detail page, where everything else lives.
function deviceCard(d) {
  const e = fcmEntry(d.id);
  const lines = [['连接', connText(d)]];
  if (!d.revoked_at) {
    if (S.fcm?.available) lines.push(['FCM 接管', [fcmBadge(fcmState(e), false), e?.enabled ? h('small', {}, `24 小时代收 ${fmtNum(e.totals?.recv || 0)} 条`) : null]]);
    lines.push(['模块', [d.client?.version ? versionLabel(d.client.version) : h('span', { class: 'muted' }, '未知'), canUpgrade(d) ? h('small', { class: 'upgrade-hint' }, '可升级') : null]]);
    if (apiPending(d)) lines.push(['待送达', h('span', { class: 'warn-text' }, `${fmtNum(apiPending(d))} 条`)]);
  }
  return h('section', { class: 'card dev' + (d.revoked_at ? ' dim' : '') },
    h('div', { class: 'dev-head' },
      h('div', { class: 'dev-icon' + (d.online ? ' on' : '') }, icon('devices', 22)),
      h('div', { class: 'dev-title' }, h('a', { class: 'dev-link', href: deviceHref(d.id) }, d.name || d.id),
        h('small', {}, h('span', { class: 'mono' }, d.id), modelLabel(d.client) ? ' · ' + modelLabel(d.client) : '')),
      onlineBadge(d)),
    h('dl', { class: 'kv dev-kv' }, lines.map(([k, v]) => [h('dt', {}, k), h('dd', {}, v)])),
    h('span', { class: 'dev-more', 'aria-hidden': 'true' }, '查看详情', icon('chevron', 14)));
}

/* ---------------- device detail ---------------- */
function renderDevice() {
  const d = S.devices.find(x => x.id === S.deviceId);
  const back = h('a', { class: 'back', href: '#/devices' }, icon('back', 16), '全部设备');
  if (!d) return [back, h('section', { class: 'card' }, empty('devices', '找不到这台设备', '它可能已经被删除。', h('a', { class: 'btn', href: '#/devices' }, '返回设备列表')))];
  document.title = `${d.name || d.id} · XPush 管理后台`;
  const out = [back, deviceHero(d)];
  if (d.revoked_at) out.push(revokedCard(d));
  else out.push(metricsCard(d), fcmCard(d), deviceRecent(d), tokenCard(d), dangerCard(d));
  if (hashParams().get('s') === 'fcm') setTimeout(() => $('fcm')?.scrollIntoView({ block: 'start' }), 0);
  return out;
}
function deviceHero(d) {
  const c = d.client;
  const sub = [h('span', { class: 'mono' }, d.id), modelLabel(c), c && systemLabel(c), c?.version ? '模块 ' + versionLabel(c.version) : '模块版本未知']
    .filter(Boolean).flatMap((x, i) => (i ? [' · ', x] : [x]));
  return h('section', { class: 'card dev-hero' },
    h('div', { class: 'dev-icon lg' + (d.online ? ' on' : '') }, icon('devices', 26)),
    h('div', { class: 'dev-hero-main' },
      h('div', { class: 'dev-hero-title' }, h('h2', {}, d.name || d.id), onlineBadge(d)),
      h('div', { class: 'dev-hero-sub' }, sub),
      !d.revoked_at && canUpgrade(d) && h('div', { class: 'dev-hero-upgrade' }, icon('info', 16),
        h('span', {}, `模块可以升级到 ${versionLabel(S.module.version)}`, S.module.public_update ? '，不会更换令牌。' : '。服务器没有开放升级包，可在下方重新生成安装包升级，会更换令牌。'),
        S.module.public_update && btn('升级模块', { kind: 'sm primary', icon: 'download', onClick: showUpgradePackage }))),
    !d.revoked_at && h('div', { class: 'dev-hero-actions' },
      btn('发测试推送', { kind: 'sm', icon: 'send', onClick: () => testSend(d) }),
      btn('改名', { kind: 'sm', icon: 'edit', onClick: () => renameDevice(d) })));
}
function testSend(d) {
  S.sendForm = { ...(S.sendForm || newSendForm()), device: d.id, more: true };
  location.hash = '#/send';
}
function metricsCard(d) {
  const metric = (label, value, note, href) => h(href ? 'a' : 'div', { class: 'metric', href }, h('small', {}, label), h('b', {}, value), note ? h('span', {}, note) : null);
  const seen = lastSeen(d);
  return h('section', { class: 'card metrics' },
    d.online ? metric('在线时长', dur(Date.now() - d.connected_since), `${fmtTime(d.connected_since)} 连上`)
      : metric('最后在线', seen ? ago(seen) : '从未连接', seen ? fmtTime(seen) : null),
    metric('24 小时心跳', `${fmtNum(d.heartbeats_24h)} 次`),
    metric('平均心跳间隔', fmtInterval(d.avg_interval_ms)),
    metric('待送达', `${fmtNum(d.pending)} 条`,
      !d.pending ? '没有积压' : d.pending_fcm ? `其中 FCM 代收 ${fmtNum(d.pending_fcm)} 条` : '查看记录',
      d.pending ? '#/history?' + new URLSearchParams({ device: d.id, state: 'pending' }) : null));
}
function deviceRecent(d) {
  const items = S.detail.recent;
  return h('section', { class: 'card' }, cardHead('最近推送', null, h('a', { class: 'hint', href: '#/history?' + new URLSearchParams({ device: d.id }) }, '全部记录')),
    items.length ? historyFeed(items, false) : h('div', { class: 'card-body' }, h('p', { class: 'muted' }, '这台设备最近没有推送记录。')));
}
function tokenCard(d) {
  return h('section', { class: 'card' }, cardHead('令牌与安装包'),
    h('div', { class: 'card-body stack' },
      h('dl', { class: 'kv' }, h('dt', {}, '设备令牌'), h('dd', { class: 'mono' }, `${d.prefix}…`), h('dt', {}, '添加于'), h('dd', {}, fmtDate(d.created_at))),
      h('p', { class: 'field-hint' }, S.module
        ? '换手机、令牌泄露或手机上的配置丢了时，重新生成令牌和安装包：旧令牌立即失效，手机断开，装上新安装包后恢复。日常升级模块用升级包，不会更换令牌。'
        : '换手机或令牌泄露时重置令牌：旧令牌立即失效，手机断开，填入新令牌后恢复。'),
      h('div', { class: 'form-actions' }, btn(S.module ? '重置令牌并生成安装包' : '重置令牌', { icon: 'rotate', onClick: () => resetDevice(d) }))));
}
function dangerCard(d) {
  return h('section', { class: 'card' }, cardHead('作废设备'),
    h('div', { class: 'card-body stack' },
      h('p', { class: 'field-hint' }, '作废后手机立即断开，待送达的消息被删除，服务器上的 FCM 凭据和规则也一并清除。以后可以重新启用，会生成新令牌。'),
      h('div', { class: 'form-actions' }, btn('作废这台设备', { kind: 'danger', icon: 'ban', onClick: () => revokeDevice(d) }))));
}
function revokedCard(d) {
  return h('section', { class: 'card' }, h('div', { class: 'card-body stack' },
    h('p', { class: 'confirm-text' }, `这台设备已于 ${fmtTime(d.revoked_at)} 作废。重新启用会生成新的设备令牌${S.module ? '和安装包' : ''}。`),
    h('div', { class: 'form-actions' }, btn('重新启用', { kind: 'primary', icon: 'rotate', onClick: () => resetDevice(d) }),
      h('a', { class: 'btn', href: '#/history?' + new URLSearchParams({ device: d.id }) }, icon('history', 16), '推送记录'))));
}
function phoneConfig(token, pin) {
  const lines = [`server = "${wsURL()}"`, `token = "${token}"`];
  if (pin) lines.push(`server_pin = "${pin}"`);
  return lines.join('\n');
}
function manualSteps(token, pin) {
  return [field('手机配置', codeBox(phoneConfig(token, pin), 'secret'), pin && '服务器使用自签证书，手机按这个公钥指纹校验。'),
    h('ol', { class: 'steps' },
      h('li', {}, '在手机上打开 KernelSU 管理器 → 模块 → XPush → WebUI → 配置。'),
      h('li', {}, '按上面的配置填写各项，保存后点“立即重启”。'),
      h('li', {}, '也可以直接写进 ', h('code', {}, '/data/adb/xpush/config.toml'), '，然后重启服务。'))];
}
function packagePanel(pkg, access) {
  const url = new URL(pkg.url, location.origin).href;
  const left = h('span', {});
  const tick = () => {
    const ms = pkg.expires_at - Date.now();
    left.textContent = ms > 0 ? `${fmtClock(pkg.expires_at)} 前有效（还剩 ${Math.max(1, Math.ceil(ms / 60000))} 分钟），只能下载一次。` : '链接已过期，请重新生成。';
    if (ms <= 0) clearInterval(timer);
  };
  const timer = setInterval(() => { if (!left.isConnected) clearInterval(timer); else tick(); }, 15000);
  tick();
  return h('div', { class: 'pkg' },
    h('div', { class: 'pkg-qr' }, qrSVG(url)),
    h('div', { class: 'stack pkg-main' },
      h('p', {}, access.tls === 'pinned' ? '直连：已写入服务器公钥指纹' : '经反代：使用公共证书'),
      !access.checked && h('p', { class: 'field-hint' }, fallbackNote),
      h('ol', { class: 'steps' },
        h('li', {}, '用手机扫二维码下载安装包', pkg.version ? `，版本 ${pkg.version}` : '', '；如果正在用手机看这个页面，直接点下面的“在这台设备上下载”。'),
        h('li', {}, '打开 KernelSU 管理器 → 模块 → 从本地安装，选中刚下载的 zip。'),
        h('li', {}, '首次安装的手机重启后开始推送；已经装过 XPush 的手机装完立即改用新令牌。')),
      pkg.update_json ? h('p', { class: 'field-hint' }, AUTO_UPDATE_NOTE)
        : access.tls === 'pinned' && S.module?.public_update ? h('p', { class: 'field-hint' }, '使用自签证书的手机不能在 root 管理器里自动检查更新，以后升级时在设备页下载升级包。') : null,
      access.tls === 'pinned' && h('p', { class: 'field-hint' }, '请用 Chrome、Firefox 等浏览器打开下载链接。微信等应用内置浏览器可能无法从自签证书的网站下载。'),
      h('div', { class: 'form-actions' },
        h('a', { class: 'btn', href: url, download: '' }, icon('download', 16), '在这台设备上下载'),
        btn('复制链接', { icon: 'copy', onClick: () => copy(url, '已复制下载链接') })),
      h('p', { class: 'field-hint' }, left, ' 安装包里含有设备令牌，装好后请删掉手机“下载”目录里的这个文件。')));
}
const AUTO_UPDATE_NOTE = '装好后，手机打开 root 管理器的模块列表就会检查 XPush 的更新，有新版本时点“更新”即可。';
// The upgrade package holds no token, so one public link serves every phone. Only entries with a
// certificate the phone trusts get updateJson: root managers reject a self-signed one.
function showUpgradePackage() {
  const access = S.server.access, mod = S.module;
  if (!mod?.public_update) return;
  const auto = !access.error && access.tls !== 'pinned';
  const url = new URL('/module/update.zip' + (auto ? '?update_json=1' : ''), location.origin).href;
  let qr = null;
  try { qr = qrSVG(url, 176, '升级包下载链接二维码'); } catch { /* very long host names do not fit; the link below still works */ }
  const note = access.error ? '升级包仍可以从这个地址手动下载，但手机不能从这里自动检查更新。'
    : access.tls === 'pinned' ? '当前入口用的是服务器的自签证书，root 管理器不认，从这里装的手机不能在管理器里自动检查更新。有正式证书的域名入口时，从那里打开后台下载的升级包可以。请用 Chrome、Firefox 等浏览器打开下载链接。'
    : access.checked ? AUTO_UPDATE_NOTE
    : '未能连回这个地址确认证书。如果它是公共 CA 签发的正式证书，装好后手机打开 root 管理器的模块列表就会检查 XPush 的更新。';
  openDialog({
    title: `模块升级包 ${versionLabel(mod.version)}`, wide: true,
    body: [access.error && banner('warn', accessErrors[access.error]),
      h('div', { class: 'pkg' + (qr ? '' : ' no-qr') },
        qr && h('div', { class: 'pkg-qr' }, qr),
        h('div', { class: 'stack pkg-main' },
          h('ol', { class: 'steps' },
            h('li', {}, qr ? '用手机扫二维码下载升级包；如果正在用手机看这个页面，直接点下面的“在这台设备上下载”。' : '在手机上打开下面的链接下载升级包；如果正在用手机看这个页面，直接点“在这台设备上下载”。'),
            h('li', {}, '打开 root 管理器 → 模块 → 从本地安装，选中刚下载的 zip，装完重启手机。'),
            h('li', {}, '升级包不含令牌，所有手机共用。手机上的服务器地址和令牌保持不变。')),
          h('p', { class: 'field-hint' }, note),
          h('div', { class: 'form-actions' },
            h('a', { class: 'btn', href: url, download: '' }, icon('download', 16), '在这台设备上下载'),
            btn('复制链接', { icon: 'copy', onClick: () => copy(url, '已复制下载链接') }))))],
    actions: [{ label: '完成', primary: true }],
  });
}
function showDeviceSecret(title, res) {
  const { access } = res;
  const steps = manualSteps(res.token, access.tls === 'pinned' ? res.server_pin : null);
  const body = [];
  if (res.package || access.error) {
    body.push(access.error ? banner('warn', accessErrors[access.error]) : packagePanel(res.package, access),
      h('details', { class: 'fold' }, h('summary', {}, icon('chevron', 14), '不用安装包，手动配置'), h('div', { class: 'stack' }, steps)));
  } else {
    body.push(banner('warn', strong('设备令牌只显示这一次。'), '关闭这个窗口后就看不到了。'),
      !access.checked && h('p', { class: 'field-hint' }, fallbackNote), ...steps);
  }
  openDialog({ title, wide: true, body, actions: [{ label: '完成', primary: true }] });
}
function addDevice() {
  const id = h('input', { type: 'text', required: true, maxlength: 32, class: 'mono', placeholder: '例如 mi14', autocomplete: 'off', spellcheck: 'false' });
  const name = h('input', { type: 'text', maxlength: 40, placeholder: '选填，例如：小米 14', autocomplete: 'off' });
  openDialog({
    title: '添加设备',
    body: h('div', { class: 'stack' }, field('设备 ID', id, '字母、数字、- 和 _，以字母或数字开头，最长 32 位。创建后不能修改，发送时用它指定设备。'), field('显示名称', name)),
    actions: [{ label: '取消' }, {
      label: '添加', primary: true, onClick: async () => {
        if (!DEV_RE.test(id.value.trim())) throw new Error(ERR.invalid_id);
        const res = await api('POST', 'devices', { id: id.value.trim(), name: name.value.trim() });
        reload(loadDevices);
        setTimeout(() => showDeviceSecret('设备已添加', res), 0);
      },
    }],
  });
  setTimeout(() => id.focus(), 0);
}
function renameDevice(d) {
  const name = h('input', { type: 'text', maxlength: 40, value: d.name, placeholder: d.id, autocomplete: 'off' });
  openDialog({
    title: '修改显示名称', body: field('显示名称', name, '留空则显示设备 ID。'),
    actions: [{ label: '取消' }, { label: '保存', primary: true, onClick: async () => { await api('PATCH', `devices/${encodeURIComponent(d.id)}`, { name: name.value.trim() }); toast('已保存'); reload(loadDevices); } }],
  });
  setTimeout(() => name.select(), 0);
}
function resetDevice(d) {
  const label = d.name || d.id;
  confirmDialog({
    title: d.revoked_at ? '重新启用设备' : S.module ? '生成安装包' : '重置设备令牌', ok: d.revoked_at ? '生成新令牌' : S.module ? '生成' : '重置', danger: !d.revoked_at,
    text: d.revoked_at ? ['将为“', strong(label), '”生成新的设备令牌', S.module ? '和安装包' : '', '，并恢复使用。']
      : ['会为“', strong(label), '”生成新的设备令牌', S.module ? '和安装包下载链接' : '', '。旧令牌立即失效，手机会断开连接，直到', S.module ? '装上新安装包或' : '', '填入新令牌。待送达的消息会保留。'],
    onOk: async () => {
      const res = await api('POST', `devices/${encodeURIComponent(d.id)}/reset`);
      reload(loadDevices);
      setTimeout(() => showDeviceSecret(d.revoked_at ? '设备已重新启用' : res.package ? '安装包已生成' : '已生成新令牌', res), 0);
    },
  });
}
function revokeDevice(d) {
  confirmDialog({
    title: '作废设备', ok: '作废',
    text: ['作废“', strong(d.name || d.id), '”后，手机会立即断开连接', d.pending ? `，队列里 ${d.pending} 条未送达的消息会被删除` : '', '。之后可以用“重新启用”恢复，会生成新令牌。'],
    onOk: async () => { await api('POST', `devices/${encodeURIComponent(d.id)}/revoke`); toast('设备已作废'); reload(loadDevices); },
  });
}

/* ---------------- FCM takeover ---------------- */
// The server signs in to Google's push service as the phone and relays what arrives.
// It is switched on from the phone (only the phone can read its Google credentials);
// here it is watched, paused, resumed and tuned per app.
const fcmEntry = id => (S.fcm?.available ? (S.fcm.devices || []).find(x => x.device === id) || null : null);
const fcmTrouble = e => !!e?.enabled && ['error', 'auth_failed'].includes(e.mcs);
function fcmState(e) {
  if (!e) return 'off';
  if (!e.enabled) return 'paused';
  return { connected: 'running', error: 'error', auth_failed: 'auth_failed' }[e.mcs] || 'connecting';
}
const FCM_STATES = {
  running: ['ok', 'check', '运行中'], connecting: ['', 'clock', '连接中'], error: ['warn', 'alert', '连接出错'],
  auth_failed: ['bad', 'alert', '凭据失效'], paused: ['', 'minus', '已暂停'], off: ['', 'minus', '未开启'], unavailable: ['', 'minus', '服务器未启用'],
};
function fcmBadge(st, prefix = true) {
  const [tone, ic, text] = FCM_STATES[st];
  return badge(tone, ic, prefix ? 'FCM ' + text : text);
}
// Per-app rule: drop, by priority (default: high now, normal with the next heartbeat), or all at once.
const FCM_RULES = [
  ['off', '不转发', '服务器收到后直接丢弃'],
  ['auto', '按优先级', '高优先级立即送达，普通优先级随下次心跳送达'],
  ['all', '全部立即', '每条都立即唤醒手机送达，更费电'],
];
const ruleOf = a => (!a ? 'auto' : !a.allowed ? 'off' : a.all_priorities ? 'all' : 'auto');
const FCM_SUGGEST = ['com.google.android.gm', 'com.discord', 'com.twitter.android', 'com.whatsapp', 'org.telegram.messenger',
  'com.azure.authenticator', 'com.paypal.android.p2pmobile', 'com.openai.chatgpt'];
const fcmPath = (d, action) => 'fcm/' + encodeURIComponent(d.id) + (action ? '/' + action : '');

function fcmCard(d) {
  const e = fcmEntry(d.id), st = S.fcm?.available ? fcmState(e) : 'unavailable';
  const body = h('div', { class: 'card-body stack' });
  const card = h('section', { class: 'card fcm', id: 'fcm' }, cardHead('FCM 接管', null, fcmBadge(st, false)), body);
  if (st === 'unavailable') {
    body.append(h('p', { class: 'confirm-text' }, 'FCM 接管让服务器替手机接收 Google 推送再转回手机，解决国内收不到 Gmail 等境外应用通知的问题。这台服务器还没有启用它。'), fcmSetupSteps());
    return card;
  }
  if (st === 'off') {
    if (d.fcm_capable === false) {
      body.append(banner('warn', '这台手机上的模块版本不支持 FCM 接管，请先升级模块。'),
        S.module?.public_update && h('div', { class: 'form-actions' }, btn('升级模块', { kind: 'primary', icon: 'download', onClick: showUpgradePackage })));
      return card;
    }
    body.append(h('p', { class: 'confirm-text' }, '这台手机还没有开启。开启要在手机上操作，因为要读取手机本机的 Google 凭据：'),
      h('ol', { class: 'steps' },
        h('li', {}, '在手机上打开 root 管理器 → 模块 → XPush → WebUI。'),
        h('li', {}, '点首页的“FCM 接管”卡片，再点“开启接管”。'),
        h('li', {}, '回到这里就能看到连接状态和每个应用的代收情况。')));
    return card;
  }
  const t = e.totals || {};
  const text = {
    running: `已连接 Google 推送，最近一次连上是 ${ago(e.last_connect)}。`,
    connecting: '正在连接 Google 推送…',
    error: '暂时连不上 Google 推送，服务器会自动重试。',
    auth_failed: 'Google 不再认可服务器上保存的凭据，服务器已停止重试。请在手机的 XPush WebUI 里点“重新同步凭据”。',
    paused: '已暂停：服务器断开了 Google 推送连接，凭据和下面的规则都还在，随时可以恢复。',
  }[st];
  body.append(h('p', { class: 'confirm-text' }, text));
  if (st === 'error' && e.last_error) body.append(h('p', { class: 'field-hint' }, '错误信息：', h('code', {}, e.last_error)));
  if (e.enabled && !d.online) body.append(banner('', '手机现在离线。服务器仍在代收，手机上线后补发。'));
  const stat = (label, n, tone) => h('div', { class: 'fcm-stat' + (n && tone ? ' ' + tone : '') }, h('b', {}, fmtNum(n || 0)), h('small', {}, label));
  body.append(h('div', { class: 'fcm-stats', title: '最近 24 小时' },
    stat('24 小时代收', t.recv), stat('已送达', t.delivered), stat('送达失败', t.failed, 'bad'), stat('没有转发', t.filtered)));
  body.append(h('div', { class: 'form-actions' }, e.enabled
    ? [btn('暂停接管', { icon: 'ban', onClick: () => fcmPause(d) }),
      ['error', 'connecting'].includes(st) && btn('立即重连', { icon: 'refresh', onClick: e2 => fcmAction(d, 'reconnect', '正在重连', e2.currentTarget) })]
    : btn('恢复接管', { kind: 'primary', icon: 'rotate', onClick: e2 => fcmAction(d, 'enable', '已恢复接管', e2.currentTarget) })));
  if (S.detail.fcm) body.append(fcmRules(d, S.detail.fcm));
  body.append(h('div', { class: 'fcm-foot' },
    h('span', { class: 'field-hint' }, `凭据尾号 ${e.android_last4 || '????'}，加密保存在服务器上。`),
    btn('清除凭据', { kind: 'sm danger', icon: 'trash', onClick: () => fcmDelete(d) })));
  return card;
}
function fcmRules(d, det) {
  const stats = det.stats || [], allow = det.allow || [];
  const allowMap = new Map(allow.map(a => [a.pkg, a])), statMap = new Map(stats.map(x => [x.pkg, x]));
  const pkgs = [...new Set([...stats.map(x => x.pkg), ...allow.map(a => a.pkg)])];
  const rows = pkgs.map(pkg => {
    const x = statMap.get(pkg) || {};
    const counts = [x.recv && `代收 ${fmtNum(x.recv)}`, x.failed && `失败 ${fmtNum(x.failed)}`, x.filtered && `没有转发 ${fmtNum(x.filtered)}`].filter(Boolean).join(' · ');
    return h('div', { class: 'rule' },
      h('div', { class: 'rule-app' }, h('b', {}, appName(pkg)), h('small', { class: 'mono' }, pkg)),
      h('div', { class: 'rule-count' + (x.failed ? ' bad' : '') }, counts || '最近 24 小时没有消息'),
      segmented(FCM_RULES, ruleOf(allowMap.get(pkg)), (v, b) => setRule(d, pkg, v, b), appName(pkg) + '的转发规则'));
  });
  return h('div', { class: 'stack rules-wrap' },
    h('div', { class: 'rules-head' }, h('h3', {}, '按应用转发'), btn('添加应用', { kind: 'sm', icon: 'plus', onClick: () => addRule(d) })),
    h('p', { class: 'field-hint' }, '默认按优先级：高优先级的推送立即送到手机；普通优先级的不单独唤醒手机，等下次心跳时一起送，最多晚几十分钟。哪个应用的通知总是来得慢，就切到“全部立即”。系统组件的消息不转发。'),
    rows.length ? h('div', { class: 'rules' }, rows)
      : h('p', { class: 'muted' }, '最近 24 小时还没有收到 FCM 消息。所有应用默认按优先级转发，也可以先给某个应用设好规则。'));
}
async function setRule(d, pkg, rule, button) {
  const group = [...button.parentElement.children];
  group.forEach(b => { b.disabled = true; });
  try {
    await api('POST', fcmPath(d, 'allow'), { pkg, allowed: rule !== 'off', all_priorities: rule === 'all' });
    toast(`${appName(pkg)}：${FCM_RULES.find(r => r[0] === rule)[1]}`);
    await reload(loadDevice);
  } catch (e) {
    toast(errText(e), 'bad');
    group.forEach(b => { b.disabled = false; });
  }
}
function addRule(d) {
  const pkg = h('input', { type: 'text', class: 'mono', required: true, placeholder: 'com.google.android.gm', autocomplete: 'off', spellcheck: 'false' });
  let rule = 'all';
  const ruleBox = h('div', {});
  const drawRule = () => ruleBox.replaceChildren(segmented(FCM_RULES, rule, v => { rule = v; drawRule(); }, '转发规则'));
  drawRule();
  openDialog({
    title: '添加应用规则',
    body: h('div', { class: 'stack' },
      field('应用包名', pkg, '还没推送过消息的应用也可以先设好。'),
      h('div', { class: 'chips' }, FCM_SUGGEST.map(p => h('button', { type: 'button', class: 'chip', title: p, onclick: () => { pkg.value = p; } }, APPS[p] || p))),
      field('转发规则', ruleBox, '不转发：服务器收到后直接丢弃。按优先级：高优先级立即送达，普通优先级随下次心跳送达。全部立即：每条都立即唤醒手机，更费电。')),
    actions: [{ label: '取消' }, {
      label: '保存', primary: true, onClick: async () => {
        const p = pkg.value.trim();
        if (!PKG_RE.test(p)) throw new Error(ERR.invalid_to);
        await api('POST', fcmPath(d, 'allow'), { pkg: p, allowed: rule !== 'off', all_priorities: rule === 'all' });
        toast('规则已保存');
        reload(loadDevice);
      },
    }],
  });
  setTimeout(() => pkg.focus(), 0);
}
async function fcmAction(d, action, okMsg, button) {
  if (button) setBusy(button, true);
  try { await api('POST', fcmPath(d, action)); toast(okMsg); await reload(loadDevice); }
  catch (e) { toast(errText(e), 'bad'); }
  finally { if (button) setBusy(button, false); }
}
function fcmPause(d) {
  confirmDialog({
    title: '暂停 FCM 接管', ok: '暂停', danger: false,
    text: ['暂停后服务器断开“', strong(d.name || d.id), '”的 Google 推送连接，这台手机暂时收不到经服务器代收的推送。凭据和规则会保留，随时可以在这里或手机上恢复。'],
    onOk: async () => { await api('POST', fcmPath(d, 'disable')); toast('已暂停接管'); reload(loadDevice); },
  });
}
function fcmDelete(d) {
  confirmDialog({
    title: '清除 FCM 凭据', ok: '清除',
    text: ['清除“', strong(d.name || d.id), '”在服务器上的 Google 凭据、转发规则、统计和还没送出的 FCM 消息。之后要在手机上重新开启接管。'],
    onOk: async () => { await api('DELETE', fcmPath(d)); toast('已清除'); reload(loadDevice); },
  });
}
function fcmSetupSteps() {
  return h('div', { class: 'stack' },
    h('ol', { class: 'steps' },
      h('li', {}, '在服务器上生成一个密钥，用来加密保存各手机的 Google 凭据：', codeBox('openssl rand -hex 32')),
      h('li', {}, '在 docker-compose.yml 所在目录的 .env 文件里加一行 ', h('code', {}, 'XPUSH_FCM_KEY=刚才生成的密钥'), '，然后运行：', codeBox('docker compose up -d')),
      h('li', {}, '密钥请妥善保管，不要更换：换了以后已保存的凭据就解不开，各手机要重新开启。')),
    h('p', { class: 'field-hint' }, '完整说明见', h('a', { href: usageDocsUrl().replace(/#.*$/, '#fcm-接管'), target: '_blank', rel: 'noopener noreferrer' }, '使用说明'), '。'));
}
function showFCMSetup() {
  openDialog({
    title: '启用 FCM 接管', wide: true,
    body: [h('p', { class: 'confirm-text' }, 'FCM 接管让服务器替手机接收 Google 推送再转回手机，解决国内收不到 Gmail 等境外应用通知的问题。启用后，每台手机在自己的 XPush WebUI 里开启。'), fcmSetupSteps()],
    actions: [{ label: '知道了', primary: true }],
  });
}

/* ---------------- send ---------------- */
const PKG_KEY = 'xpush.admin.pkgs';
// Packages sent from this page, most recent first.
function savedPkgs() {
  let saved = [];
  try { saved = JSON.parse(localStorage.getItem(PKG_KEY) || '[]'); } catch { /* ignore */ }
  return (Array.isArray(saved) ? saved : []).filter(p => typeof p === 'string' && PKG_RE.test(p)).slice(0, 8);
}
function rememberPkg(p) {
  try { localStorage.setItem(PKG_KEY, JSON.stringify([p, ...savedPkgs().filter(x => x !== p)].slice(0, 8))); } catch { /* ignore */ }
}
// Quick picks: common apps first (stable order), then packages used here before.
const quickPkgs = () => [...new Set([DEFAULT_PKG, 'com.tencent.mobileqq', 'org.telegram.messenger', ...savedPkgs()])].slice(0, 6);
function sendPayload(f, cancel) {
  const b = { to: f.to.trim() };
  if (cancel) b.collapse_id = f.collapse_id;
  else {
    b.title = f.title;
    for (const k of ['body', 'link', 'channel', 'collapse_id', 'icon', 'small_icon', 'importance']) if (f[k]) b[k] = f[k];
    if (f.ttl) b.ttl = Number(f.ttl);
  }
  if (f.user_id && f.user_id !== '0') b.user_id = Number(f.user_id);
  if (f.device) b.device = f.device;
  return b;
}
function curlFor(f) {
  const json = JSON.stringify(sendPayload({ ...f, to: f.to || DEFAULT_PKG, title: f.title || '标题' }, false)).replace(/'/g, `'\\''`);
  return `curl ${curlEndpoint()} \\\n  -H 'Authorization: Bearer <API_TOKEN>' \\\n  -H 'Content-Type: application/json' \\\n  -d '${json}'`;
}
const newSendForm = () => ({
  to: DEFAULT_PKG, title: '测试通知', body: '来自 XPush 管理后台的测试推送', link: '', device: '', importance: '',
  channel: '', collapse_id: '', icon: '', small_icon: '', ttl: '', user_id: '0', more: false,
});
function renderSend() {
  const f = S.sendForm || (S.sendForm = newSendForm());
  const devs = S.devices.filter(d => !d.revoked_at);
  if (f.device && !devs.some(d => d.id === f.device)) f.device = '';
  for (const k of ['icon', 'small_icon']) if (f[k] && !S.icons.some(i => i.name === f[k])) f[k] = '';
  const ctl = {};
  const bind = (key, el) => {
    ctl[key] = el;
    el.value = f[key];
    const on = () => { f[key] = el.value; update(); };
    el.addEventListener('input', on);
    el.addEventListener('change', on);
    return el;
  };
  const pkgList = h('datalist', { id: 'pkg-list' }, [...new Set([...savedPkgs(), ...Object.keys(APPS)])].map(p => opt(p, APPS[p] || '')));
  const to = bind('to', h('input', { type: 'text', list: 'pkg-list', required: true, class: 'mono', placeholder: DEFAULT_PKG, autocomplete: 'off', spellcheck: 'false' }));
  const chips = h('div', { class: 'chips' }, quickPkgs().map(p => h('button', {
    type: 'button', class: 'chip', title: p, onclick: () => { to.value = p; f.to = p; update(); },
  }, APPS[p] || p)));
  const title = bind('title', h('input', { type: 'text', maxlength: 256, required: true }));
  const body = bind('body', h('textarea', { rows: 3, maxlength: 4096 }));
  const link = bind('link', h('input', { type: 'text', maxlength: 2048, placeholder: '例如 tg://resolve?domain=telegram，留空打开应用首页', spellcheck: 'false' }));
  const device = bind('device', h('select', {}, opt('', '全部设备'), devs.map(d => opt(d.id, d.name ? `${d.name} · ${d.id}` : d.id))));
  const importance = bind('importance', h('select', {}, opt('', '高：弹出横幅'), opt('default', '中：不弹出'), opt('low', '低：静默')));
  const channel = bind('channel', h('input', { type: 'text', maxlength: 40, placeholder: '推送' }));
  const collapse = bind('collapse_id', h('input', { type: 'text', maxlength: 64, class: 'mono', placeholder: '例如 cpu-alert', spellcheck: 'false' }));
  const iconOpts = () => [opt('', '不使用'), S.icons.map(i => opt(i.name, i.name))];
  const bigIcon = bind('icon', h('select', {}, iconOpts()));
  const smallIcon = bind('small_icon', h('select', {}, iconOpts()));
  const ttl = bind('ttl', h('select', {}, opt('', '7 天'), opt('600', '10 分钟'), opt('3600', '1 小时'), opt('86400', '1 天'), opt('2592000', '30 天')));
  const user = bind('user_id', h('select', {}, opt('0', '主用户'), opt('999', '应用分身 999')));
  const more = h('details', { class: 'more', open: f.more, ontoggle: e => { f.more = e.currentTarget.open; } },
    h('summary', {}, icon('chevron', 14), '更多选项'),
    h('div', { class: 'form-grid' },
      field('发送到', device), field('重要性', importance, '只在第一次创建该类别时生效。'),
      field('通知类别', channel), field('替换标识', collapse, '相同标识的新通知会替换旧通知；撤回也靠它。'),
      field('大图标', bigIcon), field('小图标', smallIcon, '只取透明通道，应为单色剪影。'),
      field('离线保留', ttl), field('用户', user)));
  const sendBtn = h('button', { type: 'submit', class: 'btn primary' }, icon('send', 16), '发送');
  const cancelBtn = h('button', { type: 'button', class: 'btn', title: '撤回带有同一替换标识的通知' }, icon('undo', 16), '撤回');
  const formErr = h('p', { class: 'form-error', role: 'alert', hidden: true });
  const form = h('form', { class: 'card card-body stack', novalidate: true },
    field('以哪个应用的名义显示', to, '填包名。通知会用这个应用的名字和图标显示，点按打开它。'), chips,
    field('标题', title), field('正文', body), field('点按后打开', link), more, formErr,
    h('div', { class: 'form-actions' }, sendBtn, cancelBtn));

  // Right column: live preview, curl, result.
  const pvApp = h('span', { class: 'notif-app' }), pvName = h('span', {}), pvTitle = h('div', { class: 'notif-title' }), pvBody = h('div', { class: 'notif-body' });
  const pvIcon = h('img', { class: 'notif-icon', alt: '', hidden: true });
  const preview = h('div', { class: 'notif' }, h('div', { class: 'notif-main' }, h('div', { class: 'notif-top' }, pvApp, pvName, h('span', {}, '· 现在')), pvTitle, pvBody), pvIcon);
  const curl = codeBox('');
  const result = h('div', { class: 'card-body' });
  const resultCard = h('section', { class: 'card', hidden: true }, cardHead('发送结果'), result);
  function update() {
    const pkg = f.to.trim();
    pvName.textContent = pkg ? appName(pkg) : '应用名称';
    pvApp.textContent = (pvName.textContent[0] || 'X').toUpperCase();
    pvTitle.textContent = f.title || '标题';
    pvBody.textContent = f.body;
    pvBody.hidden = !f.body;
    const ic = f.icon && S.icons.find(i => i.name === f.icon);
    if (ic) iconURL(ic.name, ic.sha).then(u => { pvIcon.src = u; pvIcon.hidden = false; }).catch(() => {});
    else pvIcon.hidden = true;
    curl.set(curlFor(f));
    cancelBtn.disabled = !f.collapse_id;
  }
  function check(cancel) {
    if (!PKG_RE.test(f.to.trim())) return `${ERR.invalid_to}，例如 ${DEFAULT_PKG}`;
    if (cancel) return f.collapse_id ? '' : '撤回需要先在“更多选项”里填写替换标识';
    return f.title.trim() ? '' : '标题不能为空';
  }
  async function submit(cancel) {
    const msg = check(cancel);
    formErr.textContent = msg; formErr.hidden = !msg;
    if (msg) { if (!cancel && !f.title.trim()) title.focus(); else to.focus(); return; }
    const b = cancel ? cancelBtn : sendBtn;
    setBusy(b, true);
    try {
      const payload = sendPayload(f, cancel);
      const res = await api('POST', cancel ? 'cancel' : 'send', payload);
      rememberPkg(payload.to);
      track(res, cancel, payload.to);
    } catch (e) {
      formErr.textContent = errText(e); formErr.hidden = false;
    } finally {
      setBusy(b, false);
      cancelBtn.disabled = !f.collapse_id;
    }
  }
  form.addEventListener('submit', e => { e.preventDefault(); submit(false); });
  cancelBtn.addEventListener('click', () => submit(true));

  async function track(res, cancel, pkg) {
    const my = ++S.track;
    const entries = Object.entries(res.seqs || {});
    resultCard.hidden = false;
    const rows = entries.map(([dev, seq]) => {
      const d = S.devices.find(x => x.id === dev);
      const slot = h('span', {}, badge('warn', 'clock', '等待送达'));
      return { dev, seq, slot, done: false, el: h('div', { class: 'result-row' }, icon(cancel ? 'undo' : 'send', 16),
        h('div', { class: 'grow' }, h('b', {}, d && d.name ? d.name : dev), h('small', {}, `${cancel ? '撤回' : '消息'} #${seq} · ${fmtClock(Date.now())}`)), slot) };
    });
    result.replaceChildren(...rows.map(r => r.el));
    if (!rows.length) result.replaceChildren(h('p', { class: 'muted' }, '没有发往任何设备。'));
    const query = new URLSearchParams({ pkg, size: Math.min(100, Math.max(30, rows.length)) });
    const deadline = Date.now() + 20000;
    while (rows.some(r => !r.done) && Date.now() < deadline) {
      await sleep(1500);
      if (S.track !== my || S.page !== 'send') return;
      let history;
      try { history = await api('GET', 'history?' + query); } catch { continue; }
      for (const r of rows) {
        const it = history.items.find(x => x.device === r.dev && x.seq === r.seq);
        if (it && it.state !== 'pending') { r.done = true; r.slot.replaceChildren(stateBadge(it, cancel)); }
      }
    }
    if (!rows.some(r => !r.done) || S.track !== my || S.page !== 'send') return;
    let devices = S.devices;
    try { devices = (await api('GET', 'devices')).devices; } catch { /* use the latest available list */ }
    for (const r of rows) {
      if (r.done) continue;
      const d = devices.find(x => x.id === r.dev);
      r.slot.replaceChildren(badge('warn', 'clock', d && !d.online ? '设备离线，上线后送达' : '仍在队列中'));
    }
  }
  update();
  return h('div', { class: 'send' }, form,
    h('div', { class: 'send-side' },
      h('section', { class: 'card' }, cardHead('通知预览', '示意，实际样式取决于手机'), h('div', { class: 'card-body notif-wrap' }, preview)),
      resultCard,
      h('section', { class: 'card' }, cardHead('用命令行发送'), h('div', { class: 'card-body stack' }, curl,
        h('span', { class: 'field-hint' }, '把 ', h('code', {}, '<API_TOKEN>'), ' 换成“接入”页里创建的令牌。', curlHint()))),
      pkgList));
}

/* ---------------- access: API tokens + notification icons ---------------- */
function accessTab() {
  if (/^#\/icons/.test(location.hash)) return 'icons';
  return hashParams().get('tab') === 'icons' ? 'icons' : 'tokens';
}
function renderAccess() {
  const tab = accessTab();
  const tabs = h('nav', { class: 'tabs', 'aria-label': '接入' },
    [['tokens', 'API 令牌', S.tokens.filter(t => !t.revoked_at).length], ['icons', '通知图标', S.icons.length]].map(([k, label, n]) =>
      h('a', { href: '#/access?tab=' + k, class: k === tab ? 'active' : null, 'aria-current': k === tab ? 'page' : null }, label, h('small', {}, fmtNum(n)))));
  return [tabs, ...[tab === 'tokens' ? renderTokens() : renderIcons()].flat()];
}

/* ---------------- icons ---------------- */
const ICON_RE = /^[a-zA-Z0-9._-]{1,64}$/;
function renderIcons() {
  return [uploadCard(), S.icons.length
    ? h('div', { class: 'icon-grid' }, S.icons.map(iconTile))
    : h('section', { class: 'card' }, empty('icons', '还没有图标', '上传后，发送时在 icon 或 small_icon 字段里填图标名即可。'))];
}
function iconTile(i) {
  return h('section', { class: 'card icon-tile' },
    h('div', { class: 'icon-prev' }, iconImg(i)),
    h('div', {}, h('div', { class: 'icon-name', title: i.name }, i.name), h('div', { class: 'icon-meta' }, `${i.width}×${i.height} · ${fmtBytes(i.bytes)}`)),
    h('div', { class: 'icon-actions' },
      btn('复制名称', { kind: 'sm', icon: 'copy', onClick: () => copy(i.name, '已复制图标名') }),
      btn('删除', { kind: 'sm danger', onClick: () => deleteIcon(i) })));
}
function uploadCard() {
  let blob = null;
  const input = h('input', { type: 'file', accept: 'image/png', class: 'sr-only' });
  const prev = h('img', { alt: '', hidden: true });
  const dropText = h('b', {}, '拖入 PNG，或点击选择');
  const dropSub = h('small', {}, '不超过 64 KB，宽高不超过 512 像素');
  const dropIcon = icon('upload', 22);
  const drop = h('label', { class: 'drop' }, input, dropIcon, prev, dropText, dropSub);
  const name = h('input', { type: 'text', class: 'mono', maxlength: 64, placeholder: '例如 server-alert', spellcheck: 'false', autocomplete: 'off' });
  const note = h('span', { class: 'field-hint' }, '字母、数字、. _ -，最长 64 位。');
  const err = h('p', { class: 'form-error', role: 'alert', hidden: true });
  const up = btn('上传', { icon: 'upload', kind: 'primary', disabled: true });
  const fail = msg => { err.textContent = msg; err.hidden = !msg; };
  const syncName = () => {
    const n = name.value.trim(), exists = S.icons.some(i => i.name === n);
    note.textContent = exists ? '已有同名图标，上传后会替换它。' : '字母、数字、. _ -，最长 64 位。';
    up.disabled = !blob || !n;
  };
  name.addEventListener('input', syncName);
  async function pick(file) {
    fail('');
    blob = null; prev.hidden = true; dropIcon.hidden = false;
    if (!file) return syncName();
    if (file.size > 65536) return fail(ERR.too_large), syncName();
    const head = new Uint8Array(await file.slice(0, 8).arrayBuffer());
    if (![137, 80, 78, 71, 13, 10, 26, 10].every((b, i) => head[i] === b)) return fail('只能上传 PNG 图片'), syncName();
    let w = 0, hh = 0;
    try { const bmp = await createImageBitmap(file); w = bmp.width; hh = bmp.height; bmp.close(); } catch { return fail(ERR.invalid_png), syncName(); }
    if (w > 512 || hh > 512) return fail(`图片是 ${w}×${hh}，宽高不能超过 512 像素`), syncName();
    blob = file;
    if (prev.src) URL.revokeObjectURL(prev.src);
    prev.src = URL.createObjectURL(file); prev.hidden = false; dropIcon.hidden = true;
    dropText.textContent = file.name; dropSub.textContent = `${w}×${hh} · ${fmtBytes(file.size)} · 点击更换`;
    if (!name.value.trim()) name.value = file.name.replace(/\.png$/i, '').replace(/[^a-zA-Z0-9._-]+/g, '-').replace(/^[-.]+|[-.]+$/g, '').slice(0, 64);
    syncName();
  }
  input.addEventListener('change', () => pick(input.files[0]));
  drop.addEventListener('dragover', e => { e.preventDefault(); drop.classList.add('over'); });
  drop.addEventListener('dragleave', () => drop.classList.remove('over'));
  drop.addEventListener('drop', e => { e.preventDefault(); drop.classList.remove('over'); pick(e.dataTransfer.files[0]); });
  up.addEventListener('click', async () => {
    const n = name.value.trim();
    if (!ICON_RE.test(n) || n === '.' || n === '..') return fail(ERR.invalid_icon_name);
    fail(''); setBusy(up, true);
    try {
      await api('PUT', 'icons/' + encodeURIComponent(n), blob);
      toast('图标已上传');
      await reload(loadIcons);
    } catch (e) { fail(errText(e)); } finally { setBusy(up, false); }
  });
  return h('section', { class: 'card' }, cardHead('上传图标'), h('div', { class: 'card-body upload' }, drop,
    h('div', { class: 'stack' }, field('图标名', name), note, err, h('div', { class: 'form-actions' }, up),
      h('span', { class: 'field-hint' }, '大图标 icon 显示在通知右侧；小图标 small_icon 显示在状态栏，只使用透明通道。'))));
}
function deleteIcon(i) {
  confirmDialog({
    title: '删除图标', ok: '删除',
    text: ['删除图标“', strong(i.name), '”？之后用这个名字发送会报“图标不存在”。已经在队列里的消息不受影响。'],
    onOk: async () => { await api('DELETE', 'icons/' + encodeURIComponent(i.name)); toast('图标已删除'); reload(loadIcons); },
  });
}

boot();
