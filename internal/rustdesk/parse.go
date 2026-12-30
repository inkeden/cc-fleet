package rustdesk

// Pure parsing helpers for RustDesk device-id discovery. Kept free of I/O so
// they can be unit-tested with sample inputs on any platform.

import "strings"

// parseRustDeskID extracts the device id from the text of a RustDesk2.toml
// config file. The file has a top-level `id = '123456789'` line (value quoted
// with single or double quotes). It returns "" when no such key is present.
// Only the exact key "id" matches, never "enc_id", "relay-server", etc.
func parseRustDeskID(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			continue
		}
		if strings.TrimSpace(line[:eq]) != "id" {
			continue
		}
		val := strings.TrimSpace(line[eq+1:])
		// Strip a surrounding matching quote pair, then any stray quotes.
		val = strings.Trim(val, "'\"")
		return strings.TrimSpace(val)
	}
	return ""
}

// extractID pulls a RustDesk id (a run of decimal digits) out of command
// output such as `rustdesk --get-id`, which may carry log lines around the id.
// It returns the first line that is entirely digits, or "".
func extractID(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && isDigits(line) {
			return line
		}
	}
	return ""
}

// isDigits reports whether s is non-empty and made up only of ASCII digits.
func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// firstLine returns the first non-empty trimmed line of s, or "".
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}
