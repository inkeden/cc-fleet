//go:build linux

package sys

// Linux data collection for sys.info and proc.list, read from /proc with pure
// Go plus syscall.Statfs for disk usage. No external commands are spawned.

import (
	"context"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"ccfleet/internal/proto"
)

// clkTck is the kernel clock-tick rate (CONFIG_HZ). 100 is the near-universal
// value on Linux; /proc/<pid>/stat times are expressed in these ticks.
const clkTck = 100

// fillSysInfo populates the platform-dependent fields of info from /proc.
func fillSysInfo(ctx context.Context, info *proto.SysInfo) {
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		info.Uptime = parseUptime(string(b))
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		m := parseMeminfo(string(b))
		info.MemTotal = m.Total
		info.MemAvail = m.Available
		if m.Total >= m.Available {
			info.MemUsed = m.Total - m.Available
		}
		info.SwapTotal = m.SwapTotal
		if m.SwapTotal >= m.SwapFree {
			info.SwapUsed = m.SwapTotal - m.SwapFree
		}
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		info.Load = parseLoadavg(string(b))
	}
	info.CPUPct = sampleCPU(ctx)
	info.Kernel = readKernel()
	info.Disks = collectDisks()
}

// sampleCPU reads /proc/stat twice ~200ms apart and returns the busy percentage
// over that window. Returns 0 if interrupted or on read failure.
func sampleCPU(ctx context.Context) float64 {
	idle0, total0, ok0 := readCPUStat()
	if !ok0 {
		return 0
	}
	select {
	case <-ctx.Done():
		return 0
	case <-time.After(200 * time.Millisecond):
	}
	idle1, total1, ok1 := readCPUStat()
	if !ok1 {
		return 0
	}
	dTotal := float64(total1 - total0)
	dIdle := float64(idle1 - idle0)
	if dTotal <= 0 {
		return 0
	}
	pct := 100 * (dTotal - dIdle) / dTotal
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	return pct
}

func readCPUStat() (idle, total uint64, ok bool) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	return parseCPUStat(string(b))
}

// readKernel returns the kernel release string, preferring the cheap
// /proc/sys/kernel/osrelease file and falling back to uname(2).
func readKernel() string {
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		return strings.TrimSpace(string(b))
	}
	// unix.Utsname fields are [65]byte on every arch (syscall.Utsname is int8 on
	// amd64 but uint8 on arm64, which would not compile portably).
	var u unix.Utsname
	if err := unix.Uname(&u); err == nil {
		return nulTermString(u.Release[:])
	}
	return ""
}

// nulTermString turns a NUL-terminated C string into a Go string.
func nulTermString(b []byte) string {
	if i := indexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// collectDisks reports usage of every real mounted filesystem via statfs.
func collectDisks() []proto.DiskInfo {
	b, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	var disks []proto.DiskInfo
	for _, m := range parseMounts(string(b)) {
		var st syscall.Statfs_t
		if err := syscall.Statfs(m.Mount, &st); err != nil {
			continue
		}
		bs := uint64(st.Bsize)
		total := st.Blocks * bs
		if total == 0 {
			continue
		}
		disks = append(disks, proto.DiskInfo{
			Mount: m.Mount,
			FS:    m.FS,
			Total: total,
			Free:  st.Bavail * bs,
			Used:  (st.Blocks - st.Bfree) * bs,
		})
	}
	return disks
}

// collectProcs walks /proc and builds the process table.
func collectProcs(_ context.Context) ([]proto.ProcInfo, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}

	// Shared denominators, read once.
	var memTotal uint64
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		memTotal = parseMeminfo(string(b)).Total
	}
	var btime, uptime int64
	if b, err := os.ReadFile("/proc/stat"); err == nil {
		btime = parseBtime(string(b))
	}
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		uptime = parseUptime(string(b))
	}
	pageSize := uint64(os.Getpagesize())

	var procs []proto.ProcInfo
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil { // not a pid directory
			continue
		}
		pi, ok := readProc(pid, memTotal, btime, uptime, pageSize)
		if ok {
			procs = append(procs, pi)
		}
	}
	return procs, nil
}

// readProc reads one /proc/<pid> and assembles a ProcInfo. ok is false if the
// process vanished mid-read (a normal race, not an error).
func readProc(pid int, memTotal uint64, btime, uptime int64, pageSize uint64) (proto.ProcInfo, bool) {
	base := "/proc/" + strconv.Itoa(pid)
	statBytes, err := os.ReadFile(base + "/stat")
	if err != nil {
		return proto.ProcInfo{}, false
	}
	ps, ok := parsePidStat(string(statBytes))
	if !ok {
		return proto.ProcInfo{}, false
	}

	pi := proto.ProcInfo{
		PID:     pid,
		PPID:    ps.PPID,
		State:   ps.State,
		RSS:     uint64(ps.RSSPages) * pageSize,
		Command: readCmdline(base, ps.Comm),
		User:    lookupUser(base),
	}
	if memTotal > 0 {
		pi.PMem = float64(pi.RSS) / float64(memTotal) * 100
	}
	// started = boot time + starttime(ticks)/HZ.
	if btime > 0 {
		pi.Started = btime + int64(ps.Starttime)/clkTck
	}
	// pcpu: lifetime average CPU use = cpu_seconds / wall_seconds. Cheap single
	// pass (no second sample); a reasonable approximation per the contract.
	if uptime > 0 {
		cpuSecs := float64(ps.Utime+ps.Stime) / clkTck
		wall := float64(uptime) - float64(ps.Starttime)/clkTck
		if wall > 0 {
			pi.PCPU = cpuSecs / wall * 100
		}
	}
	return pi, true
}

// readCmdline joins the NUL-separated argv of /proc/<pid>/cmdline. Kernel
// threads and zombies have an empty cmdline, so fall back to the bracketed
// comm name, matching ps.
func readCmdline(base, comm string) string {
	b, err := os.ReadFile(base + "/cmdline")
	if err == nil && len(b) > 0 {
		args := strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
		cmd := strings.TrimSpace(strings.Join(args, " "))
		if cmd != "" {
			return cmd
		}
	}
	return "[" + comm + "]"
}

// lookupUser resolves the owner of the /proc/<pid> directory to a user name,
// caching uid->name lookups.
func lookupUser(base string) string {
	fi, err := os.Stat(base)
	if err != nil {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return userName(st.Uid)
}
