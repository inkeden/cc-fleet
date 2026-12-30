package sys

// Pure parsing helpers for the sys package. These functions take raw strings
// (from /proc or external commands) and return structured values; keeping them
// free of I/O makes them easy to unit-test with fixed sample inputs.

import (
	"strconv"
	"strings"
)

// memStats holds the few /proc/meminfo numbers we report, all in bytes.
type memStats struct {
	Total     uint64
	Available uint64
	SwapTotal uint64
	SwapFree  uint64
}

// parseMeminfo reads /proc/meminfo content. Values there are in kB; we convert
// to bytes. Missing keys stay zero.
func parseMeminfo(s string) memStats {
	var m memStats
	for _, line := range strings.Split(s, "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		v, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		// Assume kB unit (the only one /proc/meminfo uses) -> bytes.
		v *= 1024
		switch key {
		case "MemTotal":
			m.Total = v
		case "MemAvailable":
			m.Available = v
		case "SwapTotal":
			m.SwapTotal = v
		case "SwapFree":
			m.SwapFree = v
		}
	}
	return m
}

// parseLoadavg reads /proc/loadavg and returns the 1/5/15-minute averages.
func parseLoadavg(s string) [3]float64 {
	var out [3]float64
	fields := strings.Fields(s)
	for i := 0; i < 3 && i < len(fields); i++ {
		f, err := strconv.ParseFloat(fields[i], 64)
		if err == nil {
			out[i] = f
		}
	}
	return out
}

// parseUptime reads /proc/uptime and returns whole seconds of uptime.
func parseUptime(s string) int64 {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0
	}
	f, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}
	return int64(f)
}

// parseCPUStat reads the aggregate "cpu " line of /proc/stat and returns the
// idle and total jiffy counters. idle includes iowait. ok is false if the line
// is absent or malformed.
func parseCPUStat(s string) (idle, total uint64, ok bool) {
	for _, line := range strings.Split(s, "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:] // drop the "cpu" label
		for i, f := range fields {
			v, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				return 0, 0, false
			}
			total += v
			// fields: user nice system idle iowait irq softirq steal ...
			if i == 3 || i == 4 { // idle + iowait
				idle += v
			}
		}
		return idle, total, total > 0
	}
	return 0, 0, false
}

// parseBtime reads the "btime" line of /proc/stat (boot time, unix seconds).
func parseBtime(s string) int64 {
	for _, line := range strings.Split(s, "\n") {
		if rest, ok := strings.CutPrefix(line, "btime "); ok {
			v, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
			if err == nil {
				return v
			}
		}
	}
	return 0
}

// mountEntry is one real filesystem mount from /proc/mounts.
type mountEntry struct {
	Dev   string
	Mount string
	FS    string
}

// pseudoFS are filesystem types that are not backed by a real device and are
// filtered out of the disk list.
var pseudoFS = map[string]bool{
	"proc": true, "sysfs": true, "cgroup": true, "cgroup2": true,
	"tmpfs": true, "devtmpfs": true, "devpts": true, "mqueue": true,
	"hugetlbfs": true, "debugfs": true, "tracefs": true, "securityfs": true,
	"pstore": true, "efivarfs": true, "bpf": true, "fusectl": true,
	"configfs": true, "autofs": true, "binfmt_misc": true, "ramfs": true,
	"nsfs": true, "selinuxfs": true, "rpc_pipefs": true, "fuse.gvfsd-fuse": true,
}

// parseMounts reads /proc/mounts and returns real filesystem mounts, dropping
// pseudo filesystems and de-duplicating by backing device (so bind mounts and
// the many overlay/tmpfs entries do not appear repeatedly).
func parseMounts(s string) []mountEntry {
	var out []mountEntry
	seenDev := map[string]bool{}
	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		dev, mount, fs := fields[0], fields[1], fields[2]
		if pseudoFS[fs] {
			continue
		}
		if seenDev[dev] {
			continue
		}
		seenDev[dev] = true
		// Octal escapes (e.g. "\040" for space) appear in mount points; decode.
		out = append(out, mountEntry{Dev: dev, Mount: unescapeMount(mount), FS: fs})
	}
	return out
}

// unescapeMount decodes the \nnn octal escapes the kernel writes in
// /proc/mounts for spaces, tabs, etc.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// pidStat holds the fields we extract from /proc/<pid>/stat.
type pidStat struct {
	Comm      string
	State     string
	PPID      int
	Utime     uint64 // clock ticks
	Stime     uint64 // clock ticks
	Starttime uint64 // clock ticks since boot
	RSSPages  int64  // resident pages
}

// parsePidStat parses the single line of /proc/<pid>/stat. The comm field is
// wrapped in parentheses and may itself contain spaces or ')', so we split on
// the last ')' and index the remaining space-separated fields.
func parsePidStat(s string) (pidStat, bool) {
	var ps pidStat
	open := strings.IndexByte(s, '(')
	close := strings.LastIndexByte(s, ')')
	if open < 0 || close < 0 || close < open {
		return ps, false
	}
	ps.Comm = s[open+1 : close]
	rest := strings.Fields(s[close+1:])
	// rest[0] is field 3 (state); field N -> rest[N-3].
	if len(rest) < 20 {
		return ps, false
	}
	ps.State = rest[0]
	ps.PPID = atoiDefault(rest[1])
	ps.Utime = atou64(rest[11])
	ps.Stime = atou64(rest[12])
	ps.Starttime = atou64(rest[19])
	if len(rest) >= 22 {
		ps.RSSPages = int64(atou64(rest[21]))
	}
	return ps, true
}

func atoiDefault(s string) int {
	v, _ := strconv.Atoi(s)
	return v
}

func atou64(s string) uint64 {
	v, _ := strconv.ParseUint(s, 10, 64)
	return v
}
