package hub

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"ccfleet/internal/proto"
)

// distManifestURL is the public path of the signed release manifest the agent
// fetches after a TypeUpdate notice. It is served by handleDist from DistDir.
const distManifestURL = "/dl/manifest.json"

// distVersion returns the current release version string from DistDir/VERSION
// (written by scripts/build-dist.sh). The result is cached and invalidated by
// the file's stamp, so a steady state costs one os.Stat. It returns "" when no
// DistDir is configured or the VERSION file is absent/unreadable (which
// disables update notifications).
func (h *Hub) distVersion() string {
	if h.opts.DistDir == "" {
		return ""
	}
	path := filepath.Join(h.opts.DistDir, "VERSION")
	stamp := stampOf(path)
	h.distMu.Lock()
	defer h.distMu.Unlock()
	if stamp == h.distStamp {
		return h.distVer
	}
	h.distStamp = stamp
	h.distVer = ""
	if stamp.ok {
		if b, err := os.ReadFile(path); err == nil {
			h.distVer = strings.TrimSpace(string(b))
		}
	}
	return h.distVer
}

// checkUpdate pushes a TypeUpdate notice to the agent when the published dist
// version differs from the version it reported in hello. The same version is
// sent at most once per connection; the agent verifies the signed manifest and
// decides whether to self-replace.
func (c *agentConn) checkUpdate() {
	distVer := c.hub.distVersion()
	if distVer == "" || distVer == c.agentVersion {
		return
	}
	c.updateMu.Lock()
	if c.notifiedVer == distVer {
		c.updateMu.Unlock()
		return
	}
	c.notifiedVer = distVer
	c.updateMu.Unlock()

	if err := c.send(&proto.Msg{
		Type:   proto.TypeUpdate,
		Update: &proto.UpdateNotice{Version: distVer, ManifestURL: distManifestURL},
	}); err != nil {
		return
	}
	c.hub.audit.write(AuditEvent{
		Event:   "agent_update_notified",
		User:    c.owner,
		Owner:   c.owner,
		IP:      c.ip,
		Machine: c.name,
		Detail:  distVer,
	})
	c.hub.log.Printf("hub: agent %s/%s on %q notified of update to %q", c.owner, c.name, c.agentVersion, distVer)
}

// updater re-checks for a newer release periodically, so a release published
// while the agent is connected reaches it without a reconnect. The cadence
// reuses PingInterval; a dist check is a cached os.Stat.
func (c *agentConn) updater() {
	t := time.NewTicker(c.hub.opts.PingInterval)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			c.checkUpdate()
		}
	}
}
