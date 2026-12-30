package hub

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"ccfleet/internal/proto"

	"golang.org/x/crypto/bcrypt"
)

// TokenPrefix is prepended to every agent token.
const TokenPrefix = "ccf_"

// maxPasswordBytes is bcrypt's input limit.
const maxPasswordBytes = 72

// LegacyUser is the user that a pre-multi-user config is migrated to.
const LegacyUser = "admin"

// bcryptCost is a variable so tests can lower it.
var bcryptCost = 12

// Sentinel errors of store mutations (wrapped with details).
var (
	ErrInvalid   = errors.New("invalid")
	ErrExists    = errors.New("already exists")
	ErrNotFound  = errors.New("not found")
	ErrLastAdmin = errors.New("cannot remove the last enabled administrator")
)

// UserEntry is one login user.
type UserEntry struct {
	Name         string `json:"name"`
	PasswordHash string `json:"password_hash"` // bcrypt; empty = login disabled
	Role         string `json:"role"`          // proto.RoleAdmin | proto.RoleUser ("" treated as user)
	Disabled     bool   `json:"disabled"`      // true: login always fails, like a wrong password
	Created      int64  `json:"created"`       // unix seconds
	// PasswordChanged is the unix time (seconds) of the last password change.
	// Login sessions remember the password hash they were created with; any
	// change of the hash (CLI or web) invalidates them.
	PasswordChanged int64 `json:"password_changed"`
}

// IsAdmin reports whether the user is an enabled administrator.
func (u UserEntry) IsAdmin() bool { return u.Role == proto.RoleAdmin && !u.Disabled }

// AgentEntry is one registered agent (machine) of a user. Only the SHA-256 of
// the token is stored.
type AgentEntry struct {
	Owner     string `json:"owner"`
	Name      string `json:"name"`         // unique per owner
	TokenHash string `json:"token_sha256"` // hex
	Created   int64  `json:"created"`      // unix seconds
	// RecordDisabled turns off session recording for this machine even when
	// recording is enabled globally. Default false = record (the global switch
	// still applies). Admins toggle it per machine.
	RecordDisabled bool `json:"record_disabled,omitempty"`
}

// Agent returns the entry for (owner, name), if any.
func (c *Config) Agent(owner, name string) (AgentEntry, bool) {
	for _, a := range c.Agents {
		if a.Owner == owner && a.Name == name {
			return a, true
		}
	}
	return AgentEntry{}, false
}

// Config is the persisted hub configuration (config.json). A *Config that has
// been handed to the hub is never modified; mutations work on a copy.
type Config struct {
	Users  []UserEntry  `json:"users"`
	Agents []AgentEntry `json:"agents"`
}

// legacyConfig additionally decodes the pre-multi-user fields.
type legacyConfig struct {
	PasswordHash string       `json:"password_hash"`
	Users        []UserEntry  `json:"users"`
	Agents       []AgentEntry `json:"agents"`
}

// Store manages the hub data directory.
type Store struct {
	Dir string
	mu  sync.Mutex // serialises Update within this process
}

// DefaultDataDir returns ~/.local/share/cc-fleet-hub.
func DefaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".cc-fleet-hub"
	}
	return filepath.Join(home, ".local", "share", "cc-fleet-hub")
}

// OpenStore creates the data directory (0700) if needed.
func OpenStore(dir string) (*Store, error) {
	if dir == "" {
		dir = DefaultDataDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{Dir: dir}, nil
}

func (s *Store) ConfigPath() string { return filepath.Join(s.Dir, "config.json") }
func (s *Store) AuditPath() string  { return filepath.Join(s.Dir, "audit.jsonl") }
func (s *Store) lockPath() string   { return filepath.Join(s.Dir, ".config.lock") }

// Load reads config.json; a missing file yields an empty config. A legacy
// config (single top-level password, agents without owner) is migrated to
// user "admin" and written back in the new format.
func (s *Store) Load() (*Config, error) {
	c, migrated, err := s.read()
	if err != nil || !migrated {
		return c, err
	}
	// Write back under the lock, re-reading so that nothing is lost.
	err = s.withLock(func() error {
		c2, migrated2, err := s.read()
		if err != nil {
			return err
		}
		c = c2
		if migrated2 {
			return s.save(c2)
		}
		return nil
	})
	return c, err
}

// read parses config.json and migrates a legacy layout in memory.
func (s *Store) read() (*Config, bool, error) {
	b, err := os.ReadFile(s.ConfigPath())
	if errors.Is(err, os.ErrNotExist) {
		return &Config{Users: []UserEntry{}, Agents: []AgentEntry{}}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var lc legacyConfig
	if err := json.Unmarshal(b, &lc); err != nil {
		return nil, false, fmt.Errorf("parse %s: %w", s.ConfigPath(), err)
	}
	c := &Config{Users: lc.Users, Agents: lc.Agents}
	if c.Users == nil {
		c.Users = []UserEntry{}
	}
	if c.Agents == nil {
		c.Agents = []AgentEntry{}
	}
	migrated := false
	needAdmin := lc.PasswordHash != ""
	for i := range c.Agents {
		if c.Agents[i].Owner == "" {
			c.Agents[i].Owner = LegacyUser
			migrated, needAdmin = true, true
		}
	}
	if needAdmin {
		migrated = true
		if i := c.userIndex(LegacyUser); i < 0 {
			now := time.Now().Unix()
			c.Users = append(c.Users, UserEntry{Name: LegacyUser, PasswordHash: lc.PasswordHash, Role: proto.RoleAdmin, Created: now, PasswordChanged: now})
		} else {
			if c.Users[i].PasswordHash == "" {
				c.Users[i].PasswordHash = lc.PasswordHash
			}
			c.Users[i].Role = proto.RoleAdmin
		}
	}
	if c.normalizeRoles() {
		migrated = true
	}
	c.sort()
	return c, migrated, nil
}

// normalizeRoles fills in empty/unknown roles ("user"). When loading a config
// that predates roles (no user has any role at all) and that has users but no
// administrator, it promotes one so the admin surface is reachable — a one-time
// recovery, not an ongoing guarantee, so adding ordinary users never silently
// grants admin. It reports whether it changed anything.
func (c *Config) normalizeRoles() (changed bool) {
	if len(c.Users) == 0 {
		return false
	}
	anyRole := false
	for _, u := range c.Users {
		if u.Role == proto.RoleAdmin || u.Role == proto.RoleUser {
			anyRole = true
			break
		}
	}
	for i := range c.Users {
		if c.Users[i].Role != proto.RoleAdmin && c.Users[i].Role != proto.RoleUser {
			c.Users[i].Role = proto.RoleUser
			changed = true
		}
	}
	// Only migrate a pre-roles config (nobody had an explicit role).
	if anyRole || c.enabledAdmins() > 0 {
		return changed
	}
	idx := c.userIndex(LegacyUser)
	if idx < 0 {
		best := -1
		for i := range c.Users {
			if best < 0 || c.Users[i].Name < c.Users[best].Name {
				best = i
			}
		}
		idx = best
	}
	c.Users[idx].Role = proto.RoleAdmin
	c.Users[idx].Disabled = false
	return true
}

// enabledAdmins counts enabled administrators.
func (c *Config) enabledAdmins() int {
	n := 0
	for _, u := range c.Users {
		if u.IsAdmin() {
			n++
		}
	}
	return n
}

// isLastEnabledAdmin reports whether name is the only enabled administrator.
func (c *Config) isLastEnabledAdmin(name string) bool {
	if i := c.userIndex(name); i < 0 || !c.Users[i].IsAdmin() {
		return false
	}
	return c.enabledAdmins() == 1
}

// save atomically writes config.json with mode 0600.
func (s *Store) save(c *Config) error {
	c.sort()
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Dir, ".config-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.ConfigPath())
}

// Save atomically writes c (used by tests and tools).
func (s *Store) Save(c *Config) error {
	return s.withLock(func() error { return s.save(c) })
}

// withLock runs fn holding the in-process mutex and an advisory file lock,
// so that the CLI and a running hub do not lose each other's updates.
func (s *Store) withLock(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := lockFile(s.lockPath())
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

// Update applies fn to a fresh copy of the on-disk config and saves it
// atomically. It returns the saved config and the file stamp taken while
// still holding the lock.
func (s *Store) Update(fn func(*Config) error) (*Config, fileStamp, error) {
	var out *Config
	var stamp fileStamp
	err := s.withLock(func() error {
		c, _, err := s.read()
		if err != nil {
			return err
		}
		if err := fn(c); err != nil {
			return err
		}
		if err := s.save(c); err != nil {
			return err
		}
		out, stamp = c, stampOf(s.ConfigPath())
		return nil
	})
	return out, stamp, err
}

// ---- validation and hashing ----

// ValidUser checks a user name against proto.UserRe.
func ValidUser(name string) error {
	if !proto.UserRe.MatchString(name) {
		return fmt.Errorf("%w user name %q (allowed: %s)", ErrInvalid, name, proto.UserRe.String())
	}
	return nil
}

// ValidMachine checks a machine name against proto.MachineNameRe.
func ValidMachine(name string) error {
	if !proto.MachineNameRe.MatchString(name) {
		return fmt.Errorf("%w machine name %q (allowed: %s)", ErrInvalid, name, proto.MachineNameRe.String())
	}
	return nil
}

// ValidPassword checks the length limits of a new password.
func ValidPassword(pw string) error {
	if len([]rune(pw)) < proto.MinPasswordLen {
		return fmt.Errorf("%w password: must be at least %d characters", ErrInvalid, proto.MinPasswordLen)
	}
	if len(pw) > maxPasswordBytes {
		return fmt.Errorf("%w password: must be at most %d bytes (bcrypt limit)", ErrInvalid, maxPasswordBytes)
	}
	return nil
}

// HashPassword validates pw and returns its bcrypt hash.
func HashPassword(pw string) (string, error) {
	if err := ValidPassword(pw); err != nil {
		return "", err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcryptCost)
	if err != nil {
		return "", err
	}
	return string(h), nil
}

// RandomPassword returns a random 24-character password (~143 bits).
func RandomPassword() (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	out := make([]byte, 24)
	for i := range out {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		out[i] = alphabet[n.Int64()]
	}
	return string(out), nil
}

// ---- store mutations (CLI and web) ----

// AddUser creates an ordinary user with the given password.
func (s *Store) AddUser(name, password string) error {
	return s.AddUserRole(name, password, proto.RoleUser)
}

// AddUserRole creates a user with the given password and role.
func (s *Store) AddUserRole(name, password, role string) error {
	if err := ValidUser(name); err != nil {
		return err
	}
	if role != proto.RoleAdmin && role != proto.RoleUser {
		return fmt.Errorf("%w role %q", ErrInvalid, role)
	}
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	_, _, err = s.Update(func(c *Config) error {
		if c.userIndex(name) >= 0 {
			return fmt.Errorf("user %q %w", name, ErrExists)
		}
		now := time.Now().Unix()
		c.Users = append(c.Users, UserEntry{Name: name, PasswordHash: hash, Role: role, Created: now, PasswordChanged: now})
		return nil
	})
	return err
}

// SetUserRole changes a user's role. Demoting the last enabled admin fails.
func (s *Store) SetUserRole(name, role string) error {
	if role != proto.RoleAdmin && role != proto.RoleUser {
		return fmt.Errorf("%w role %q", ErrInvalid, role)
	}
	_, _, err := s.Update(func(c *Config) error {
		i := c.userIndex(name)
		if i < 0 {
			return fmt.Errorf("user %q %w", name, ErrNotFound)
		}
		if role == proto.RoleUser && c.isLastEnabledAdmin(name) {
			return ErrLastAdmin
		}
		c.Users[i].Role = role
		return nil
	})
	return err
}

// SetUserDisabled enables or disables a user. Disabling the last enabled admin
// fails.
func (s *Store) SetUserDisabled(name string, disabled bool) error {
	_, _, err := s.Update(func(c *Config) error {
		i := c.userIndex(name)
		if i < 0 {
			return fmt.Errorf("user %q %w", name, ErrNotFound)
		}
		if disabled && c.isLastEnabledAdmin(name) {
			return ErrLastAdmin
		}
		c.Users[i].Disabled = disabled
		return nil
	})
	return err
}

// SetUserPassword replaces a user's password; all of the user's login
// sessions become invalid once a running hub reloads the file.
func (s *Store) SetUserPassword(name, password string) error {
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	_, _, err = s.Update(func(c *Config) error { return c.setHash(name, hash, "") })
	return err
}

// DelUser removes a user and all of the user's agents.
func (s *Store) DelUser(name string) (agents int, err error) {
	_, _, err = s.Update(func(c *Config) error {
		i := c.userIndex(name)
		if i < 0 {
			return fmt.Errorf("user %q %w", name, ErrNotFound)
		}
		if c.isLastEnabledAdmin(name) {
			return ErrLastAdmin
		}
		c.Users = append(c.Users[:i], c.Users[i+1:]...)
		out := c.Agents[:0]
		for _, a := range c.Agents {
			if a.Owner == name {
				agents++
				continue
			}
			out = append(out, a)
		}
		c.Agents = out
		return nil
	})
	return agents, err
}

// AdminUpdateUser applies role (if non-empty), disabled (if non-nil) and a new
// password hash (if non-empty) to a user in one atomic change. It never leaves
// the config without an enabled administrator. It reports whether the password
// hash changed (so the caller can invalidate that user's logins).
func (s *Store) AdminUpdateUser(name, role string, disabled *bool, newHash string) (pwChanged bool, err error) {
	if role != "" && role != proto.RoleAdmin && role != proto.RoleUser {
		return false, fmt.Errorf("%w role %q", ErrInvalid, role)
	}
	_, _, err = s.Update(func(c *Config) error {
		i := c.userIndex(name)
		if i < 0 {
			return fmt.Errorf("user %q %w", name, ErrNotFound)
		}
		if role != "" {
			c.Users[i].Role = role
		}
		if disabled != nil {
			c.Users[i].Disabled = *disabled
		}
		if newHash != "" {
			c.Users[i].PasswordHash = newHash
			c.Users[i].PasswordChanged = time.Now().Unix()
			pwChanged = true
		}
		if c.enabledAdmins() == 0 {
			return ErrLastAdmin
		}
		return nil
	})
	if err != nil {
		pwChanged = false
	}
	return pwChanged, err
}

// AddAgent registers machine name for owner and returns its token (shown
// only once).
func (s *Store) AddAgent(owner, name string) (string, error) {
	tok, _, _, err := s.addAgent(owner, name)
	return tok, err
}

func (s *Store) addAgent(owner, name string) (string, *Config, fileStamp, error) {
	if err := ValidMachine(name); err != nil {
		return "", nil, fileStamp{}, err
	}
	tok, err := NewAgentToken()
	if err != nil {
		return "", nil, fileStamp{}, err
	}
	c, st, err := s.Update(func(c *Config) error {
		if c.userIndex(owner) < 0 {
			return fmt.Errorf("user %q %w", owner, ErrNotFound)
		}
		if _, ok := c.agent(owner, name); ok {
			return fmt.Errorf("machine %q of user %q %w (revoke it first)", name, owner, ErrExists)
		}
		c.Agents = append(c.Agents, AgentEntry{Owner: owner, Name: name, TokenHash: HashToken(tok), Created: time.Now().Unix()})
		return nil
	})
	if err != nil {
		return "", nil, fileStamp{}, err
	}
	return tok, c, st, nil
}

// SetAgentRecord enables or disables recording for owner's machine name.
func (s *Store) SetAgentRecord(owner, name string, enabled bool) error {
	_, _, err := s.Update(func(c *Config) error {
		for i := range c.Agents {
			if c.Agents[i].Owner == owner && c.Agents[i].Name == name {
				c.Agents[i].RecordDisabled = !enabled
				return nil
			}
		}
		return fmt.Errorf("machine %q of user %q %w", name, owner, ErrNotFound)
	})
	return err
}

// RevokeAgent removes owner's machine name.
func (s *Store) RevokeAgent(owner, name string) error {
	_, _, err := s.revokeAgent(owner, name)
	return err
}

func (s *Store) revokeAgent(owner, name string) (*Config, fileStamp, error) {
	return s.Update(func(c *Config) error {
		out := c.Agents[:0]
		found := false
		for _, a := range c.Agents {
			if a.Owner == owner && a.Name == name {
				found = true
				continue
			}
			out = append(out, a)
		}
		if !found {
			return fmt.Errorf("machine %q of user %q %w", name, owner, ErrNotFound)
		}
		c.Agents = out
		return nil
	})
}

// ---- tokens ----

// NewAgentToken returns "ccf_" + base64url(32 random bytes).
func NewAgentToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// HashToken returns the hex SHA-256 of a token.
func HashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// ---- config queries ----

func (c *Config) sort() {
	sort.Slice(c.Users, func(i, j int) bool { return c.Users[i].Name < c.Users[j].Name })
	sort.Slice(c.Agents, func(i, j int) bool {
		if c.Agents[i].Owner != c.Agents[j].Owner {
			return c.Agents[i].Owner < c.Agents[j].Owner
		}
		return c.Agents[i].Name < c.Agents[j].Name
	})
}

// LookupToken finds the agent owning tok. All entries are compared in
// constant time.
func (c *Config) LookupToken(tok string) (AgentEntry, bool) {
	var found AgentEntry
	ok := false
	if !strings.HasPrefix(tok, TokenPrefix) {
		tok = "" // still run the loop; hashes will not match
	}
	h := []byte(HashToken(tok))
	for _, a := range c.Agents {
		if subtle.ConstantTimeCompare(h, []byte(a.TokenHash)) == 1 {
			found, ok = a, true
		}
	}
	return found, ok
}

func (c *Config) userIndex(name string) int {
	for i, u := range c.Users {
		if u.Name == name {
			return i
		}
	}
	return -1
}

// User returns the user entry with name.
func (c *Config) User(name string) (UserEntry, bool) {
	if i := c.userIndex(name); i >= 0 {
		return c.Users[i], true
	}
	return UserEntry{}, false
}

// agent returns owner's machine name.
func (c *Config) agent(owner, name string) (AgentEntry, bool) {
	for _, a := range c.Agents {
		if a.Owner == owner && a.Name == name {
			return a, true
		}
	}
	return AgentEntry{}, false
}

// setHash replaces name's password hash. If expectOld is non-empty the
// current hash must equal it (guards against a concurrent change).
func (c *Config) setHash(name, hash, expectOld string) error {
	i := c.userIndex(name)
	if i < 0 {
		return fmt.Errorf("user %q %w", name, ErrNotFound)
	}
	if expectOld != "" && c.Users[i].PasswordHash != expectOld {
		return errPasswordChanged
	}
	c.Users[i].PasswordHash = hash
	c.Users[i].PasswordChanged = time.Now().Unix()
	return nil
}

var errPasswordChanged = errors.New("password was changed concurrently")
