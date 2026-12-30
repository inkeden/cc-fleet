package sys

import (
	"testing"
)

func TestParseMeminfo(t *testing.T) {
	const sample = `MemTotal:       16384 kB
MemFree:         1024 kB
MemAvailable:    8192 kB
SwapTotal:       2048 kB
SwapFree:        2000 kB
`
	m := parseMeminfo(sample)
	if m.Total != 16384*1024 {
		t.Errorf("Total = %d, want %d", m.Total, 16384*1024)
	}
	if m.Available != 8192*1024 {
		t.Errorf("Available = %d, want %d", m.Available, 8192*1024)
	}
	if m.SwapTotal != 2048*1024 || m.SwapFree != 2000*1024 {
		t.Errorf("swap = %d/%d", m.SwapTotal, m.SwapFree)
	}
}

func TestParseLoadavg(t *testing.T) {
	got := parseLoadavg("0.50 1.25 2.00 1/234 5678")
	want := [3]float64{0.50, 1.25, 2.00}
	if got != want {
		t.Errorf("load = %v, want %v", got, want)
	}
}

func TestParseUptime(t *testing.T) {
	if got := parseUptime("12345.67 9999.0"); got != 12345 {
		t.Errorf("uptime = %d, want 12345", got)
	}
	if got := parseUptime(""); got != 0 {
		t.Errorf("empty uptime = %d, want 0", got)
	}
}

func TestParseCPUStat(t *testing.T) {
	// user nice system idle iowait irq softirq steal
	const sample = "cpu  100 0 50 800 40 0 10 0\ncpu0 10 0 5 80 4 0 1 0\n"
	idle, total, ok := parseCPUStat(sample)
	if !ok {
		t.Fatal("parseCPUStat not ok")
	}
	if idle != 800+40 {
		t.Errorf("idle = %d, want 840", idle)
	}
	if total != 100+0+50+800+40+0+10+0 {
		t.Errorf("total = %d, want 1000", total)
	}
}

func TestParseBtime(t *testing.T) {
	const sample = "cpu  1 2 3\nbtime 1609459200\nprocesses 42\n"
	if got := parseBtime(sample); got != 1609459200 {
		t.Errorf("btime = %d", got)
	}
}

func TestParseMounts(t *testing.T) {
	const sample = `/dev/root / ext4 rw,relatime 0 0
proc /proc proc rw 0 0
sysfs /sys sysfs rw 0 0
tmpfs /run tmpfs rw 0 0
cgroup2 /sys/fs/cgroup cgroup2 rw 0 0
/dev/sda1 /boot ext4 rw 0 0
/dev/root /mnt/bind ext4 rw 0 0
overlay /var/lib/docker/overlay2/a/merged overlay rw 0 0
`
	got := parseMounts(sample)
	// Kept: /dev/root (/), /dev/sda1 (/boot), overlay (...). /dev/root dup drops.
	if len(got) != 3 {
		t.Fatalf("got %d mounts, want 3: %+v", len(got), got)
	}
	if got[0].Mount != "/" || got[0].FS != "ext4" {
		t.Errorf("mount[0] = %+v", got[0])
	}
	if got[1].Mount != "/boot" {
		t.Errorf("mount[1] = %+v", got[1])
	}
	if got[2].FS != "overlay" {
		t.Errorf("mount[2] = %+v", got[2])
	}
}

func TestUnescapeMount(t *testing.T) {
	if got := unescapeMount(`/mnt/with\040space`); got != "/mnt/with space" {
		t.Errorf("got %q", got)
	}
	if got := unescapeMount("/plain"); got != "/plain" {
		t.Errorf("got %q", got)
	}
}

func TestParsePidStat(t *testing.T) {
	// comm contains a space and the state/ppid etc. follow the last ')'.
	const line = "1234 (bash thing) S 1200 1234 1234 34816 1234 4194304 1000 2000 0 0 10 5 0 0 20 0 1 0 987654 12345678 500"
	ps, ok := parsePidStat(line)
	if !ok {
		t.Fatal("parsePidStat not ok")
	}
	if ps.Comm != "bash thing" {
		t.Errorf("comm = %q", ps.Comm)
	}
	if ps.State != "S" {
		t.Errorf("state = %q", ps.State)
	}
	if ps.PPID != 1200 {
		t.Errorf("ppid = %d", ps.PPID)
	}
	if ps.Utime != 10 || ps.Stime != 5 {
		t.Errorf("utime/stime = %d/%d", ps.Utime, ps.Stime)
	}
	if ps.Starttime != 987654 {
		t.Errorf("starttime = %d", ps.Starttime)
	}
	if ps.RSSPages != 500 {
		t.Errorf("rss pages = %d", ps.RSSPages)
	}
}

func TestParsePidStatBad(t *testing.T) {
	if _, ok := parsePidStat("garbage without parens"); ok {
		t.Error("expected not ok for malformed stat")
	}
}

func TestParseSystemdUnits(t *testing.T) {
	const out = `ssh.service loaded active running OpenBSD Secure Shell server
cron.service loaded active running Regular background program processing daemon
dead.service loaded inactive dead Some Dead Service
`
	svcs := parseSystemdUnits(out)
	if len(svcs) != 3 {
		t.Fatalf("got %d units, want 3", len(svcs))
	}
	if svcs[0].Name != "ssh.service" || svcs[0].Active != "active" || svcs[0].Sub != "running" {
		t.Errorf("unit[0] = %+v", svcs[0])
	}
	if svcs[0].Description != "OpenBSD Secure Shell server" {
		t.Errorf("desc = %q", svcs[0].Description)
	}
}

func TestParseUnitFiles(t *testing.T) {
	const out = `ssh.service enabled enabled
cron.service disabled disabled
getty@.service static -
`
	m := parseUnitFiles(out)
	if m["ssh.service"] != "enabled" || m["cron.service"] != "disabled" || m["getty@.service"] != "static" {
		t.Errorf("unit files = %+v", m)
	}
}

func TestParseLaunchctlList(t *testing.T) {
	const out = "PID\tStatus\tLabel\n123\t0\tcom.example.running\n-\t0\tcom.example.idle\n"
	svcs := parseLaunchctlList(out)
	if len(svcs) != 2 {
		t.Fatalf("got %d, want 2: %+v", len(svcs), svcs)
	}
	if svcs[0].Name != "com.example.running" || svcs[0].Active != "active" {
		t.Errorf("svc[0] = %+v", svcs[0])
	}
	if svcs[1].Active != "inactive" {
		t.Errorf("svc[1] = %+v", svcs[1])
	}
}
