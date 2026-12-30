// Shared xterm.js theme + terminal factory used by the live session page,
// the admin recording player and the live spectate page.

export const THEMES = {
  dark: {
    background: '#0b0e11', foreground: '#d8dee4', cursor: '#d8dee4', cursorAccent: '#0b0e11',
    selectionBackground: '#3b4b61',
    black: '#1c2128', red: '#f47067', green: '#57ab5a', yellow: '#c69026', blue: '#539bf5',
    magenta: '#b083f0', cyan: '#39c5cf', white: '#adbac7',
    brightBlack: '#636e7b', brightRed: '#ff938a', brightGreen: '#6bc46d', brightYellow: '#daaa3f',
    brightBlue: '#6cb6ff', brightMagenta: '#dcbdfb', brightCyan: '#56d4dd', brightWhite: '#f0f6fc',
  },
  light: {
    background: '#ffffff', foreground: '#1f2328', cursor: '#1f2328', cursorAccent: '#ffffff',
    selectionBackground: '#b6d4fb',
    black: '#24292f', red: '#cf222e', green: '#116329', yellow: '#7d4e00', blue: '#0969da',
    magenta: '#8250df', cyan: '#1b7c83', white: '#6e7781',
    brightBlack: '#57606a', brightRed: '#a40e26', brightGreen: '#1a7f37', brightYellow: '#633c01',
    brightBlue: '#218bff', brightMagenta: '#a475f9', brightCyan: '#3192aa', brightWhite: '#8c959f',
  },
};

const FONT_FAMILY = 'ui-monospace, "SF Mono", SFMono-Regular, Menlo, Consolas, "DejaVu Sans Mono", "Noto Sans Mono CJK SC", monospace';

export function termAvailable() {
  return typeof window.Terminal === 'function' && !!window.FitAddon;
}

export function themeFor(mq) {
  return (mq && mq.matches) ? THEMES.dark : THEMES.light;
}

// makeTerm creates a read-only-capable terminal attached to host, loads the fit
// addon and wires theme changes. Returns {term, fit, dispose}.
export function makeTerm(host, { fontSize = 14, readonly = true, scrollback = 5000 } = {}) {
  const mqDark = window.matchMedia('(prefers-color-scheme: dark)');
  const term = new window.Terminal({
    fontSize,
    fontFamily: FONT_FAMILY,
    cursorBlink: false,
    disableStdin: readonly,
    scrollback,
    allowTransparency: false,
    theme: themeFor(mqDark),
  });
  const fit = new window.FitAddon.FitAddon();
  term.loadAddon(fit);
  term.open(host);
  const onTheme = () => { term.options.theme = themeFor(mqDark); };
  mqDark.addEventListener('change', onTheme);
  const dispose = () => {
    mqDark.removeEventListener('change', onTheme);
    try { term.dispose(); } catch { /* ignore */ }
  };
  return { term, fit, dispose };
}
