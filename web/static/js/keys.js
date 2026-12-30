// Key bar definitions and terminal byte-sequence helpers.

// Quick keys shown under the terminal. `seq` is sent as-is, `ch` is a printable
// character (affected by the sticky Ctrl modifier), `arrow` respects the
// terminal's application-cursor mode, `ctrl` is the sticky modifier itself.
export const QUICK_KEYS = [
  { label: 'Esc', seq: '\x1b' },
  { label: 'Tab', seq: '\t' },
  { label: 'Ctrl', ctrl: true },
  { label: 'Ctrl-C', seq: '\x03', cls: 'warn' },
  { label: '↑', arrow: 'A', title: '上' },
  { label: '↓', arrow: 'B', title: '下' },
  { label: '←', arrow: 'D', title: '左' },
  { label: '→', arrow: 'C', title: '右' },
  { label: 'Enter', seq: '\r', cls: 'accent' },
  { label: 'y', ch: 'y' },
  { label: 'n', ch: 'n' },
  { label: '1', ch: '1' },
  { label: '2', ch: '2' },
  { label: '3', ch: '3' },
  { label: 'Ctrl-D', seq: '\x04' },
  { label: 'Ctrl-L', seq: '\x0c' },
  { label: '/', ch: '/' },
];

export function arrowSeq(letter, appMode) {
  return (appMode ? '\x1bO' : '\x1b[') + letter;
}

// ctrlChar maps a single character to its control code, or '' if none.
export function ctrlChar(ch) {
  if (ch.length !== 1) return '';
  const c = ch.charCodeAt(0);
  if ((c >= 0x61 && c <= 0x7a) || (c >= 0x40 && c <= 0x5f)) return String.fromCharCode(c & 0x1f);
  if (ch === ' ') return '\x00';
  if (ch === '/') return '\x1f';
  if (ch === '?') return '\x7f';
  return '';
}

// Escape sequences understood by session.send (proto.KeyNames) for snapshot
// mode, keyed by everything after the leading ESC. Anything else that parses as
// a complete CSI / SS3 sequence (Delete, Shift+Tab, F-keys, modified arrows...)
// is dropped as a whole: never split into Escape + text, since Escape would
// interrupt a running Claude Code turn.
const ESC_KEYS = {
  '[A': 'Up', '[B': 'Down', '[C': 'Right', '[D': 'Left',
  'OA': 'Up', 'OB': 'Down', 'OC': 'Right', 'OD': 'Left',
  '[H': 'Home', 'OH': 'Home', '[1~': 'Home', '[7~': 'Home',
  '[F': 'End', 'OF': 'End', '[4~': 'End', '[8~': 'End',
  '[5~': 'PageUp', '[6~': 'PageDown',
  'OM': 'Enter',
};
// Bracketed-paste markers: stripped silently (the pasted text itself is kept).
const PASTE_MARKS = new Set(['[200~', '[201~']);

// CSI: ESC [ parameter bytes (0x30-0x3f), intermediate bytes (0x20-0x2f), final byte (0x40-0x7e).
const CSI_RE = /\x1b\[[\x30-\x3f]*[\x20-\x2f]*[\x40-\x7e]/y;
// SS3: ESC O followed by exactly one printable character.
const SS3_RE = /\x1bO[\x20-\x7e]/y;

// Single-byte control keys.
const CTRL_KEYS = {
  '\r': 'Enter', '\n': 'Enter', '\t': 'Tab', '\x7f': 'BSpace', '\b': 'BSpace',
  '\x03': 'C-c', '\x04': 'C-d', '\x1a': 'C-z', '\x0c': 'C-l', '\x12': 'C-r',
  '\x01': 'C-a', '\x05': 'C-e', '\x15': 'C-u',
};

// toSendOps converts raw terminal input into a list of session.send params
// ({text} or {keys}), preserving order. Unsupported keys (control bytes, escape
// sequences without a KeyNames equivalent, Alt+key) are reported in `dropped`.
export function toSendOps(str) {
  const ops = [];
  let dropped = 0;
  let i = 0;
  const pushText = (t) => {
    const last = ops[ops.length - 1];
    if (last && last.text != null) last.text += t; else ops.push({ text: t });
  };
  const pushKey = (k) => {
    const last = ops[ops.length - 1];
    if (last && last.keys) last.keys.push(k); else ops.push({ keys: [k] });
  };
  const matchAt = (re) => {
    re.lastIndex = i;
    const m = re.exec(str);
    return m ? m[0] : null;
  };
  while (i < str.length) {
    const ch = str[i];
    if (ch === '\x1b') {
      const seq = matchAt(CSI_RE) || matchAt(SS3_RE);
      if (seq) {
        const body = seq.slice(1);
        if (ESC_KEYS[body]) pushKey(ESC_KEYS[body]);
        else if (!PASTE_MARKS.has(body)) dropped++;
        i += seq.length;
        // Legacy X10 mouse report: ESC [ M followed by three raw bytes.
        if (body === '[M') i += 3;
        continue;
      }
      const next = str[i + 1];
      if (next === '\x1b') {
        // ESC ESC [ ... is Alt+<key> in some terminals: drop it whole.
        // Otherwise this ESC is a plain Escape press followed by another key.
        i += 1;
        const alt = matchAt(CSI_RE) || matchAt(SS3_RE);
        if (alt) { dropped++; i += alt.length; } else pushKey('Escape');
      } else if (next === undefined) {
        // A lone ESC.
        pushKey('Escape');
        i += 1;
      } else {
        // Alt+key (ESC + character), or an incomplete CSI / SS3 sequence.
        dropped++;
        i += (next === '[' || next === 'O') ? 2 : 1 + (str.codePointAt(i + 1) > 0xffff ? 2 : 1);
      }
      continue;
    }
    if (CTRL_KEYS[ch]) {
      pushKey(CTRL_KEYS[ch]);
    } else if (ch.charCodeAt(0) < 0x20) {
      dropped++;
    } else {
      pushText(ch);
    }
    i++;
  }
  return { ops, dropped };
}
