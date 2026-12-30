package sys

// Service management (svc.list, svc.action) over systemd (Linux) or launchd
// (darwin). The agent runs as an unprivileged user, so the "user" scope
// (systemctl --user) is the default and the reliable one; "system" scope is
// attempted but may return only read-only information without root.

import (
	"encoding/json"
	"errors"
	"os/exec"
	"runtime"
	"strings"

	"ccfleet/internal/proto"
	"ccfleet/internal/rpcm4"
)

// validActions is the allowed set for svc.action.
var validActions = map[string]bool{
	"start": true, "stop": true, "restart": true,
	"enable": true, "disable": true,
}

// detectManager reports the service manager available on this host.
func detectManager() string {
	if runtime.GOOS == "darwin" {
		if _, err := exec.LookPath("launchctl"); err == nil {
			return "launchd"
		}
		return "none"
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		return "systemd"
	}
	return "none"
}

// handleSvcList lists service units for the given scope.
func handleSvcList(env rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.SvcListParams
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
	}
	scope := p.Scope
	if scope == "" {
		scope = "user"
	}

	res := &proto.SvcList{Scope: scope, Manager: detectManager()}
	switch res.Manager {
	case "systemd":
		res.Services = listSystemd(env, scope)
	case "launchd":
		res.Services = listLaunchd(env, scope)
	}
	return res, nil
}

// listSystemd runs list-units and list-unit-files and merges the enabled state.
// Command failures are tolerated: we return whatever parsed.
func listSystemd(env rpcm4.Env, scope string) []proto.SvcInfo {
	userFlag := scope == "user"

	unitsArgs := systemctlArgs(userFlag, "list-units", "--type=service", "--all", "--no-legend", "--plain")
	out, _, _ := runCmd(env.Context(), defaultCmdTimeout, "systemctl", unitsArgs...)
	svcs := parseSystemdUnits(out)

	filesArgs := systemctlArgs(userFlag, "list-unit-files", "--type=service", "--no-legend", "--plain")
	fout, _, _ := runCmd(env.Context(), defaultCmdTimeout, "systemctl", filesArgs...)
	enabled := parseUnitFiles(fout)

	for i := range svcs {
		if st, ok := enabled[svcs[i].Name]; ok {
			svcs[i].Enabled = st
		}
	}
	return svcs
}

// systemctlArgs prepends --user for user scope.
func systemctlArgs(userFlag bool, args ...string) []string {
	if userFlag {
		return append([]string{"--user"}, args...)
	}
	return args
}

// parseSystemdUnits parses `systemctl list-units --plain --no-legend` output:
// UNIT LOAD ACTIVE SUB DESCRIPTION...
func parseSystemdUnits(out string) []proto.SvcInfo {
	var svcs []proto.SvcInfo
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		svcs = append(svcs, proto.SvcInfo{
			Name:        f[0],
			Load:        f[1],
			Active:      f[2],
			Sub:         f[3],
			Description: strings.Join(f[4:], " "),
		})
	}
	return svcs
}

// parseUnitFiles parses `systemctl list-unit-files --plain --no-legend`:
// UNIT STATE [PRESET]. Returns name -> state (enabled/disabled/static/...).
func parseUnitFiles(out string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		m[f[0]] = f[1]
	}
	return m
}

// listLaunchd parses `launchctl list` (best effort). scope is currently
// informational only; `launchctl list` reports the caller's domain.
func listLaunchd(env rpcm4.Env, _ string) []proto.SvcInfo {
	out, _, _ := runCmd(env.Context(), defaultCmdTimeout, "launchctl", "list")
	return parseLaunchctlList(out)
}

// parseLaunchctlList parses `launchctl list`: PID<TAB>Status<TAB>Label. A
// numeric PID means the job is running.
func parseLaunchctlList(out string) []proto.SvcInfo {
	var svcs []proto.SvcInfo
	for i, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		if i == 0 && f[0] == "PID" { // header
			continue
		}
		active := "inactive"
		if f[0] != "-" {
			active = "active"
		}
		svcs = append(svcs, proto.SvcInfo{Name: f[2], Active: active})
	}
	return svcs
}

// handleSvcAction performs start/stop/restart/enable/disable on a service.
func handleSvcAction(env rpcm4.Env, params json.RawMessage) (any, error) {
	var p proto.SvcActionParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if p.Name == "" {
		return nil, errors.New("service name required")
	}
	if !validActions[p.Action] {
		return nil, errors.New("invalid action: " + p.Action)
	}
	scope := p.Scope
	if scope == "" {
		scope = "user"
	}

	switch detectManager() {
	case "systemd":
		args := systemctlArgs(scope == "user", p.Action, p.Name)
		_, stderr, err := runCmd(env.Context(), defaultCmdTimeout, "systemctl", args...)
		if err != nil {
			return nil, cmdError("systemctl", err, stderr)
		}
	case "launchd":
		if err := launchdAction(env, p.Action, p.Name); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("no service manager available")
	}
	return empty{}, nil
}

// launchdAction maps the generic actions onto launchctl subcommands (best
// effort; darwin only).
func launchdAction(env rpcm4.Env, action, name string) error {
	var args []string
	switch action {
	case "start":
		args = []string{"start", name}
	case "stop":
		args = []string{"stop", name}
	case "restart":
		args = []string{"kickstart", "-k", name}
	case "enable":
		args = []string{"enable", name}
	case "disable":
		args = []string{"disable", name}
	}
	_, stderr, err := runCmd(env.Context(), defaultCmdTimeout, "launchctl", args...)
	if err != nil {
		return cmdError("launchctl", err, stderr)
	}
	return nil
}

// cmdError wraps a command failure with its stderr, when present.
func cmdError(name string, err error, stderr string) error {
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return errors.New(name + ": " + err.Error())
	}
	return errors.New(name + ": " + err.Error() + ": " + stderr)
}
