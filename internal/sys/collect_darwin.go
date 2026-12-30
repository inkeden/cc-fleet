//go:build darwin

package sys

// Best-effort macOS data collection for sys.info and proc.list. There is no
// /proc on darwin, so we read what we can via sysctl and ps and leave anything
// unavailable at its zero value without erroring.

import (
	"context"
	"strconv"
	"strings"
	"time"

	"ccfleet/internal/proto"
)

// fillSysInfo fills memory/uptime/kernel/load from sysctl; CPU% and disks are
// left best-effort (CPU% stays 0, disks come from df).
func fillSysInfo(ctx context.Context, info *proto.SysInfo) {
	if v := sysctl(ctx, "hw.memsize"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			info.MemTotal = n
		}
	}
	info.Kernel = sysctl(ctx, "kern.osrelease")
	info.Uptime = darwinUptime(ctx)
	info.Load = parseDarwinLoadavg(sysctl(ctx, "vm.loadavg"))
	info.Disks = darwinDisks(ctx)
}

// sysctl returns `sysctl -n key`, trimmed, or "" on failure.
func sysctl(ctx context.Context, key string) string {
	out, _, err := runCmd(ctx, defaultCmdTimeout, "sysctl", "-n", key)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// darwinUptime derives uptime from kern.boottime ("{ sec = N, usec = M }").
func darwinUptime(ctx context.Context) int64 {
	s := sysctl(ctx, "kern.boottime")
	i := strings.Index(s, "sec = ")
	if i < 0 {
		return 0
	}
	rest := s[i+len("sec = "):]
	rest = strings.TrimLeft(rest, " ")
	end := strings.IndexAny(rest, ", }")
	if end > 0 {
		rest = rest[:end]
	}
	boot, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || boot == 0 {
		return 0
	}
	return time.Now().Unix() - boot
}

// parseDarwinLoadavg parses `sysctl -n vm.loadavg` -> "{ 1.23 0.98 0.80 }".
func parseDarwinLoadavg(s string) [3]float64 {
	s = strings.Trim(strings.TrimSpace(s), "{} ")
	return parseLoadavg(s)
}

// darwinDisks parses `df -k -P` output into DiskInfo (1K blocks).
func darwinDisks(ctx context.Context) []proto.DiskInfo {
	out, _, err := runCmd(ctx, defaultCmdTimeout, "df", "-k", "-P")
	if err != nil {
		return nil
	}
	var disks []proto.DiskInfo
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		if i == 0 { // header
			continue
		}
		f := strings.Fields(line)
		if len(f) < 6 || !strings.HasPrefix(f[0], "/dev/") {
			continue
		}
		total, _ := strconv.ParseUint(f[1], 10, 64)
		used, _ := strconv.ParseUint(f[2], 10, 64)
		avail, _ := strconv.ParseUint(f[3], 10, 64)
		disks = append(disks, proto.DiskInfo{
			Mount: f[5],
			Total: total * 1024,
			Used:  used * 1024,
			Free:  avail * 1024,
		})
	}
	return disks
}

// collectProcs shells out to ps. started is left 0 to avoid parsing lstart's
// locale-dependent date format.
func collectProcs(ctx context.Context) ([]proto.ProcInfo, error) {
	out, _, err := runCmd(ctx, defaultCmdTimeout, "ps",
		"-axo", "pid=,ppid=,user=,pcpu=,pmem=,rss=,state=,command=")
	if err != nil {
		return nil, err
	}
	return parsePSList(out), nil
}

// parsePSList parses the fixed-order ps output above. The command column is the
// remainder of the line (it contains spaces), so we split only the first seven
// fields.
func parsePSList(out string) []proto.ProcInfo {
	var procs []proto.ProcInfo
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 8 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		pcpu, _ := strconv.ParseFloat(f[3], 64)
		pmem, _ := strconv.ParseFloat(f[4], 64)
		rssKB, _ := strconv.ParseUint(f[5], 10, 64)
		// Rejoin the command remainder: find the 7 fixed fields' span.
		cmd := strings.Join(f[7:], " ")
		procs = append(procs, proto.ProcInfo{
			PID:     pid,
			PPID:    atoiDefault(f[1]),
			User:    f[2],
			PCPU:    pcpu,
			PMem:    pmem,
			RSS:     rssKB * 1024,
			State:   f[6],
			Command: cmd,
		})
	}
	return procs
}
