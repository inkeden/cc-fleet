// AI session status badge: Chinese label + colour, shared by the overview and
// the terminal page. Mirrors the proto Status* constants (running /
// waiting_input / waiting_approval / ended; "" = unknown / not an AI session).
import { h } from './util.js';

export const STATUS_META = {
  waiting_approval: { label: '待批准', cls: 'approval', rank: 0 },
  running: { label: '运行中', cls: 'running', rank: 1 },
  waiting_input: { label: '待输入', cls: 'input', rank: 2 },
  ended: { label: '已结束', cls: 'ended', rank: 4 },
};

export function statusLabel(status) {
  const m = STATUS_META[status];
  return m ? m.label : '';
}

// statusRank orders sessions for the overview: waiting_approval first, then
// running, then waiting_input, then everything without a status, ended last.
export function statusRank(status) {
  const m = STATUS_META[status];
  return m ? m.rank : 3;
}

// statusBadge builds a status pill, or null when the session has no AI status.
// waiting_approval is the most prominent; running shows a small spinner.
export function statusBadge(status) {
  const m = STATUS_META[status];
  if (!m) return null;
  const kids = m.cls === 'running'
    ? [h('span', { class: 'st-spin', 'aria-hidden': 'true' }), m.label]
    : [m.label];
  return h('span', { class: 'st-badge st-' + m.cls, title: m.label }, kids);
}
