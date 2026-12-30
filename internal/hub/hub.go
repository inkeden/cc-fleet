// Package hub implements the cc-fleet hub: agent WebSocket endpoint, user
// authentication, RPC forwarding, terminal relay and audit log.
package hub

import (
	"context"
	"io/fs"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"ccfleet/internal/proto"

	"golang.org/x/crypto/bcrypt"
)

// Options tunes the hub. Zero values take the defaults.
type Options struct {
	DataDir        string        // default DefaultDataDir()
	CallTimeout    time.Duration // RPC timeout, default 15s
	ReadTimeout    time.Duration // agent read timeout, default 45s
	PingInterval   time.Duration // WebSocket ping interval (agents and browsers), default 15s
	ReloadInterval time.Duration // config.json poll interval, default 2s
	HelloTimeout   time.Duration // time allowed for the first frame, default 10s
	LoginFailDelay time.Duration // delay before answering a failed login, default 1s
	SessionIdle    time.Duration // login session idle timeout, default 12h
	SessionMaxAge  time.Duration // login session absolute lifetime, default 7 days
	LoginMaxFails  int           // failed logins per IP per minute before lockout, default 10
	LoginLockout   time.Duration // lockout duration, default 5m
	Static         fs.FS         // served at "/", may be nil
	// DistDir, if set, is served publicly at /dl/<file> (regular files in
	// the directory itself only; no listing). Used for agent installation.
	DistDir string
	// PublicURL is the address machines use to reach the hub (server.json);
	// empty means install commands use the address the browser is on.
	PublicURL string
	// TrustedProxies lists reverse proxies (tailscale serve, nginx, caddy)
	// whose X-Forwarded-For / X-Forwarded-Proto headers are believed. Empty
	// means forwarding headers are ignored.
	TrustedProxies []netip.Prefix
	Logger         *log.Logger // default log.Default()

	// Record enables session recording. nil means enabled (the default);
	// serve --record=false disables it.
	Record *bool
	// EventRetention, if > 0, deletes activity events older than this on the
	// retention tick (events are high-frequency breadcrumbs; default ~90 days).
	EventRetention time.Duration
	// RecordingRetention, if > 0, deletes recording segments whose end is older
	// than this. 0 keeps them forever.
	RecordingRetention time.Duration
	// RetentionInterval is how often the retention sweep runs (default 1h).
	RetentionInterval time.Duration
	// LowSpaceBytes: <0 applies the 20 GiB default, 0 disables the warning.
	// LowSpaceBytes marks StorageInfo.LowSpace when the data dir's filesystem
	// has less free space. Default 20 GiB.
	LowSpaceBytes int64
	// Push enables Web Push notifications. nil means enabled (the default);
	// serve --push=false disables it.
	Push *bool

	// PushAllowPrivateEndpoints skips the SSRF guard on push subscribe
	// (which otherwise rejects non-public/loopback endpoints). Dev/test only
	// (a loopback httptest push service); production never sets it.
	PushAllowPrivateEndpoints bool
}

// recordEnabled reports the effective recording setting (default on).
func (o *Options) recordEnabled() bool { return o.Record == nil || *o.Record }

// pushEnabled reports the effective Web Push setting (default on).
func (o *Options) pushEnabled() bool { return o.Push == nil || *o.Push }

func (o *Options) defaults() {
	if o.DataDir == "" {
		o.DataDir = DefaultDataDir()
	}
	if o.CallTimeout == 0 {
		o.CallTimeout = 15 * time.Second
	}
	if o.ReadTimeout == 0 {
		o.ReadTimeout = 45 * time.Second
	}
	if o.PingInterval == 0 {
		o.PingInterval = 15 * time.Second
	}
	if o.ReloadInterval == 0 {
		o.ReloadInterval = 2 * time.Second
	}
	if o.HelloTimeout == 0 {
		o.HelloTimeout = 10 * time.Second
	}
	if o.LoginFailDelay == 0 {
		o.LoginFailDelay = time.Second
	}
	if o.SessionIdle == 0 {
		o.SessionIdle = 12 * time.Hour
	}
	if o.SessionMaxAge == 0 {
		o.SessionMaxAge = 7 * 24 * time.Hour
	}
	if o.LoginMaxFails == 0 {
		o.LoginMaxFails = 10
	}
	if o.LoginLockout == 0 {
		o.LoginLockout = 5 * time.Minute
	}
	if o.RetentionInterval == 0 {
		o.RetentionInterval = time.Hour
	}
	if o.LowSpaceBytes < 0 {
		o.LowSpaceBytes = 20 << 30 // 20 GiB; an explicit 0 disables the warning
	}
	if o.Logger == nil {
		o.Logger = log.Default()
	}
}

// machineKey identifies a machine: names are unique per owner only.
type machineKey struct {
	owner, name string
}

// machine is the hub's state for one registered agent.
type machine struct {
	conn     *agentConn // nil when offline
	info     *proto.Machine
	sessions []proto.Session
	lastSeen time.Time
}

// Hub is the central server.
type Hub struct {
	opts  Options
	store *Store
	db    *db
	rec   *recorder
	push  *pushManager
	audit *auditLog
	log   *log.Logger

	// writeMu serialises config reloads and web-initiated config changes,
	// so that an older reload never replaces a newer web change.
	writeMu sync.Mutex

	mu       sync.Mutex
	cfg      *Config // never modified in place; replaced on change
	cfgStamp fileStamp
	machines map[machineKey]*machine

	// Auto-update: the release version read from DistDir/VERSION, cached and
	// invalidated by the file's stamp (see distVersion in update.go).
	distMu    sync.Mutex
	distStamp fileStamp
	distVer   string

	dummyHash string // bcrypt hash compared when the login user is unknown

	sessions *sessionStore
	limiter  *loginLimiter

	fwdMu    sync.Mutex
	forwards map[string]*forward // in-memory port-forward previews, by token

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type fileStamp struct {
	mod  time.Time
	size int64
	ok   bool
}

func stampOf(path string) fileStamp {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{mod: fi.ModTime(), size: fi.Size(), ok: true}
}

// New opens the data directory, loads config.json and starts the background
// loops (config reload, session GC). Call Close when done.
func New(opts Options) (*Hub, error) {
	opts.defaults()
	st, err := OpenStore(opts.DataDir)
	if err != nil {
		return nil, err
	}
	cfg, err := st.Load() // migrates and rewrites a legacy config
	if err != nil {
		return nil, err
	}
	stamp := stampOf(st.ConfigPath())
	pw, err := RandomPassword()
	if err != nil {
		return nil, err
	}
	dummy, err := bcrypt.GenerateFromPassword([]byte(pw), bcryptCost)
	if err != nil {
		return nil, err
	}
	al, err := openAudit(st.AuditPath())
	if err != nil {
		return nil, err
	}
	database, err := openDB(filepath.Join(st.Dir, "fleet.db"))
	if err != nil {
		return nil, err
	}
	al.db = database
	if n, err := database.importAuditJSONL(st.AuditPath()); err != nil {
		opts.Logger.Printf("hub: import audit.jsonl: %v", err)
	} else if n > 0 {
		opts.Logger.Printf("hub: imported %d audit event(s) from audit.jsonl into fleet.db", n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &Hub{
		opts:      opts,
		store:     st,
		db:        database,
		audit:     al,
		log:       opts.Logger,
		cfg:       cfg,
		cfgStamp:  stamp,
		machines:  map[machineKey]*machine{},
		dummyHash: string(dummy),
		sessions:  newSessionStore(opts.SessionIdle, opts.SessionMaxAge),
		limiter:   newLoginLimiter(opts.LoginMaxFails, time.Minute, opts.LoginLockout),
		forwards:  map[string]*forward{},
		ctx:       ctx,
		cancel:    cancel,
	}
	h.rec = newRecorder(h, database, filepath.Join(st.Dir, "recordings"), opts.recordEnabled())
	pm, err := newPushManager(h, database, opts.pushEnabled())
	if err != nil {
		database.close()
		al.close()
		return nil, err
	}
	h.push = pm
	h.reconcileAccounts(cfg, nil)
	if len(cfg.Users) == 0 {
		h.log.Printf("hub: no users; run `cc-fleet-hub user add <name>` first (logins are refused)")
	}
	h.wg.Add(2)
	go h.reloadLoop()
	go h.gcLoop()
	if opts.RecordingRetention > 0 || opts.EventRetention > 0 {
		h.wg.Add(1)
		go h.retentionLoop()
	}
	return h, nil
}

func (h *Hub) retentionLoop() {
	defer h.wg.Done()
	h.runRetention()
	t := time.NewTicker(h.opts.RetentionInterval)
	defer t.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-t.C:
			h.runRetention()
		}
	}
}

func (h *Hub) runRetention() {
	if h.opts.RecordingRetention > 0 {
		h.rec.cleanupExpired(h.opts.RecordingRetention)
	}
	if h.opts.EventRetention > 0 {
		cutoff := time.Now().Add(-h.opts.EventRetention).UnixMilli()
		if n, err := h.db.deleteEventsBefore(cutoff); err != nil {
			h.log.Printf("hub: event retention: %v", err)
		} else if n > 0 {
			h.log.Printf("hub: event retention: deleted %d events older than %s", n, h.opts.EventRetention)
		}
	}
}

// Store returns the hub's data store.
func (h *Hub) Store() *Store { return h.store }

// Close stops background loops and disconnects all agents.
func (h *Hub) Close() error {
	h.cancel()
	h.wg.Wait()
	h.mu.Lock()
	var conns []*agentConn
	for _, m := range h.machines {
		if m.conn != nil {
			conns = append(conns, m.conn)
		}
	}
	h.mu.Unlock()
	for _, c := range conns {
		c.shutdown("hub shutting down")
	}
	h.rec.closeAll()
	err := h.audit.close()
	if dberr := h.db.close(); err == nil {
		err = dberr
	}
	return err
}

func (h *Hub) config() *Config {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg
}

func (h *Hub) reloadLoop() {
	defer h.wg.Done()
	t := time.NewTicker(h.opts.ReloadInterval)
	defer t.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-t.C:
			h.maybeReload()
		}
	}
}

// maybeReload reloads config.json when its mtime/size changed, then
// applies it (see applyConfig).
func (h *Hub) maybeReload() {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	stamp := stampOf(h.store.ConfigPath())
	h.mu.Lock()
	same := stamp == h.cfgStamp
	h.mu.Unlock()
	if same {
		return
	}
	cfg, err := h.store.Load()
	if err != nil {
		// Remember the broken file's stamp so the error is logged once per
		// change, not on every poll.
		h.mu.Lock()
		h.cfgStamp = stamp
		h.mu.Unlock()
		h.log.Printf("hub: reload config: %v (keeping previous)", err)
		return
	}
	// Load may have rewritten a migrated legacy file.
	h.applyConfig(cfg, stampOf(h.store.ConfigPath()), nil, "")
	h.log.Printf("hub: config reloaded (%d users, %d agents)", len(cfg.Users), len(cfg.Agents))
}

// applyConfig installs cfg: agents whose token was revoked or replaced (or
// whose owner was deleted) are disconnected, logins of deleted, disabled or
// demoted users or users whose password changed are ended together with their
// notifications and forwards, and data of deleted accounts is set aside. keep/keepHash exempt the login
// that changed its own password. Caller holds h.writeMu.
func (h *Hub) applyConfig(cfg *Config, stamp fileStamp, keep *[32]byte, keepHash string) {
	// Set old accounts' data aside before anyone can log in under a reused name.
	stale := h.reconcileAccounts(cfg, nil)
	var kick []*agentConn
	h.mu.Lock()
	prev := h.cfg
	h.cfg = cfg
	h.cfgStamp = stamp
	for k, m := range h.machines {
		a, ok := cfg.agent(k.owner, k.name)
		if m.conn != nil && (!ok || a.TokenHash != m.conn.tokenHash) {
			kick = append(kick, m.conn)
		}
		if !ok || (m.conn != nil && a.TokenHash != m.conn.tokenHash) {
			delete(h.machines, k)
		}
	}
	h.mu.Unlock()
	demoted := map[string]bool{}
	for _, old := range prev.Users {
		u, ok := cfg.User(old.Name)
		demoted[old.Name] = ok && old.Role == proto.RoleAdmin && u.Role != proto.RoleAdmin
		if ok && !u.Disabled && !demoted[old.Name] && u.PasswordHash == old.PasswordHash {
			continue
		}
		keepLogin := ""
		if ok && !u.Disabled && !demoted[old.Name] && keep != nil && u.PasswordHash == keepHash {
			keepLogin = loginID(*keep)
		}
		if err := h.db.deletePushSubsExcept(old.Name, keepLogin); err != nil {
			h.log.Printf("hub: drop push subscriptions of %s: %v", old.Name, err)
		}
	}
	for _, u := range h.sessions.prune(cfg, demoted, keep, keepHash) {
		h.log.Printf("hub: user %q deleted, disabled, demoted or password changed; logins invalidated", u)
	}
	h.pruneForwards(cfg)
	for _, c := range kick {
		h.log.Printf("hub: agent %s/%s revoked; disconnecting", c.owner, c.name)
		c.shutdown("token revoked")
		c.ingestMu.Lock() // wait out a frame being stored
		c.ingestMu.Unlock()
	}
	// Whatever a revoked machine stored between the two steps above.
	h.reconcileAccounts(cfg, stale)
}

func (h *Hub) gcLoop() {
	defer h.wg.Done()
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-t.C:
			h.sessions.gc()
			h.limiter.gc()
			h.push.gc()
			h.gcForwards()
		}
	}
}

// attach registers c as the live connection of its machine, kicking any
// previous one. It fails if the token was revoked meanwhile.
func (h *Hub) attach(c *agentConn, info *proto.Machine) bool {
	k := c.key()
	h.mu.Lock()
	a, ok := h.cfg.agent(k.owner, k.name)
	if !ok || a.TokenHash != c.tokenHash {
		h.mu.Unlock()
		return false
	}
	m := h.machines[k]
	if m == nil {
		m = &machine{}
		h.machines[k] = m
	}
	old := m.conn
	m.conn = c
	m.info = info
	m.sessions = nil
	m.lastSeen = time.Now()
	h.mu.Unlock()
	if old != nil {
		h.log.Printf("hub: agent %s/%s reconnected; closing previous connection", c.owner, c.name)
		old.shutdown("replaced by a new connection")
	}
	return true
}

// detach marks c's machine offline if c is still its live connection. It
// reports whether it actually detached (c was the live connection).
func (h *Hub) detach(c *agentConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m := h.machines[c.key()]; m != nil && m.conn == c {
		m.conn = nil
		m.sessions = nil
		m.lastSeen = time.Now()
		return true
	}
	return false
}

func (h *Hub) touch(c *agentConn, sessions []proto.Session, setSessions bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m := h.machines[c.key()]; m != nil && m.conn == c {
		m.lastSeen = time.Now()
		if setSessions {
			m.sessions = sessions
		}
	}
}

// lookupMachine resolves machine name of user: (exists, live connection).
// Other users' machines do not exist.
func (h *Hub) lookupMachine(user, name string) (bool, *agentConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.cfg.agent(user, name); !ok {
		return false, nil
	}
	if m := h.machines[machineKey{user, name}]; m != nil {
		return true, m.conn
	}
	return true, nil
}

// pendingApproval reports whether owner's machine currently has session sid at
// a waiting_approval status (per the agent's last sessions report). Used to
// gate /respond so a stale notification tap can't inject a key when no prompt
// is open anymore.
func (h *Hub) pendingApproval(owner, name, sid string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.machines[machineKey{owner, name}]
	if m == nil {
		return false
	}
	for _, s := range m.sessions {
		if s.ID == sid {
			return s.Status == proto.StatusWaitingApproval
		}
	}
	return false
}

// Machines returns user's machines, sorted by name, including offline and
// never-connected ones.
func (h *Hub) Machines(user string) []proto.MachineView {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []proto.MachineView{}
	for _, a := range h.cfg.Agents {
		if a.Owner != user {
			continue
		}
		v := proto.MachineView{Name: a.Name, Created: a.Created, Sessions: []proto.Session{}}
		if m := h.machines[machineKey{a.Owner, a.Name}]; m != nil {
			v.Online = m.conn != nil
			if !m.lastSeen.IsZero() {
				v.LastSeen = m.lastSeen.Unix()
			}
			v.Machine = m.info
			if v.Online && m.sessions != nil {
				v.Sessions = append([]proto.Session(nil), m.sessions...)
			}
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// isAdmin reports whether user is a current, enabled administrator.
func (h *Hub) isAdmin(user string) bool {
	u, ok := h.config().User(user)
	return ok && u.IsAdmin()
}

// roleOf returns user's role (proto.RoleUser if unknown).
func (h *Hub) roleOf(user string) string {
	if u, ok := h.config().User(user); ok && u.Role == proto.RoleAdmin {
		return proto.RoleAdmin
	}
	return proto.RoleUser
}

// applyMachineRecording pushes the current effective recording setting to the
// machine's live agent (if connected): it updates the conn's cached switch and
// resends record.config so the agent starts or stops recording at once.
func (h *Hub) applyMachineRecording(owner, name string) {
	enabled := h.machineRecordEnabled(owner, name)
	h.mu.Lock()
	m := h.machines[machineKey{owner, name}]
	var c *agentConn
	if m != nil {
		c = m.conn
	}
	h.mu.Unlock()
	if c != nil {
		c.recording.Store(enabled)
		c.sendRecordConfig(enabled)
	}
}

// machineRecordEnabled reports the effective recording setting for a machine:
// the global switch and the machine's own RecordDisabled flag.
func (h *Hub) machineRecordEnabled(owner, name string) bool {
	if !h.opts.recordEnabled() {
		return false
	}
	if a, ok := h.config().Agent(owner, name); ok {
		return !a.RecordDisabled
	}
	return true
}

// AllMachines returns every machine of every user, with owner, sorted by
// (owner, name). Admin only.
func (h *Hub) AllMachines() []proto.AdminMachineView {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []proto.AdminMachineView{}
	for _, a := range h.cfg.Agents {
		v := proto.MachineView{Name: a.Name, Created: a.Created, Sessions: []proto.Session{}}
		if m := h.machines[machineKey{a.Owner, a.Name}]; m != nil {
			v.Online = m.conn != nil
			if !m.lastSeen.IsZero() {
				v.LastSeen = m.lastSeen.Unix()
			}
			v.Machine = m.info
			if v.Online && m.sessions != nil {
				v.Sessions = append([]proto.Session(nil), m.sessions...)
			}
		}
		out = append(out, proto.AdminMachineView{
			Owner:       a.Owner,
			Recording:   h.opts.recordEnabled() && !a.RecordDisabled,
			MachineView: v,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Owner != out[j].Owner {
			return out[i].Owner < out[j].Owner
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// userStats collects live counts for AdminUserView (machines, online agents,
// live sessions) per user.
func (h *Hub) userStats() map[string]struct{ machines, online, sessions int } {
	h.mu.Lock()
	defer h.mu.Unlock()
	stats := map[string]struct{ machines, online, sessions int }{}
	for _, a := range h.cfg.Agents {
		s := stats[a.Owner]
		s.machines++
		if m := h.machines[machineKey{a.Owner, a.Name}]; m != nil && m.conn != nil {
			s.online++
			s.sessions += len(m.sessions)
		}
		stats[a.Owner] = s
	}
	return stats
}

// Handler returns the HTTP handler with all routes.
func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/agent", h.handleAgentWS)
	mux.HandleFunc("POST /api/login", h.handleLogin)
	mux.Handle("POST /api/logout", h.requireAuth(http.HandlerFunc(h.handleLogout)))
	mux.Handle("GET /api/me", h.requireAuth(http.HandlerFunc(h.handleMe)))
	mux.Handle("GET /api/machines", h.requireAuth(http.HandlerFunc(h.handleMachines)))
	mux.Handle("POST /api/password", h.requireAuth(http.HandlerFunc(h.handlePassword)))
	mux.Handle("POST /api/agents", h.requireAuth(http.HandlerFunc(h.handleAgentAdd)))
	mux.Handle("DELETE /api/agents/{name}", h.requireAuth(http.HandlerFunc(h.handleAgentRevoke)))
	mux.Handle("POST /api/machines/{name}/call", h.requireAuth(http.HandlerFunc(h.handleCall)))
	mux.Handle("POST /api/machines/{name}/respond", h.requireAuth(http.HandlerFunc(h.handleRespond)))
	mux.Handle("POST /api/machines/{name}/forward", h.requireAuth(http.HandlerFunc(h.handleForwardCreate)))
	mux.Handle("GET /api/forwards", h.requireAuth(http.HandlerFunc(h.handleForwards)))
	mux.Handle("DELETE /api/forwards/{token}", h.requireAuth(http.HandlerFunc(h.handleForwardDelete)))
	mux.Handle("POST /api/activity", h.requireAuth(http.HandlerFunc(h.handleActivity)))
	mux.Handle("GET /api/events", h.requireAuth(http.HandlerFunc(h.handleEvents)))
	mux.Handle("GET /api/push/vapid", h.requireAuth(http.HandlerFunc(h.handlePushVapid)))
	mux.Handle("POST /api/push/subscribe", h.requireAuth(http.HandlerFunc(h.handlePushSubscribe)))
	mux.Handle("POST /api/push/unsubscribe", h.requireAuth(http.HandlerFunc(h.handlePushUnsubscribe)))
	mux.Handle("GET /ws/term", h.requireAuth(http.HandlerFunc(h.handleTermWS)))
	mux.Handle("GET /ws/vnc", h.requireAuth(http.HandlerFunc(h.handleVncWS)))
	mux.Handle("GET /ws/tail", h.requireAuth(http.HandlerFunc(h.handleTailWS)))

	// Admin API (/api/admin/*). requireAdmin returns 404 for non-admins, so the
	// surface is identical to an unknown route.
	mux.Handle("GET /api/admin/users", h.requireAdmin(http.HandlerFunc(h.handleAdminUsers)))
	mux.Handle("POST /api/admin/users", h.requireAdmin(http.HandlerFunc(h.handleAdminUserCreate)))
	mux.Handle("POST /api/admin/users/{name}", h.requireAdmin(http.HandlerFunc(h.handleAdminUserUpdate)))
	mux.Handle("DELETE /api/admin/users/{name}", h.requireAdmin(http.HandlerFunc(h.handleAdminUserDelete)))
	mux.Handle("GET /api/admin/machines", h.requireAdmin(http.HandlerFunc(h.handleAdminMachines)))
	mux.Handle("POST /api/admin/machines", h.requireAdmin(http.HandlerFunc(h.handleAdminMachineAdd)))
	mux.Handle("DELETE /api/admin/machines/{owner}/{name}", h.requireAdmin(http.HandlerFunc(h.handleAdminMachineRevoke)))
	mux.Handle("POST /api/admin/machines/{owner}/{name}/record", h.requireAdmin(http.HandlerFunc(h.handleAdminMachineRecord)))
	mux.Handle("GET /api/admin/audit", h.requireAdmin(http.HandlerFunc(h.handleAdminAudit)))
	mux.Handle("GET /api/admin/activity", h.requireAdmin(http.HandlerFunc(h.handleAdminActivity)))
	mux.Handle("GET /api/admin/recordings", h.requireAdmin(http.HandlerFunc(h.handleAdminRecordings)))
	mux.Handle("GET /api/admin/recordings/{id}/cast", h.requireAdmin(http.HandlerFunc(h.handleAdminRecordingCast)))
	mux.Handle("GET /api/admin/storage", h.requireAdmin(http.HandlerFunc(h.handleAdminStorage)))
	mux.Handle("GET /ws/watch", h.requireAdmin(http.HandlerFunc(h.handleWatchWS)))

	// Unknown /api routes: authenticate first so anonymous callers cannot
	// enumerate which routes exist.
	mux.Handle("/api/", h.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not found")
	})))
	mux.HandleFunc("GET /dl/{file}", h.handleDist)
	mux.HandleFunc("/dl/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	// Public port-forward reverse proxy: deliberately outside requireAuth. The
	// 256-bit token is the only credential; the rest of /api/* stays authed.
	mux.HandleFunc("/fwd/{token}/{path...}", h.handleFwd)
	if h.opts.Static != nil {
		static := http.FileServerFS(h.opts.Static)
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				writeError(w, http.StatusMethodNotAllowed, "method not allowed")
				return
			}
			static.ServeHTTP(w, r)
		})
	}
	return h.securityHeaders(mux)
}
