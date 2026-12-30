// Machine management page "#/machines": list / add / revoke the current user's
// machines (agent tokens). "#/machines?add" opens the add dialog on arrival.
import { addAgent, getMachines, hubOrigin, revokeAgent, setMachinesCache } from './api.js';
import {
  MACHINE_NAME_HINT, MACHINE_NAME_RE, clear, confirmDialog, copyFrom, errMsg, fmtDate, h, modal, relTime, toast,
} from './util.js';
import { userButton } from './user.js';

const POLL_MS = 5000;

const PLATFORMS = [
  { id: 'linux', label: 'Linux', hint: '用平时登录的普通用户运行，不要加 sudo。需要先装 tmux，Ubuntu / Debian：sudo apt install -y tmux curl' },
  { id: 'macos', label: 'macOS', hint: '在“终端”里运行，不要加 sudo。需要先装 tmux：brew install tmux' },
  { id: 'windows', label: 'Windows', hint: '右键“开始”按钮，打开“终端管理员”或“PowerShell（管理员）”，粘贴运行。' },
  { id: 'android', label: 'Android', hint: '先从 F-Droid 安装 Termux，打开后粘贴运行。只能控制 Termux 里的命令行，不能控制手机屏幕。' },
];

export function installCommand(token, platform = 'linux') {
  const origin = hubOrigin();
  if (platform === 'windows') {
    return `$env:CCF_HUB='${origin}'; $env:CCF_TOKEN='${token}'; `
      + '[Net.ServicePointManager]::SecurityProtocol=[Net.SecurityProtocolType]::Tls12; '
      + `iwr ${origin}/dl/install.ps1 -UseBasicParsing | iex`;
  }
  return `curl -fsSL ${origin}/dl/install.sh | CCF_HUB=${origin} CCF_TOKEN=${token} sh`;
}

// isPrivateOrigin: true for addresses that only work inside a LAN or VPN.
export function isPrivateOrigin(origin) {
  const host = new URL(origin).hostname;
  if (host === 'localhost' || host === '[::1]' || /^\[f[cde]/.test(host)) return true;
  const m = /^(\d+)\.(\d+)\.\d+\.\d+$/.exec(host);
  if (!m) return false;
  const a = Number(m[1]);
  const b = Number(m[2]);
  return a === 10 || a === 127 || (a === 192 && b === 168) || (a === 169 && b === 254)
    || (a === 172 && b >= 16 && b <= 31) || (a === 100 && b >= 64 && b <= 127);
}

// installPicker: choose the target system, get the one command to run there.
function installPicker(token) {
  const host = h('div', { class: 'form' });
  const btns = PLATFORMS.map((p) => h('button', { class: 'seg-btn', type: 'button', onclick: () => select(p) }, p.label));
  function select(p) {
    btns.forEach((b, i) => b.setAttribute('aria-pressed', String(PLATFORMS[i] === p)));
    clear(host);
    host.appendChild(copyField('在目标机器上运行这条命令', installCommand(token, p.id), 5));
    host.appendChild(h('p', { class: 'field-hint' }, p.hint));
  }
  select(PLATFORMS[0]);
  return h('div', { class: 'form' },
    h('div', { class: 'seg', role: 'group', 'aria-label': '目标机器的系统' }, btns),
    host,
    isPrivateOrigin(hubOrigin())
      ? h('p', { class: 'field-hint' }, `当前是内网地址（${hubOrigin()}），外网机器无法用它加入。`) : null);
}

export function mountMachines(root, { openAdd = false } = {}) {
  let machines = null;
  let error = null;
  let timer = null;
  let disposed = false;
  let lastKey = '';

  const addBtn = h('button', { class: 'btn btn-primary btn-small', type: 'button' }, '＋ 添加机器');
  const list = h('main', { class: 'mlist' });
  root.appendChild(h('div', { class: 'page' },
    h('header', { class: 'topbar' },
      h('a', { class: 'icon-btn', href: '#/', 'aria-label': '返回总览' }, '‹'),
      h('div', { class: 'brand' }, h('span', null, '机器管理')),
      userButton()),
    h('div', { class: 'mlist-head' },
      h('p', { class: 'muted' }, '每台机器用独立的 token 接入，只有你能看到自己的机器。'),
      addBtn),
    list));
  addBtn.addEventListener('click', () => openAddDialog(refresh));

  async function refresh() {
    if (timer) { clearTimeout(timer); timer = null; }
    if (disposed) return;
    try {
      const data = await getMachines();
      if (disposed) return;
      machines = Array.isArray(data) ? data : [];
      setMachinesCache(machines);
      error = null;
    } catch (e) {
      if (disposed || e.status === 401) return;
      if (!error) toast(errMsg(e), 'error');
      error = e;
    }
    render();
    if (!disposed && !document.hidden) timer = setTimeout(refresh, POLL_MS);
  }
  function onVisibility() {
    if (!document.hidden && !timer) refresh();
  }
  document.addEventListener('visibilitychange', onVisibility);

  function render() {
    // Relative times change, so include the current minute in the key.
    const key = JSON.stringify([machines && machines.map(stripSessions), error && error.message, Math.floor(Date.now() / 60000)]);
    if (key === lastKey) return;
    lastKey = key;
    clear(list);
    if (!machines) {
      list.appendChild(h('div', { class: 'empty' }, error ? errMsg(error) : '加载中…'));
      return;
    }
    if (machines.length === 0) {
      list.appendChild(h('div', { class: 'empty' },
        h('p', null, '还没有添加机器。'),
        h('p', { class: 'muted' }, '点“添加机器”，然后在目标机器上运行生成的安装命令。')));
      return;
    }
    for (const mv of machines) list.appendChild(renderRow(mv));
  }

  function renderRow(mv) {
    const m = mv.machine;
    const state = mv.online ? 'on' : m ? 'off' : 'new';
    const stateText = { on: '在线', off: '离线', new: '从未连接' }[state];
    const rows = [
      ['最后在线', mv.online ? '现在' : m ? relTime(mv.last_seen) : '—', mv.last_seen ? fmtDate(mv.last_seen) : ''],
      ['主机名', m ? m.hostname || '—' : '—'],
      ['系统', m ? [m.os, m.arch].filter(Boolean).join(' / ') || '—' : '—'],
      ['agent 版本', m ? m.agent_version || '—' : '—'],
      ['添加时间', fmtDate(mv.created)],
    ];
    const revoke = h('button', { class: 'btn btn-small btn-danger-outline', type: 'button' }, '吊销');
    revoke.addEventListener('click', () => doRevoke(mv.name));
    const actions = [revoke];
    if (!m) {
      const help = h('button', { class: 'btn btn-small', type: 'button' }, '安装方法');
      help.addEventListener('click', () => openInstallHelp(mv.name, { onMachinesPage: true }));
      actions.unshift(help);
    }
    return h('section', { class: 'mrow mrow-' + state },
      h('div', { class: 'mrow-head' },
        h('span', { class: 'dot ' + (state === 'on' ? 'on' : 'off'), 'aria-hidden': 'true' }),
        h('span', { class: 'mname' }, mv.name),
        h('span', { class: 'mstate ' + state }, stateText),
        h('span', { class: 'mrow-actions' }, actions)),
      h('dl', { class: 'mrow-info' }, rows.map(([k, v, title]) =>
        h('div', null, h('dt', null, k), h('dd', title ? { title } : null, v)))));
  }

  async function doRevoke(name) {
    const ok = await confirmDialog('吊销机器',
      `确定吊销机器“${name}”吗？\n\n该机器会立即离线，原来的 token 永久失效。之后如需再接入，需要重新添加并在该机器上重新运行安装命令。`,
      { okText: '吊销', danger: true });
    if (!ok) return;
    try {
      await revokeAgent(name);
      toast(`已吊销“${name}”`, 'ok');
    } catch (e) {
      if (e.status === 401) return;
      toast(e.status === 404 ? `机器“${name}”已不存在` : errMsg(e), 'error');
    }
    refresh();
  }

  refresh();
  if (openAdd) setTimeout(() => { if (!disposed) openAddDialog(refresh); }, 0);

  return () => {
    disposed = true;
    if (timer) clearTimeout(timer);
    document.removeEventListener('visibilitychange', onVisibility);
  };
}

function stripSessions(mv) {
  return [mv.name, mv.online, mv.last_seen, mv.created, mv.machine];
}

// openAddDialog asks for a name, registers it, then shows the one-time result.
export function openAddDialog(onAdded) {
  const input = h('input', {
    class: 'input', type: 'text', placeholder: '例如 macbook、aws-dev', autocapitalize: 'off', autocorrect: 'off',
    spellcheck: 'false', autocomplete: 'off', enterkeyhint: 'done', maxlength: '64',
  });
  const err = h('div', { class: 'field-err', role: 'alert' });
  const ok = h('button', { class: 'btn btn-primary', type: 'submit' }, '添加');
  const form = h('form', { class: 'form' },
    h('label', { class: 'field' }, h('span', { class: 'field-label' }, '机器名字'), input,
      h('span', { class: 'field-hint' }, MACHINE_NAME_HINT), err));
  const validate = () => {
    const v = input.value.trim();
    if (!v) return '请输入名字';
    if (!MACHINE_NAME_RE.test(v)) return '名字不合法：' + MACHINE_NAME_HINT;
    return '';
  };
  input.addEventListener('input', () => { err.textContent = input.value ? validate() : ''; });
  let busy = false;
  const submit = async (e) => {
    e.preventDefault();
    if (busy) return;
    const msg = validate();
    err.textContent = msg;
    if (msg) return;
    busy = true;
    ok.disabled = true;
    ok.textContent = '添加中…';
    try {
      const r = await addAgent(input.value.trim());
      m.close();
      showResult(r.name || input.value.trim(), r.token);
      if (onAdded) onAdded();
    } catch (ex) {
      if (ex.status === 409) err.textContent = '已存在同名机器';
      else if (ex.status === 400) err.textContent = '名字不合法：' + MACHINE_NAME_HINT;
      else if (ex.status !== 401) err.textContent = errMsg(ex);
      input.select();
    } finally {
      busy = false;
      ok.disabled = false;
      ok.textContent = '添加';
    }
  };
  form.addEventListener('submit', submit);
  ok.addEventListener('click', submit);
  const m = modal({
    title: '添加机器',
    body: form,
    actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '取消'), ok],
  });
  setTimeout(() => input.focus(), 30);
}

export function copyField(label, value, rows) {
  const field = rows > 1
    ? h('textarea', { class: 'input mono copy-text', readonly: true, rows: String(rows), spellcheck: 'false', 'aria-label': label })
    : h('input', { class: 'input mono copy-text', type: 'text', readonly: true, spellcheck: 'false', 'aria-label': label });
  field.value = value;
  field.addEventListener('focus', () => field.select());
  const btn = h('button', { class: 'btn btn-small copy-btn', type: 'button' }, '复制');
  btn.addEventListener('click', async () => {
    if (await copyFrom(field)) {
      btn.textContent = '已复制';
      setTimeout(() => { btn.textContent = '复制'; }, 1500);
    }
  });
  return h('div', { class: 'field' },
    h('div', { class: 'copy-head' }, h('span', { class: 'field-label' }, label), btn),
    field);
}

// showResult shows the token and install command. They are never retrievable
// again, so the dialog doesn't close on backdrop clicks.
export function showResult(name, token) {
  const done = h('button', { class: 'btn btn-primary', type: 'button' }, '我已保存');
  const m = modal({
    title: `已添加“${name}”`,
    backdrop: false,
    body: h('div', { class: 'form' },
      h('div', { class: 'warn-box', role: 'alert' },
        h('strong', null, '命令只显示这一次，请现在就复制。'),
        h('span', null, '关闭后无法再次查看；丢失只能吊销后重新添加。')),
      installPicker(token),
      h('p', { class: 'field-hint' }, '几秒后这台机器会显示“在线”，之后开机自动连接。')),
    actions: [done],
  });
  done.addEventListener('click', () => m.close());
}

// openInstallHelp explains how to connect a machine whose token was already shown.
export function openInstallHelp(name, { onMachinesPage = false } = {}) {
  const actions = [];
  const close = h('button', { class: 'btn' + (onMachinesPage ? ' btn-primary' : ''), type: 'button' }, '知道了');
  if (!onMachinesPage) {
    actions.push(close);
    actions.push(h('button', { class: 'btn btn-primary', type: 'button', onclick: () => { m.close(); location.hash = '#/machines'; } }, '前往机器管理'));
  } else {
    actions.push(close);
  }
  const m = modal({
    title: `接入“${name}”`,
    body: h('div', { class: 'form' },
      h('p', null, `机器“${name}”已添加，但还没有连接过。在目标机器上运行添加时保存的命令（把 <token> 换成当时的 token）：`),
      installPicker('<token>'),
      h('p', { class: 'muted' }, 'token 只在添加时显示一次，之后无法再查看。如果没有保存，请在“机器管理”里吊销这台机器，然后重新添加，就会得到新的命令。')),
    actions,
  });
  close.addEventListener('click', () => m.close());
}
