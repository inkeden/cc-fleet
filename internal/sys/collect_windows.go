//go:build windows

package sys

// Best-effort Windows data collection for sys.info and proc.list. There is no
// /proc on Windows, so memory/CPU/uptime come from the Win32 API via
// golang.org/x/sys/windows (and a few calls through kernel32 that the package
// does not wrap). Anything unavailable is left at its zero value rather than
// failing the whole call, matching the darwin collector's contract.

import (
	"context"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"ccfleet/internal/proto"
)

var (
	kernel32               = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalMemoryStatus = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetTickCount64     = kernel32.NewProc("GetTickCount64")
	procGetSystemTimes     = kernel32.NewProc("GetSystemTimes")
)

// memoryStatusEx mirrors MEMORYSTATUSEX; kernel32 fills it for GlobalMemoryStatusEx.
type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

// fillSysInfo populates the platform-dependent fields of info from Win32.
func fillSysInfo(ctx context.Context, info *proto.SysInfo) {
	var m memoryStatusEx
	m.Length = uint32(unsafe.Sizeof(m))
	if r, _, _ := procGlobalMemoryStatus.Call(uintptr(unsafe.Pointer(&m))); r != 0 {
		info.MemTotal = m.TotalPhys
		info.MemAvail = m.AvailPhys
		if m.TotalPhys >= m.AvailPhys {
			info.MemUsed = m.TotalPhys - m.AvailPhys
		}
		info.SwapTotal = m.TotalPageFile
		if m.TotalPageFile >= m.AvailPageFile {
			info.SwapUsed = m.TotalPageFile - m.AvailPageFile
		}
	}
	if r, _, _ := procGetTickCount64.Call(); r != 0 {
		info.Uptime = int64(uint64(r) / 1000)
	}
	info.Kernel = windowsKernel()
	info.CPUPct = sampleCPU(ctx)
	info.Disks = collectDisks()
	// Windows has no load average; leave info.Load at zero.
}

// windowsKernel returns "Major.Minor.Build" from RtlGetVersion.
func windowsKernel() string {
	v := windows.RtlGetVersion()
	if v == nil {
		return ""
	}
	return itoa(int(v.MajorVersion)) + "." + itoa(int(v.MinorVersion)) + "." + itoa(int(v.BuildNumber))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// fileTime64 combines a Filetime into 100-ns ticks.
func fileTime64(ft windows.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

// systemTimes reads idle/kernel/user cumulative times (in 100-ns ticks) via
// GetSystemTimes. kernel includes idle. ok is false if the call fails.
func systemTimes() (idle, kernel, user uint64, ok bool) {
	var fIdle, fKernel, fUser windows.Filetime
	r, _, _ := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&fIdle)),
		uintptr(unsafe.Pointer(&fKernel)),
		uintptr(unsafe.Pointer(&fUser)),
	)
	if r == 0 {
		return 0, 0, 0, false
	}
	return fileTime64(fIdle), fileTime64(fKernel), fileTime64(fUser), true
}

// sampleCPU reads system times twice ~200ms apart and returns the busy
// percentage over that window. kernel time includes idle, so total = kernel +
// user and busy = total - idle. Returns 0 if interrupted or on failure.
func sampleCPU(ctx context.Context) float64 {
	idle0, kernel0, user0, ok := systemTimes()
	if !ok {
		return 0
	}
	select {
	case <-ctx.Done():
		return 0
	case <-time.After(200 * time.Millisecond):
	}
	idle1, kernel1, user1, ok := systemTimes()
	if !ok {
		return 0
	}
	total := float64((kernel1 + user1) - (kernel0 + user0))
	dIdle := float64(idle1 - idle0)
	if total <= 0 {
		return 0
	}
	pct := 100 * (total - dIdle) / total
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	return pct
}

// collectDisks reports usage of each fixed logical drive via GetDiskFreeSpaceEx.
func collectDisks() []proto.DiskInfo {
	buf := make([]uint16, 256)
	n, err := windows.GetLogicalDriveStrings(uint32(len(buf)), &buf[0])
	if err != nil || n == 0 {
		return nil
	}
	var disks []proto.DiskInfo
	for _, root := range splitDriveStrings(buf[:n]) {
		rootPtr, err := windows.UTF16PtrFromString(root)
		if err != nil {
			continue
		}
		if windows.GetDriveType(rootPtr) != windows.DRIVE_FIXED {
			continue
		}
		var freeAvail, total, totalFree uint64
		if err := windows.GetDiskFreeSpaceEx(rootPtr, &freeAvail, &total, &totalFree); err != nil {
			continue
		}
		if total == 0 {
			continue
		}
		disks = append(disks, proto.DiskInfo{
			Mount: root,
			FS:    "",
			Total: total,
			Free:  freeAvail,
			Used:  total - totalFree,
		})
	}
	return disks
}

// splitDriveStrings splits the NUL-separated, double-NUL-terminated buffer from
// GetLogicalDriveStrings into "C:\" style roots.
func splitDriveStrings(b []uint16) []string {
	var out []string
	start := 0
	for i, c := range b {
		if c == 0 {
			if i > start {
				out = append(out, windows.UTF16ToString(b[start:i]))
			}
			start = i + 1
		}
	}
	return out
}

// collectProcs walks the process table via Toolhelp. It fills pid/ppid/command
// best-effort; CPU%, memory and user are left zero (Windows exposes those only
// through per-process queries that need elevated access and more API surface).
func collectProcs(_ context.Context) ([]proto.ProcInfo, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snap)

	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	if err := windows.Process32First(snap, &e); err != nil {
		return nil, err
	}
	var procs []proto.ProcInfo
	for {
		procs = append(procs, proto.ProcInfo{
			PID:     int(e.ProcessID),
			PPID:    int(e.ParentProcessID),
			Command: windows.UTF16ToString(e.ExeFile[:]),
		})
		if err := windows.Process32Next(snap, &e); err != nil {
			break // ERROR_NO_MORE_FILES ends the walk
		}
	}
	return procs, nil
}
