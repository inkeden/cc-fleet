package discover

import (
	"os"
	"path"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// Proc is one row of the process table.
type Proc struct {
	PID   int
	PPID  int
	PGID  int      // process group
	TPGID int      // foreground process group of the controlling tty (<=0 if none)
	Comm  string   // basename of the command name
	Args  []string // argv split on whitespace (best effort; ps loses quoting)
}

// ProcTable indexes processes by pid and by parent.
type ProcTable struct {
	ByPID    map[int]*Proc
	Children map[int][]int // ppid -> child pids, ascending
}

// PSArgs are the arguments used to build the process table.
var PSArgs = []string{"-eo", "pid=,ppid=,pgid=,tpgid=,comm=,args="}

// ParsePS parses the output of `ps -eo pid=,ppid=,pgid=,tpgid=,comm=,args=`.
//
// Linux pads comm to a fixed width and never puts spaces in it in practice;
// macOS prints the full executable path as comm, which may contain spaces.
// We split comm from args by looking for the split point where args starts
// with comm (macOS: argv[0] is usually the same path); otherwise comm is the
// first whitespace-separated token.
func ParsePS(out string) *ProcTable {
	t := &ProcTable{ByPID: map[int]*Proc{}, Children: map[int][]int{}}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		var nums [4]int
		ok := true
		for i := range nums {
			n, err := strconv.Atoi(f[i])
			if err != nil {
				ok = false
				break
			}
			nums[i] = n
		}
		if !ok {
			continue
		}
		rest := strings.TrimLeft(line, " \t")
		for i := 0; i < 4; i++ {
			rest = strings.TrimLeft(rest[len(f[i]):], " \t")
		}
		comm, args := splitCommArgs(rest)
		p := &Proc{PID: nums[0], PPID: nums[1], PGID: nums[2], TPGID: nums[3], Comm: path.Base(comm), Args: strings.Fields(args)}
		pid, ppid := p.PID, p.PPID
		t.ByPID[pid] = p
		t.Children[ppid] = append(t.Children[ppid], pid)
	}
	for k := range t.Children {
		sort.Ints(t.Children[k])
	}
	return t
}

func splitCommArgs(rest string) (comm, args string) {
	rest = strings.TrimRight(rest, " \t\r")
	// Prefer a split where the args begin with the comm text (handles comm
	// with embedded spaces, e.g. macOS application paths).
	if strings.Contains(rest, "/") {
		for i := 0; i < len(rest); i++ {
			if rest[i] != ' ' {
				continue
			}
			c := rest[:i]
			a := strings.TrimLeft(rest[i:], " ")
			if strings.Contains(c, " ") && strings.HasPrefix(a, c) {
				return c, a
			}
		}
	}
	i := strings.IndexAny(rest, " \t")
	if i < 0 {
		return rest, ""
	}
	return rest[:i], strings.TrimLeft(rest[i:], " \t")
}

// Descendants returns all descendants of pid (not including pid), depth-first.
func (t *ProcTable) Descendants(pid int) []int {
	var out []int
	seen := map[int]bool{pid: true}
	var walk func(int)
	walk = func(p int) {
		for _, c := range t.Children[p] {
			if seen[c] {
				continue
			}
			seen[c] = true
			out = append(out, c)
			walk(c)
		}
	}
	walk(pid)
	return out
}

// DeepestDescendant returns the deepest process below (or equal to) pid.
// Ties are broken in favour of the newest (highest) pid, which is usually
// the foreground job a shell just started.
func (t *ProcTable) DeepestDescendant(pid int) int {
	best, bestDepth := pid, 0
	var walk func(p, depth int)
	seen := map[int]bool{}
	walk = func(p, depth int) {
		if seen[p] {
			return
		}
		seen[p] = true
		if depth > bestDepth || (depth == bestDepth && depth > 0 && p > best) {
			best, bestDepth = p, depth
		}
		for _, c := range t.Children[p] {
			walk(c, depth+1)
		}
	}
	walk(pid, 0)
	return best
}

// Foreground returns the foreground process of the terminal that shell pid
// runs on: the process group leader of its tty's foreground group (what tmux
// reports as pane_current_command). Falls back to the deepest descendant.
func (t *ProcTable) Foreground(pid int) int {
	if p := t.ByPID[pid]; p != nil && p.TPGID > 0 {
		if _, ok := t.ByPID[p.TPGID]; ok {
			return p.TPGID
		}
		// Leader gone: deepest descendant still in the foreground group.
		best, bestDepth := 0, -1
		for _, d := range append([]int{pid}, t.Descendants(pid)...) {
			if q := t.ByPID[d]; q != nil && q.PGID == p.TPGID {
				if dd := t.depthFrom(d, pid); dd > bestDepth {
					best, bestDepth = d, dd
				}
			}
		}
		if best > 0 {
			return best
		}
	}
	return t.DeepestDescendant(pid)
}

func (t *ProcTable) depthFrom(pid, root int) int {
	d := 0
	for pid != root && d < 1000 {
		p := t.ByPID[pid]
		if p == nil {
			return d
		}
		pid = p.PPID
		d++
	}
	return d
}

// AgentOf classifies a single process as an AI CLI: "claude", "codex" or "".
func AgentOf(p *Proc) string {
	if p == nil {
		return ""
	}
	if a := agentName(p.Comm); a != "" {
		return a
	}
	if len(p.Args) > 0 {
		if a := agentName(path.Base(p.Args[0])); a != "" {
			return a
		}
	}
	if len(p.Args) > 1 {
		if a := agentName(path.Base(p.Args[1])); a != "" {
			return a
		}
		// node /usr/lib/node_modules/@anthropic-ai/claude-code/cli.js
		interp := path.Base(p.Args[0])
		if interp == "node" || interp == "bun" || interp == "deno" || p.Comm == "node" {
			a1 := p.Args[1]
			switch {
			case strings.Contains(a1, "claude-code") || strings.Contains(a1, "/claude/"):
				return "claude"
			case strings.Contains(a1, "@openai/codex") || strings.Contains(a1, "/codex/"):
				return "codex"
			}
		}
	}
	return ""
}

func agentName(base string) string {
	switch strings.ToLower(base) {
	case "claude":
		return "claude"
	case "codex":
		return "codex"
	}
	return ""
}

// DetectAgent returns the first AI CLI found among roots and their descendants.
func (t *ProcTable) DetectAgent(roots ...int) string {
	for _, r := range roots {
		if a := AgentOf(t.ByPID[r]); a != "" {
			return a
		}
		for _, d := range t.Descendants(r) {
			if a := AgentOf(t.ByPID[d]); a != "" {
				return a
			}
		}
	}
	return ""
}

// ProcCwd returns the working directory of pid where the OS makes it cheap
// (Linux /proc); "" otherwise.
func ProcCwd(pid int) string {
	if (runtime.GOOS != "linux" && runtime.GOOS != "android") || pid <= 0 {
		return ""
	}
	s, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(s, " (deleted)")
}
