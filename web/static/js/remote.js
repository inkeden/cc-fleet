// Remote desktop tool (rustdesk.info): detects RustDesk on the machine and, when
// a device id is known, offers a one-click rustdesk://<id> deep link that opens
// the control side's local RustDesk client for a direct connection. cc-fleet
// does not bundle a desktop; the relay (hbbs/hbbr) is self-hosted — both ends
// must point at the SAME relay. See docs/RUSTDESK.md.
import { hubOrigin, rustDeskInfo, vncInfo, vncEnsure } from './api.js';
import { copyField } from './machines.js';
import { clear, errMsg, h, toast } from './util.js';

export function mountRemote(body, { machine, owner }) {
  let disposed = false;

  // --- Browser remote desktop (noVNC over /ws/vnc) ---
  const vncHost = h('div', { class: 'ctl-cards' });
  body.appendChild(h('div', { class: 'admin-head ctl-head' }, h('p', { class: 'muted' }, '网页远程桌面（VNC，浏览器内直接操作）')));
  body.appendChild(vncHost);
  vncHost.appendChild(h('div', { class: 'empty' }, '检测中…'));

  function card(title, ...kids) {
    return h('section', { class: 'admin-card ctl-card' }, h('h3', { class: 'ctl-card-title' }, title), ...kids);
  }

  // openVnc: navigate to the in-browser viewer for this machine. port is the
  // VNC server's loopback port on the agent (5900 is implied, so it is omitted
  // from the hash to keep the URL clean; the hub also defaults to 5900).
  function openVnc(port) {
    let hash = '#/vnc/' + encodeURIComponent(machine);
    const q = [];
    if (owner) q.push('owner=' + encodeURIComponent(owner));
    if (port && port !== 5900) q.push('port=' + port);
    if (q.length) hash += '?' + q.join('&');
    location.hash = hash;
  }

  // manualPortForm: lets the user open a VNC server on a non-standard loopback
  // port, since auto-detection only probes 5900/5901/5902. The agent still only
  // ever dials 127.0.0.1 — the port is the single, range-validated knob.
  function manualPortForm(defaultPort) {
    const input = h('input', {
      class: 'input', type: 'number', min: '1', max: '65535',
      placeholder: String(defaultPort || 5900), value: '',
      'aria-label': 'VNC 端口', style: 'max-width:7em',
    });
    const form = h('form', { class: 'form', style: 'flex-direction:row;align-items:center;gap:.5rem' },
      input,
      h('button', { class: 'btn btn-small', type: 'submit' }, '按端口打开'));
    form.addEventListener('submit', (e) => {
      e.preventDefault();
      let p = parseInt(input.value, 10);
      if (!Number.isFinite(p) || p < 1 || p > 65535) p = defaultPort || 5900;
      openVnc(p);
    });
    return form;
  }

  function renderVnc(info) {
    clear(vncHost);
    info = info || {};
    if (info.available) {
      const openBtn = h('button', { class: 'btn btn-primary', type: 'button' }, '打开网页远程桌面');
      openBtn.addEventListener('click', () => openVnc(info.port));
      vncHost.appendChild(card('检测到 VNC 服务',
        h('p', { class: 'muted' }, '本机回环检测到 VNC 服务' + (info.port ? '（端口 ' + info.port + '）' : '') + '，可在浏览器里直接操作桌面，控制端无需安装任何 App。'),
        h('div', { class: 'card-actions' }, openBtn),
        h('p', { class: 'field-hint' }, '若 VNC 跑在其他端口，可在此手动指定：'),
        manualPortForm(info.port),
        h('p', { class: 'field-hint' }, 'VNC 服务自身的密码会在打开后由浏览器就地输入，cc-fleet 不经手该密码。')));
    } else {
      const ensureBtn = h('button', { class: 'btn btn-primary', type: 'button' }, '一键开启远程桌面');
      ensureBtn.addEventListener('click', () => ensureAndOpen(ensureBtn));
      vncHost.appendChild(card('未检测到 VNC 服务',
        h('p', { class: 'muted' }, info.note || '本机回环未检测到 VNC 服务（端口 5900）。'),
        h('p', { class: 'field-hint' }, '点「一键开启」让被控端自动拉起 VNC 服务（Linux + x11vnc 可直接开启；macOS / Windows 会给出开启步骤）。'),
        h('div', { class: 'card-actions' }, ensureBtn),
        h('p', { class: 'field-hint' }, '若已手动开好、或 VNC 跑在其他端口（探测只覆盖 5900/5901/5902），可在此直接按端口打开：'),
        manualPortForm(5900)));
    }
  }

  // renderEnsureResult shows the VncEnsure outcome when the agent could not
  // start a server itself: the reason plus a copy-paste command to finish.
  function renderEnsureResult(res) {
    clear(vncHost);
    const needLabel = {
      install: '需要先安装 VNC 服务端',
      manual: '需要手动开启',
      display: '没有可共享的图形桌面',
    }[res.need] || '暂时无法自动开启';
    const kids = [
      h('p', { class: 'muted' }, res.note || needLabel),
    ];
    // Windows: offer the one-click VNC installer (served at /dl/install-vnc.ps1)
    // plus an admin PowerShell one-liner that fetches and runs it.
    if (res.os === 'windows' && res.need === 'install') {
      const url = hubOrigin() + '/dl/install-vnc.ps1';
      // irm | iex (not -OutFile + &): keeps the script in memory so the UTF-8
      // body (served with charset=utf-8) is decoded correctly, instead of PS 5.1
      // re-reading a BOM-less file from disk as ANSI and mangling the Chinese.
      // The script's param()/Read-Host still work under iex (prompts for the
      // VNC password on the console); TLS1.2 prefix for older Windows.
      const oneLiner = 'powershell -ExecutionPolicy Bypass -Command "' +
        '[Net.ServicePointManager]::SecurityProtocol=[Net.SecurityProtocolType]::Tls12; ' +
        'irm ' + url + ' | iex"';
      kids.push(h('p', { class: 'field-hint' }, '在被控端的「管理员」PowerShell 里运行（会自动装 TightVNC、只绑 127.0.0.1 并让你设密码）：'));
      kids.push(copyField('管理员 PowerShell 命令', oneLiner, 2));
      kids.push(h('p', { class: 'field-hint' },
        '需要指定端口或传密码时，可下载脚本后带参运行：',
        h('a', { href: url, rel: 'noopener noreferrer', download: 'install-vnc.ps1' }, 'install-vnc.ps1'),
        '（如 .\\install-vnc.ps1 -Port 5901）'));
    } else if (res.command) {
      kids.push(h('p', { class: 'field-hint' }, '在被控端执行：'));
      kids.push(copyField('命令', res.command));
    }
    const retryBtn = h('button', { class: 'btn btn-primary', type: 'button' }, '完成后重试');
    retryBtn.addEventListener('click', () => loadVnc());
    kids.push(h('div', { class: 'card-actions' }, retryBtn));
    kids.push(h('p', { class: 'field-hint' }, '或在上一步用「按端口打开」直接指定端口。'));
    vncHost.appendChild(card(needLabel, ...kids));
  }

  async function ensureAndOpen(btn) {
    const label = btn.textContent;
    btn.disabled = true;
    btn.textContent = '正在开启…';
    try {
      const res = await vncEnsure(machine, owner);
      if (disposed) return;
      if (res && res.ready) {
        toast('远程桌面已就绪，正在打开…');
        openVnc(res.port);
        return;
      }
      renderEnsureResult(res || {});
    } catch (e) {
      if (disposed || e.status === 401) return;
      toast('开启失败：' + errMsg(e));
      btn.disabled = false;
      btn.textContent = label;
    }
  }

  async function loadVnc() {
    try {
      const info = await vncInfo(machine, owner);
      if (!disposed) renderVnc(info);
    } catch (e) {
      if (disposed || e.status === 401) return;
      clear(vncHost);
      vncHost.appendChild(h('div', { class: 'empty' }, '检测失败：' + errMsg(e)));
    }
  }

  const refreshBtn = h('button', { class: 'btn btn-small btn-primary', type: 'button' }, '刷新');
  const head = h('div', { class: 'admin-head ctl-head' },
    h('p', { class: 'muted' }, '远程桌面（RustDesk 深链）'),
    refreshBtn);
  const host = h('div', { class: 'ctl-cards' });
  body.appendChild(head);
  body.appendChild(host);
  host.appendChild(h('div', { class: 'empty' }, '加载中…'));

  // relayNote: the always-shown reminder that both ends need the same relay.
  function relayNote() {
    return h('div', { class: 'warn-box', role: 'note' },
      h('strong', null, '需配置同一自建中继'),
      h('span', null, 'cc-fleet 不内置远程桌面，只负责发现设备 id 与生成深链。点击深链会在你（控制端）本地的 RustDesk 客户端发起直连。'),
      h('span', null, '被控端与控制端的 RustDesk 必须都指向同一台自建中继（hbbs/hbbr）并填入相同的 Key，否则无法连通。部署与两端配置见项目文档 docs/RUSTDESK.md。'));
  }

  function render(info) {
    clear(host);
    info = info || {};

    if (!info.installed) {
      host.appendChild(card('未检测到 RustDesk',
        h('p', { class: 'muted' }, info.note || '本机未检测到 RustDesk。'),
        h('p', { class: 'field-hint' }, '可在被控端安装 RustDesk 并指向自建中继后再试，安装与配置见项目文档 docs/RUSTDESK.md。')));
      host.appendChild(card('关于远程桌面', relayNote()));
      return;
    }

    if (!info.id) {
      host.appendChild(card('已安装，但无法读取设备 id',
        h('p', { class: 'muted' }, info.note || '已安装 RustDesk，但无法自动读取设备 id，请在本机 RustDesk 界面查看。'),
        info.version ? h('div', { class: 'kv-list' },
          h('div', { class: 'kv' }, h('span', { class: 'kv-k' }, '版本'), h('span', { class: 'kv-v' }, info.version))) : null));
      host.appendChild(card('关于远程桌面', relayNote()));
      return;
    }

    // Installed with a known device id: show id, deep link, relay note.
    const deepLink = 'rustdesk://' + encodeURIComponent(info.id);
    const openBtn = h('a', { class: 'btn btn-primary', href: deepLink, rel: 'noopener noreferrer' }, '打开远程桌面');
    const idCard = card('设备 id',
      copyField('RustDesk 设备 id', info.id, 1),
      info.version ? h('p', { class: 'field-hint' }, 'RustDesk 版本：' + info.version) : null,
      h('div', { class: 'card-actions' }, openBtn),
      h('p', { class: 'field-hint' }, '“打开远程桌面”会尝试用本机已安装的 RustDesk 直连该设备；若浏览器未弹出，请手动打开 RustDesk 并输入上面的 id。'));
    host.appendChild(idCard);
    host.appendChild(card('连接须知', relayNote()));
  }

  async function load() {
    if (disposed) return;
    refreshBtn.disabled = true;
    try {
      const info = await rustDeskInfo(machine, owner);
      if (disposed) return;
      render(info);
    } catch (e) {
      if (disposed || e.status === 401) return;
      clear(host);
      host.appendChild(h('div', { class: 'empty' }, '获取失败：' + errMsg(e)));
      toast(errMsg(e), 'error');
    } finally {
      refreshBtn.disabled = false;
    }
  }

  refreshBtn.addEventListener('click', () => { load(); loadVnc(); });
  load();
  loadVnc();

  return () => { disposed = true; };
}
