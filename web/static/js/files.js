// File browser tool (file.list/read/write/mkdir/delete/move): breadcrumb
// navigation, text preview + inline editing, upload/download, rename/move,
// mkdir and delete. file.read/write carry bytes as base64 (JSON []byte);
// text is decoded/encoded as UTF-8.
import { fileDelete, fileList, fileMkdir, fileMove, fileRead, fileWrite } from './api.js';
import { controlHash } from './control.js';
import {
  b64ToBytes, bytesToB64, clear, confirmDialog, decodeText, encodeTextToB64, errMsg,
  fmtBytes, h, modal, promptDialog, toast,
} from './util.js';

const EDIT_CAP = 1 << 20; // 1 MiB: larger text files are preview-only
const DOWNLOAD_CAP = 32 << 20; // 32 MiB download ceiling
const UPLOAD_WARN = 8 << 20; // warn above 8 MiB (single whole-file write)
const READ_STEP = 512 << 10; // bytes per file.read slice when looping

function joinPath(dir, name) {
  if (!dir) return name;
  return dir.endsWith('/') ? dir + name : dir + '/' + name;
}

export function mountFiles(body, { machine, owner, query }) {
  let disposed = false;
  let curPath = query.get('path') || '';
  let entries = [];

  const crumbs = h('div', { class: 'crumbs' });
  const mkdirBtn = h('button', { class: 'btn btn-small', type: 'button' }, '＋ 文件夹');
  const uploadInput = h('input', { type: 'file', hidden: true });
  const uploadBtn = h('button', { class: 'btn btn-small', type: 'button' }, '上传');
  const refreshBtn = h('button', { class: 'btn btn-small btn-primary', type: 'button' }, '刷新');
  const head = h('div', { class: 'admin-head ctl-head files-head' },
    crumbs,
    h('div', { class: 'files-tools' }, mkdirBtn, uploadBtn, refreshBtn, uploadInput));
  const listHost = h('div', { class: 'file-list' });
  body.appendChild(head);
  body.appendChild(listHost);
  listHost.appendChild(h('div', { class: 'empty' }, '加载中…'));

  function updateHash() {
    history.replaceState(null, '', controlHash(machine, 'files', { owner, path: curPath }));
  }

  function renderCrumbs() {
    clear(crumbs);
    const abs = curPath || '/';
    const parts = abs.split('/').filter(Boolean);
    const seg = (label, path) => {
      const a = h('button', { class: 'crumb', type: 'button' }, label);
      a.addEventListener('click', () => navigate(path));
      return a;
    };
    crumbs.appendChild(seg('/', '/'));
    let acc = '';
    parts.forEach((p, i) => {
      acc += '/' + p;
      crumbs.appendChild(h('span', { class: 'crumb-sep' }, '/'));
      if (i === parts.length - 1) crumbs.appendChild(h('span', { class: 'crumb cur' }, p));
      else crumbs.appendChild(seg(p, acc));
    });
  }

  function entryRow(e) {
    const icon = e.dir ? '📁' : e.symlink ? '🔗' : '📄';
    const name = h('button', { class: 'file-name', type: 'button' },
      h('span', { class: 'file-icon', 'aria-hidden': 'true' }, icon),
      h('span', { class: 'file-label mono' }, e.name),
      e.symlink ? h('span', { class: 'muted file-link' }, '→ ' + e.symlink) : null);
    name.addEventListener('click', () => {
      if (e.dir) navigate(joinPath(curPath, e.name));
      else openFile(e);
    });
    const menu = h('button', { class: 'icon-btn file-menu', type: 'button', 'aria-label': '操作' }, '⋯');
    menu.addEventListener('click', () => openEntryMenu(e));
    return h('div', { class: 'file-row' },
      name,
      h('span', { class: 'file-size muted' }, e.dir ? '' : fmtBytes(e.size)),
      menu);
  }

  function render() {
    renderCrumbs();
    clear(listHost);
    const parent = curPath && curPath !== '/' ? parentOf(curPath) : null;
    if (parent != null) {
      const up = h('div', { class: 'file-row' },
        h('button', { class: 'file-name', type: 'button', onclick: () => navigate(parent) },
          h('span', { class: 'file-icon', 'aria-hidden': 'true' }, '↩'),
          h('span', { class: 'file-label mono' }, '..')),
        h('span', null, ''), h('span', null, ''));
      listHost.appendChild(up);
    }
    if (!entries.length) {
      listHost.appendChild(h('div', { class: 'empty small' }, '（空目录）'));
      return;
    }
    const sorted = entries.slice().sort((a, b) =>
      (b.dir ? 1 : 0) - (a.dir ? 1 : 0) || a.name.localeCompare(b.name));
    for (const e of sorted) listHost.appendChild(entryRow(e));
  }

  function parentOf(p) {
    const i = p.replace(/\/+$/, '').lastIndexOf('/');
    return i <= 0 ? '/' : p.slice(0, i);
  }

  async function navigate(path) {
    curPath = path;
    updateHash();
    await load();
  }

  async function load() {
    if (disposed) return;
    refreshBtn.disabled = true;
    clear(listHost);
    listHost.appendChild(h('div', { class: 'empty' }, '加载中…'));
    try {
      const r = await fileList(machine, curPath, owner);
      if (disposed) return;
      curPath = (r && r.path) || curPath || '/';
      entries = (r && r.entries) || [];
      updateHash();
      render();
    } catch (e) {
      if (disposed || e.status === 401) return;
      clear(listHost);
      renderCrumbs();
      listHost.appendChild(h('div', { class: 'empty' }, '打开目录失败：' + errMsg(e)));
    } finally {
      refreshBtn.disabled = false;
    }
  }

  // ---- read whole file (loops file.read slices up to a cap) ----
  async function readFull(path, cap) {
    const chunks = [];
    let offset = 0;
    let total = 0;
    let meta = null;
    for (;;) {
      const r = await fileRead(machine, path, offset, READ_STEP, owner);
      meta = r;
      const bytes = r.data ? b64ToBytes(r.data) : new Uint8Array(0);
      chunks.push(bytes);
      total += bytes.length;
      offset = (r.offset || 0) + bytes.length;
      if (r.eof || bytes.length === 0 || total >= cap) break;
    }
    const out = new Uint8Array(total);
    let at = 0;
    for (const c of chunks) { out.set(c, at); at += c.length; }
    return { bytes: out, meta };
  }

  // ---- open a file: text -> editor, binary/large -> download prompt ----
  async function openFile(e) {
    const path = joinPath(curPath, e.name);
    let first;
    try {
      first = await fileRead(machine, path, 0, READ_STEP, owner);
    } catch (err) {
      if (err.status !== 401) toast('读取失败：' + errMsg(err), 'error');
      return;
    }
    const size = first.size || 0;
    if (first.binary) { openBinary(path, e.name, size); return; }
    if (size > EDIT_CAP) { openLargeText(path, e.name, first, size); return; }
    // Small text file: read the rest (if any) then show the editor.
    let bytes = first.data ? b64ToBytes(first.data) : new Uint8Array(0);
    if (!first.eof) {
      try {
        const full = await readFull(path, EDIT_CAP + READ_STEP);
        bytes = full.bytes;
      } catch (err) {
        if (err.status !== 401) toast('读取失败：' + errMsg(err), 'error');
        return;
      }
    }
    openEditor(path, e.name, decodeText(bytes));
  }

  function openBinary(path, name, size) {
    const dl = h('button', { class: 'btn btn-primary', type: 'button' }, '下载');
    const m = modal({
      title: name,
      body: h('div', { class: 'form' },
        h('p', null, '这是二进制文件，无法以文本预览。'),
        h('p', { class: 'muted' }, '大小：' + fmtBytes(size))),
      actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '关闭'), dl],
    });
    dl.addEventListener('click', () => { m.close(); download(path, name, size); });
  }

  function openLargeText(path, name, first, size) {
    const preview = decodeText(first.data ? b64ToBytes(first.data) : new Uint8Array(0));
    const dl = h('button', { class: 'btn btn-primary', type: 'button' }, '下载');
    const m = modal({
      title: name,
      wide: true,
      body: h('div', { class: 'form' },
        h('p', { class: 'muted' }, `文件较大（${fmtBytes(size)}），只显示开头部分，不支持在线编辑。`),
        h('pre', { class: 'snap-pre' }, preview)),
      actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '关闭'), dl],
    });
    dl.addEventListener('click', () => { m.close(); download(path, name, size); });
  }

  function openEditor(path, name, text) {
    const ta = h('textarea', {
      class: 'input file-editor mono', spellcheck: 'false',
      autocapitalize: 'off', autocorrect: 'off',
    });
    ta.value = text;
    const backup = h('input', { type: 'checkbox' });
    backup.checked = true;
    const save = h('button', { class: 'btn btn-primary', type: 'button' }, '保存');
    const m = modal({
      title: name,
      wide: true,
      body: h('div', { class: 'form' },
        h('div', { class: 'muted file-edit-path mono' }, path),
        ta,
        h('label', { class: 'noenter' }, backup, h('span', null, '保存前备份原文件为 .bak'))),
      actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '取消'), save],
    });
    save.addEventListener('click', async () => {
      const ok = await confirmDialog('保存文件',
        `确定把修改写入「${path}」吗？${backup.checked ? '\n原文件会先备份为 .bak。' : ''}`,
        { okText: '保存' });
      if (!ok || disposed) return;
      save.disabled = true;
      try {
        const r = await fileWrite(machine, path, encodeTextToB64(ta.value), { backup: backup.checked }, owner);
        m.close();
        toast(r && r.backup ? `已保存（备份：${r.backup}）` : '已保存', 'ok');
        load();
      } catch (err) {
        save.disabled = false;
        if (err.status !== 401) toast('保存失败：' + errMsg(err), 'error');
      }
    });
  }

  async function download(path, name, size) {
    if (size > DOWNLOAD_CAP) {
      toast(`文件过大（${fmtBytes(size)}），超过 ${fmtBytes(DOWNLOAD_CAP)} 下载上限`, 'warn', 5000);
      return;
    }
    toast('下载中…', 'info', 1500);
    try {
      const { bytes } = await readFull(path, DOWNLOAD_CAP + READ_STEP);
      const blob = new Blob([bytes], { type: 'application/octet-stream' });
      const url = URL.createObjectURL(blob);
      const a = h('a', { href: url, download: name });
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (err) {
      if (err.status !== 401) toast('下载失败：' + errMsg(err), 'error');
    }
  }

  function openEntryMenu(e) {
    const path = joinPath(curPath, e.name);
    const item = (label, fn, cls) => h('button', { class: 'menu-item' + (cls ? ' ' + cls : ''), type: 'button', onclick: () => { m.close(); fn(); } }, label);
    const items = [];
    if (!e.dir) {
      items.push(item('下载', () => download(path, e.name, e.size)));
      items.push(item('实时日志 tail', () => { location.hash = controlHash(machine, 'tail', { owner, path }); }));
    }
    items.push(item('重命名 / 移动', () => renameMove(e, path)));
    items.push(item('删除', () => doDelete(e, path), 'danger'));
    const m = modal({ title: e.name, body: h('div', { class: 'menu-sheet' }, items) });
  }

  async function renameMove(e, path) {
    const to = await promptDialog('重命名 / 移动', {
      label: '目标路径（绝对路径）', value: path, okText: '确定',
      validate: (v) => (!v ? '请输入路径' : v === path ? '路径没有变化' : v[0] !== '/' ? '请使用绝对路径（以 / 开头）' : ''),
    });
    if (to == null || disposed) return;
    try {
      await fileMove(machine, path, to, owner);
      toast('已移动', 'ok');
      load();
    } catch (err) {
      if (err.status !== 401) toast('移动失败：' + errMsg(err), 'error');
    }
  }

  async function doDelete(e, path) {
    let recursive = false;
    if (e.dir) {
      const rec = h('input', { type: 'checkbox' });
      const ok2 = h('button', { class: 'btn btn-danger', type: 'button' }, '删除');
      const m = modal({
        title: '删除目录',
        body: h('div', { class: 'form' },
          h('p', { class: 'confirm-msg' }, `确定删除目录「${path}」吗？此操作无法撤销。`),
          h('label', { class: 'noenter' }, rec, h('span', null, '递归删除（连同里面的内容）'))),
        actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '取消'), ok2],
      });
      ok2.addEventListener('click', async () => {
        recursive = rec.checked;
        ok2.disabled = true;
        try {
          await fileDelete(machine, path, recursive, owner);
          m.close();
          toast('已删除', 'ok');
          load();
        } catch (err) {
          ok2.disabled = false;
          if (err.status !== 401) toast('删除失败：' + errMsg(err), 'error');
        }
      });
      return;
    }
    const ok = await confirmDialog('删除文件', `确定删除文件「${path}」吗？此操作无法撤销。`, { okText: '删除', danger: true });
    if (!ok || disposed) return;
    try {
      await fileDelete(machine, path, false, owner);
      toast('已删除', 'ok');
      load();
    } catch (err) {
      if (err.status !== 401) toast('删除失败：' + errMsg(err), 'error');
    }
  }

  async function doMkdir() {
    const name = await promptDialog('新建文件夹', {
      label: '文件夹名字', placeholder: 'new-folder', okText: '创建',
      validate: (v) => (!v ? '请输入名字' : /[/]/.test(v) ? '名字不能包含 /' : ''),
    });
    if (name == null || disposed) return;
    try {
      await fileMkdir(machine, joinPath(curPath, name), owner);
      toast('已创建', 'ok');
      load();
    } catch (err) {
      if (err.status !== 401) toast('创建失败：' + errMsg(err), 'error');
    }
  }

  async function doUpload(file) {
    if (!file) return;
    if (file.size > UPLOAD_WARN) {
      const ok = await confirmDialog('上传较大文件',
        `文件「${file.name}」有 ${fmtBytes(file.size)}，将一次性整体写入，可能较慢或占用较多内存。继续？`,
        { okText: '继续上传' });
      if (!ok) return;
    }
    const dest = joinPath(curPath, file.name);
    if (entries.some((e) => e.name === file.name)) {
      const ok = await confirmDialog('覆盖文件', `目标目录已有「${file.name}」，上传会覆盖它。继续？`, { okText: '覆盖', danger: true });
      if (!ok) return;
    }
    toast('上传中…', 'info', 1500);
    try {
      const buf = new Uint8Array(await file.arrayBuffer());
      await fileWrite(machine, dest, bytesToB64(buf), { backup: false }, owner);
      toast('已上传', 'ok');
      load();
    } catch (err) {
      if (err.status !== 401) toast('上传失败：' + errMsg(err), 'error');
    }
  }

  mkdirBtn.addEventListener('click', doMkdir);
  uploadBtn.addEventListener('click', () => uploadInput.click());
  uploadInput.addEventListener('change', () => {
    const f = uploadInput.files && uploadInput.files[0];
    uploadInput.value = '';
    doUpload(f);
  });
  refreshBtn.addEventListener('click', load);

  load();

  return () => { disposed = true; };
}
