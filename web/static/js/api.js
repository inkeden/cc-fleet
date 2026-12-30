// Hub HTTP API client. All paths are relative so the app also works when the
// hub is mounted under a sub-path behind a reverse proxy.

export class ApiError extends Error {
  constructor(message, status) {
    super(message);
    this.status = status;
  }
}

let unauthorizedHandler = () => {};
export function onUnauthorized(fn) {
  unauthorizedHandler = fn;
}

// The account this page was loaded for, sent along with every request. The hub
// refuses it once the browser is logged in as somebody else (another tab), so
// a page left open can never show or control the new account's machines.
let pageUser = '';
export function setPageUser(name) { pageUser = name || ''; }
// pageUserParam adds the same to a WebSocket's query (no headers there).
export function pageUserParam(params) {
  if (pageUser) params.as = pageUser;
  return params;
}
const ACCOUNT_CHANGED = 'account changed';
// restart drops everything this page holds and starts at the overview.
export function restart() {
  history.replaceState(null, '', '#/');
  location.reload();
}

const HTTP_MSG = {
  400: '请求无效',
  401: '未登录或登录已过期',
  403: '没有权限',
  404: '机器不存在',
  409: '机器离线',
  429: '请求过于频繁，请稍后再试',
  500: 'Hub 内部错误',
  502: 'Hub 网关错误',
  503: 'Hub 暂时不可用',
  504: '请求超时：机器没有响应',
};

export async function api(path, { method = 'GET', body } = {}) {
  const opts = { method, credentials: 'same-origin', cache: 'no-store', headers: {} };
  if (pageUser) opts.headers['X-Ccf-User'] = pageUser;
  if (method !== 'GET') {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body ?? {});
  }
  let res;
  try {
    res = await fetch(path, opts);
  } catch {
    throw new ApiError('网络错误：无法连接到 Hub', 0);
  }
  const text = await res.text().catch(() => '');
  let data = null;
  if (text) {
    try { data = JSON.parse(text); } catch { data = null; }
  }
  if (res.status === 401 && path !== 'api/login') {
    unauthorizedHandler();
    throw new ApiError('登录已失效，请重新登录', 401);
  }
  if (!res.ok) {
    let msg = HTTP_MSG[res.status] || `请求失败（HTTP ${res.status}）`;
    const detail = data && typeof data.error === 'string' ? data.error : '';
    if (detail === ACCOUNT_CHANGED) {
      restart();
      throw new ApiError('这个浏览器已登录其他账号，正在刷新', res.status);
    }
    if (detail && detail !== 'unauthorized') msg += `：${detail}`;
    throw new ApiError(msg, res.status);
  }
  return data;
}

let hubUrl = '';
export const getMe = async () => { // -> {username, role, hub_url?}
  const me = await api('api/me');
  hubUrl = (me && me.hub_url) || '';
  return me;
};
// hubOrigin is the address machines should use: the configured one, else the
// one this page was opened with.
export const hubOrigin = () => hubUrl || location.origin;
export const login = (username, password) => api('api/login', { method: 'POST', body: { username, password } });
export const logout = () => api('api/logout', { method: 'POST', body: {} });
// all=true adds ?all=1 so an admin gets every user's machines (each with owner).
export const getMachines = (all) => api('api/machines' + (all ? '?all=1' : ''));
// 204; old password wrong -> 403, too short -> 400.
export const changePassword = (oldPassword, newPassword) =>
  api('api/password', { method: 'POST', body: { old_password: oldPassword, new_password: newPassword } });
// -> {name, token}; token is returned only this once. Invalid name 400, duplicate 409.
export const addAgent = (name) => api('api/agents', { method: 'POST', body: { name } });
// 204; unknown 404.
export const revokeAgent = (name) => api(`api/agents/${encodeURIComponent(name)}`, { method: 'DELETE' });

// call forwards an RPC to a machine; resolves to CallResp.data, rejects with
// CallResp.error (shown verbatim) when ok=false. An admin may pass owner to
// target another user's machine.
export async function call(machine, method, params, owner) {
  const q = owner ? `?owner=${encodeURIComponent(owner)}` : '';
  const r = await api(`api/machines/${encodeURIComponent(machine)}/call${q}`, {
    method: 'POST',
    body: { method, params },
  });
  if (!r || !r.ok) throw new ApiError((r && r.error) || '操作失败（未知错误）', 200);
  return r.data;
}

// ---- M4 system control (RPC through call(); admin passes owner) ----
// Each resolves to the method's result struct (see proto.go M4 block), or
// rejects with the agent's error message (shown verbatim).
export const sysInfo = (machine, owner) => call(machine, 'sys.info', {}, owner);
export const procList = (machine, owner) => call(machine, 'proc.list', {}, owner);
export const procKill = (machine, pid, signal, owner) =>
  call(machine, 'proc.kill', { pid, signal: signal || '' }, owner);
export const svcList = (machine, scope, owner) =>
  call(machine, 'svc.list', { scope: scope || '' }, owner);
export const svcAction = (machine, name, scope, action, owner) =>
  call(machine, 'svc.action', { name, scope: scope || '', action }, owner);
export const fileList = (machine, path, owner) => call(machine, 'file.list', { path }, owner);
// offset/limit in bytes; limit 0 = server default cap. Result.data is base64.
export const fileRead = (machine, path, offset, limit, owner) =>
  call(machine, 'file.read', { path, offset: offset || 0, limit: limit || 0 }, owner);
// dataB64 is base64 of the file bytes (JSON []byte). mode is octal ("0644").
export const fileWrite = (machine, path, dataB64, { mode = '', backup = false } = {}, owner) =>
  call(machine, 'file.write', { path, data: dataB64, mode, backup }, owner);
export const fileMkdir = (machine, path, owner) => call(machine, 'file.mkdir', { path }, owner);
export const fileDelete = (machine, path, recursive, owner) =>
  call(machine, 'file.delete', { path, recursive: !!recursive }, owner);
export const fileMove = (machine, from, to, owner) => call(machine, 'file.move', { from, to }, owner);

// ---- M6 RustDesk discovery (rustdesk.info) ----
// Resolves to RustDeskInfo {installed, id, version, note}.
export const rustDeskInfo = (machine, owner) => call(machine, 'rustdesk.info', {}, owner);

// ---- Browser remote desktop (vnc.info / vnc.ensure) ----
// Resolves to VncInfo {available, port?, os?, note?}.
export const vncInfo = (machine, owner) => call(machine, 'vnc.info', {}, owner);
// One-click: ask the agent to start a loopback VNC server (or report what is
// missing). Resolves to VncEnsure {ready, port?, os?, action?, need?, command?, note?}.
export const vncEnsure = (machine, owner, port) =>
  call(machine, 'vnc.ensure', port ? { port } : {}, owner);

// tailWsUrl builds the WebSocket URL for /ws/tail (live log follow).
export function tailWsUrl({ machine, owner, path, lines, follow }) {
  const u = new URL('ws/tail', location.href);
  u.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
  const p = { machine, path };
  if (owner) p.owner = owner;
  if (lines != null) p.lines = String(lines);
  if (follow) p.follow = '1';
  u.search = new URLSearchParams(pageUserParam(p)).toString();
  return u.toString();
}

// ---- M4 port-forward preview (public reverse proxy; see PROTOCOL §11.3) ----
// createForward returns a ForwardView {token,url,created,expires,...}.
export const createForward = (machine, port, ttlSeconds, owner) =>
  api(`api/machines/${encodeURIComponent(machine)}/forward` + (owner ? `?owner=${encodeURIComponent(owner)}` : ''),
    { method: 'POST', body: ttlSeconds ? { port, ttl_seconds: ttlSeconds } : { port } });
// listForwards -> ForwardView[]; admins pass all=true to see every user's.
export const listForwards = (all) => api('api/forwards' + (all ? '?all=1' : ''));
// revokeForward removes a forward by token; 204.
export const revokeForward = (token) => api(`api/forwards/${encodeURIComponent(token)}`, { method: 'DELETE' });

// ---- activity reporting (POST /api/activity) ----
// events: [{t, route, target}]. Failures are swallowed by the caller.
export const reportActivity = (events) => api('api/activity', { method: 'POST', body: { events } });

// ---- session events & Web Push (browser <-> hub) ----
// getEvents -> EventView[] (newest first). params: {machine, session, limit, before, owner}.
export const getEvents = (params) => api('api/events' + qs(params));
// getVapid -> {public_key} (base64url); empty public_key means push is unconfigured.
export const getVapid = () => api('api/push/vapid');
// pushSubscribe stores a PushSubscription (sub.toJSON()); 204.
export const pushSubscribe = (sub) => api('api/push/subscribe', { method: 'POST', body: sub });
// pushUnsubscribe removes a subscription by endpoint; 204.
export const pushUnsubscribe = (endpoint) => api('api/push/unsubscribe', { method: 'POST', body: { endpoint } });

// ---- admin API (/api/admin/*; 404 for non-admins) ----
const qs = (params) => {
  const u = new URLSearchParams();
  for (const [k, v] of Object.entries(params || {})) {
    if (v != null && v !== '') u.set(k, String(v));
  }
  const s = u.toString();
  return s ? '?' + s : '';
};

export const adminUsers = () => api('api/admin/users');
export const adminCreateUser = (req) => api('api/admin/users', { method: 'POST', body: req });
export const adminUpdateUser = (name, req) => api(`api/admin/users/${encodeURIComponent(name)}`, { method: 'POST', body: req });
export const adminDeleteUser = (name) => api(`api/admin/users/${encodeURIComponent(name)}`, { method: 'DELETE' });

export const adminMachines = () => api('api/admin/machines');
export const adminAddMachine = (owner, name) => api('api/admin/machines', { method: 'POST', body: { owner, name } });
export const adminRevokeMachine = (owner, name) =>
  api(`api/admin/machines/${encodeURIComponent(owner)}/${encodeURIComponent(name)}`, { method: 'DELETE' });
export const adminSetMachineRecord = (owner, name, enabled) =>
  api(`api/admin/machines/${encodeURIComponent(owner)}/${encodeURIComponent(name)}/record`, { method: 'POST', body: { enabled } });

export const adminAudit = (params) => api('api/admin/audit' + qs(params));
export const adminActivity = (params) => api('api/admin/activity' + qs(params));
export const adminRecordings = (params) => api('api/admin/recordings' + qs(params));
export const adminStorage = () => api('api/admin/storage');

// recordingCastUrl builds the asciicast URL; q filters to matching timestamps.
export function recordingCastUrl(id, q) {
  return `api/admin/recordings/${encodeURIComponent(id)}/cast${q ? qs({ q }) : ''}`;
}
// Fetch the raw asciicast text (or search result when q is set).
export async function fetchCast(id, q) {
  const res = await fetch(recordingCastUrl(id, q), {
    credentials: 'same-origin', cache: 'no-store', headers: pageUser ? { 'X-Ccf-User': pageUser } : {},
  });
  if (res.status === 401) { unauthorizedHandler(); throw new ApiError('登录已失效，请重新登录', 401); }
  if (!res.ok) throw new ApiError(HTTP_MSG[res.status] || `请求失败（HTTP ${res.status}）`, res.status);
  return res.text();
}

// Last machine list, shared between pages (used for titles and defaults).
let cache = null;
export function setMachinesCache(list) { cache = list; }
export function machinesCache() { return cache; }
export function findSession(machine, id) {
  const mv = cache && cache.find((m) => m.name === machine);
  const s = mv && (mv.sessions || []).find((x) => x.id === id);
  return { mv, s };
}
