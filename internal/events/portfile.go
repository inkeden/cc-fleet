package events

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// Several system users of one machine can each run an agent, for different
// cc-fleet accounts. A loopback port is reachable by all of them, so a fixed
// port would deliver one user's hook events to another user's agent. Instead
// each agent publishes its own port and a random secret in a file only its
// system user can read; hooks read that file and the agent refuses anybody
// who does not know the secret.

const secretHeader = "X-Ccf-Event-Secret"

// portRecheck is how often an agent re-checks that the port file is its own.
var portRecheck = 10 * time.Second

// Port is where an agent accepts events.
type Port struct {
	Addr   string `json:"addr"`
	Secret string `json:"secret"`
}

// portDir is private to the system user. XDG_STATE_HOME is ignored on purpose:
// the agent (a service) and the hooks (a shell) often disagree about it. On
// Windows the agent service runs as LocalSystem but from the user's own
// directory, which hooks run the same program from.
func portDir() (string, error) {
	if runtime.GOOS == "windows" {
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		return filepath.Dir(exe), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "cc-fleet"), nil
}

// PortFiles returns the files an agent bound to addr publishes its port in:
// the one hooks read by default and, for a pinned port, one named after it.
func PortFiles(addr string) []string {
	dir, err := portDir()
	if err != nil {
		return nil
	}
	files := []string{filepath.Join(dir, "event-port.json")}
	if _, port, err := net.SplitHostPort(addr); err == nil && port != "0" {
		files = append(files, filepath.Join(dir, "event-port-"+port+".json"))
	}
	return files
}

// ReadPort finds the event port of this system user's agent; pinned is the
// CCF_EVENT_ADDR override, if any.
func ReadPort(pinned string) (Port, error) {
	files := PortFiles(pinned)
	if len(files) == 0 {
		return Port{}, errors.New("no home directory")
	}
	return readPortFile(files[len(files)-1])
}

func readPortFile(path string) (Port, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Port{}, fmt.Errorf("agent not running? %w", err)
	}
	var p Port
	if err := json.Unmarshal(b, &p); err != nil {
		return Port{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := checkLoopback(p.Addr); err != nil || p.Secret == "" {
		return Port{}, fmt.Errorf("%s: invalid contents", path)
	}
	return p, nil
}

func writePortFile(path string, p Port) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".event-port-*") // mode 0600
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// alive reports whether the agent that published p is still listening.
func (p Port) alive() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+p.Addr+"/ping", nil)
	if err != nil {
		return false
	}
	req.Header.Set(secretHeader, p.Secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusNoContent
}

// UsePortFile makes the server require a fresh secret and publish it, with its
// address, in files once started. Call it before Start.
func (s *Server) UsePortFile(files []string) error {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	s.secret = hex.EncodeToString(b)
	s.pf = &portClaim{files: files, logf: s.logf, quit: make(chan struct{})}
	return nil
}

func (s *Server) allowed(r *http.Request) bool {
	return s.secret == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get(secretHeader)), []byte(s.secret)) == 1
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	if !s.allowed(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// portClaim keeps the port files pointing at this agent, without taking them
// from another live agent of the same system user (the first one keeps its
// hooks; the claim is retried so a restart that overlaps still succeeds).
type portClaim struct {
	files []string
	logf  func(string, ...any)
	quit  chan struct{}
	once  sync.Once
	wg    sync.WaitGroup
	own   Port
}

func (c *portClaim) start(own Port) {
	c.own = own
	c.claim(true)
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		t := time.NewTicker(portRecheck)
		defer t.Stop()
		for {
			select {
			case <-c.quit:
				return
			case <-t.C:
				c.claim(false)
			}
		}
	}()
}

func (c *portClaim) claim(first bool) {
	for _, f := range c.files {
		cur, err := readPortFile(f)
		if err == nil && cur == c.own {
			continue
		}
		if err == nil && cur.alive() {
			if first {
				c.logf("events: another agent of this user already receives the hooks (%s)", f)
			}
			continue
		}
		if err := writePortFile(f, c.own); err != nil && first {
			c.logf("events: publish event port: %v", err)
		}
	}
}

func (c *portClaim) stop() {
	c.once.Do(func() {
		close(c.quit)
		c.wg.Wait()
		for _, f := range c.files {
			if cur, err := readPortFile(f); err == nil && cur == c.own {
				_ = os.Remove(f)
			}
		}
	})
}
