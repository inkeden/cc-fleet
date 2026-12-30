// "New session" dialog.
import { call } from './api.js';
import { currentUser } from './user.js';
import { NAME_HINT, NAME_RE, errMsg, h, load, modal, sanitizeName, save, sessionHash, toast } from './util.js';

const TEMPLATES = [
  { label: 'Claude', command: 'claude', prefix: 'claude' },
  { label: 'Codex', command: 'codex', prefix: 'codex' },
  { label: 'Shell', command: '', prefix: 'shell' },
];

export function openCreateDialog(mv) {
  const kinds = (mv.machine && mv.machine.kinds && mv.machine.kinds.length) ? mv.machine.kinds : ['tmux'];
  const existing = new Set((mv.sessions || []).map((s) => s.name));
  let kind = kinds.includes(load('create.kind', 'tmux')) ? load('create.kind', 'tmux') : kinds[0];
  const cwdKey = 'create.cwd.' + currentUser(); // a path may tell one user about another
  let nameTouched = false;

  const kindBtns = kinds.map((k) => {
    const b = h('button', { class: 'seg-btn', type: 'button', 'aria-pressed': String(k === kind) }, k);
    b.addEventListener('click', () => {
      kind = k;
      kindBtns.forEach((x) => x.setAttribute('aria-pressed', String(x === b)));
    });
    return b;
  });

  const name = h('input', { class: 'input', type: 'text', autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', autocomplete: 'off', required: true });
  const nameErr = h('div', { class: 'field-err' });
  const cwd = h('input', { class: 'input mono', type: 'text', value: load(cwdKey, '~'), autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', autocomplete: 'off' });
  const cmd = h('input', { class: 'input mono', type: 'text', placeholder: '留空 = 只开一个 shell', autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false', autocomplete: 'off', enterkeyhint: 'go' });
  const formErr = h('div', { class: 'field-err' });

  const tplBtns = TEMPLATES.map((t) => {
    const b = h('button', { class: 'tpl-btn tpl-' + t.prefix, type: 'button' }, t.label);
    b.addEventListener('click', () => {
      cmd.value = t.command;
      updateDefaultName();
      markTpl();
    });
    return b;
  });
  function markTpl() {
    tplBtns.forEach((b, i) => b.setAttribute('aria-pressed', String(TEMPLATES[i].command === cmd.value.trim())));
  }

  function prefixFor(command) {
    const word = (command.trim().split(/\s+/)[0] || '').split('/').pop();
    // e.g. "python3.12 app.py" -> "python3-12" (NAME_RE allows no ".").
    return word ? sanitizeName(word, 40) : 'shell';
  }
  function updateDefaultName() {
    if (nameTouched) return;
    const p = prefixFor(cmd.value);
    let n = 1;
    while (existing.has(`${p}-${n}`)) n++;
    name.value = `${p}-${n}`;
    validate();
  }
  function validate() {
    const v = name.value.trim();
    let msg = '';
    if (!v) msg = '请输入会话名';
    else if (!NAME_RE.test(v)) msg = NAME_HINT;
    else if (existing.has(v)) msg = '该机器上已有同名会话';
    nameErr.textContent = msg;
    return !msg;
  }
  name.addEventListener('input', () => { nameTouched = true; validate(); });
  cmd.addEventListener('input', () => { updateDefaultName(); markTpl(); });

  const submit = h('button', { class: 'btn btn-primary', type: 'submit' }, '创建并打开');
  const form = h('form', { class: 'form' },
    h('div', { class: 'field' }, h('span', { class: 'field-label' }, '快捷模板'), h('div', { class: 'tpl-row' }, tplBtns)),
    h('div', { class: 'field' }, h('span', { class: 'field-label' }, '类型'), h('div', { class: 'seg' }, kindBtns)),
    h('label', { class: 'field' }, h('span', { class: 'field-label' }, '会话名'), name, nameErr),
    h('label', { class: 'field' }, h('span', { class: 'field-label' }, '工作目录'), cwd),
    h('label', { class: 'field' }, h('span', { class: 'field-label' }, '启动命令'), cmd,
      h('span', { class: 'field-hint' }, '会先启动登录 shell，再输入该命令并回车；命令结束后会话仍保留。')),
    formErr);

  const m = modal({
    title: `在 ${mv.name} 上新建会话`,
    body: form,
    actions: [h('button', { class: 'btn', type: 'button', onclick: () => m.close() }, '取消'), submit],
  });

  let busy = false;
  async function doSubmit(e) {
    e.preventDefault();
    if (busy || !validate()) return;
    busy = true;
    submit.disabled = true;
    submit.textContent = '创建中…';
    formErr.textContent = '';
    const params = { kind, name: name.value.trim(), cwd: cwd.value.trim(), command: cmd.value.trim() };
    try {
      const s = await call(mv.name, 'session.create', params, mv.owner);
      save('create.kind', kind);
      save(cwdKey, params.cwd || '~');
      m.close();
      toast(`已创建会话 ${s && s.name ? s.name : params.name}`, 'ok');
      const id = (s && s.id) || `${kind}:${params.name}`;
      location.hash = sessionHash(mv.name, id) + (mv.owner ? `?owner=${encodeURIComponent(mv.owner)}` : '');
    } catch (ex) {
      formErr.textContent = errMsg(ex);
      toast(errMsg(ex), 'error');
    } finally {
      busy = false;
      submit.disabled = false;
      submit.textContent = '创建并打开';
    }
  }
  form.addEventListener('submit', doSubmit);
  submit.addEventListener('click', doSubmit);

  updateDefaultName();
  markTpl();
  setTimeout(() => name.focus(), 50);
}
