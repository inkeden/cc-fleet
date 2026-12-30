# Third-party notices

cc-fleet itself is MIT licensed (see [LICENSE](LICENSE)). The repository also
contains these third-party files, which keep their own licenses:

| Component | Location | License |
|---|---|---|
| [noVNC](https://github.com/novnc/noVNC) | `web/static/vendor/novnc/` | MPL-2.0 for the core library, see [LICENSE.txt](web/static/vendor/novnc/LICENSE.txt) |
| [pako](https://github.com/nodeca/pako) | `web/static/vendor/novnc/vendor/pako/` | MIT, see [LICENSE](web/static/vendor/novnc/vendor/pako/LICENSE) |
| [xterm.js](https://github.com/xtermjs/xterm.js) and its fit addon | `web/static/vendor/xterm.js`, `xterm.css`, `addon-fit.js` | MIT, full text at the top of [xterm.css](web/static/vendor/xterm.css) |

Go dependencies are listed in [go.mod](go.mod) and downloaded at build time;
each is covered by its own license.
