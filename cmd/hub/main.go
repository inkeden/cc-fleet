// Command cc-fleet-hub is the cc-fleet central server.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"ccfleet/internal/hub"
	"ccfleet/web"
)

const usage = `usage:
  cc-fleet-hub user add <user> [--admin] [--random] [--data DIR]  create a user; password from stdin
                                                          (--admin: administrator; --random: generate and print one)
  cc-fleet-hub user passwd <user> [--random] [--data DIR]  set a user's password (ends all their logins)
  cc-fleet-hub user role <user> admin|user [--data DIR]    change a user's role
  cc-fleet-hub user disable <user> [--data DIR]            disable a user (login refused)
  cc-fleet-hub user enable <user> [--data DIR]             re-enable a user
  cc-fleet-hub user list [--data DIR]                      lists name, role, status and machines
  cc-fleet-hub user del <user> [--data DIR]                delete a user, their machines and logins
  cc-fleet-hub agent add <user> <machine> [--data DIR]     register a machine, print its token (shown once)
  cc-fleet-hub agent list [<user>] [--data DIR]
  cc-fleet-hub agent revoke <user> <machine> [--data DIR]
  cc-fleet-hub config url [<url>] [--data DIR]             show or set the address (restart the hub afterwards)
  cc-fleet-hub serve [--listen 127.0.0.1:8787] [--data DIR] [--tls-cert FILE --tls-key FILE]
                     [--trusted-proxy CIDR[,CIDR...]]... [--dist DIR]
                     [--record=false] [--push=false] [--recording-retention DAYS] [--low-space-gb N]

At least one enabled administrator must remain: deleting, demoting or disabling
the last one is refused.

The data directory defaults to ~/.local/share/cc-fleet-hub.

DIR/server.json, {"url": "https://fleet.example.com"}, is the only setting
needed without a reverse proxy: serve listens on the port of that url on all
interfaces, and for https uses DIR/tls/cert.pem and DIR/tls/key.pem. The web UI
puts the url into install commands. With an explicit --listen the file only
supplies that url. Without the file the flags below apply unchanged.

Behind a reverse proxy (tailscale serve, nginx, caddy) pass the proxy's
address with --trusted-proxy (repeatable or comma-separated; a bare IP means
a single host), e.g. --trusted-proxy 127.0.0.1/32,::1/128. Only for requests
whose TCP peer is inside one of these CIDRs does the hub use the rightmost
X-Forwarded-For entry that is not itself a trusted proxy as the client IP
(login rate limiting and audit log), and only then is X-Forwarded-Proto
honoured (Secure cookie, HSTS). The proxy must append/overwrite these headers.
Default: none trusted, forwarding headers are ignored and every request is
attributed to the TCP peer, so all users behind a proxy share one login
rate-limit bucket.

--dist DIR serves the regular files directly inside DIR publicly at
/dl/<file> (no listing, no login), e.g. install.sh and cc-fleet-agent-<os>-<arch>.
`

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "user":
		err = cmdUser(os.Args[2:])
	case "agent":
		err = cmdAgent(os.Args[2:])
	case "config":
		err = cmdConfig(os.Args[2:])
	case "serve":
		err = cmdServe(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func newFlags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	data := fs.String("data", hub.DefaultDataDir(), "data directory")
	return fs, data
}

// parseInterspersed lets flags appear before or after positional args.
func parseInterspersed(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for {
		_ = fs.Parse(args)
		args = fs.Args()
		if len(args) == 0 {
			return pos
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func setEcho(on bool) {
	arg := "-echo"
	if on {
		arg = "echo"
	}
	cmd := exec.Command("stty", arg)
	cmd.Stdin = os.Stdin
	_ = cmd.Run()
}

func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		return "", errors.New("no password given on stdin")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// readPassword obtains a new password: generated (--random, printed to
// stdout), typed twice with echo off on a terminal, or one line of stdin.
func readPassword(random bool) (string, error) {
	if random {
		pw, err := hub.RandomPassword()
		if err != nil {
			return "", err
		}
		fmt.Fprintln(os.Stderr, "generated password (shown only once):")
		fmt.Println(pw)
		return pw, nil
	}
	r := bufio.NewReader(os.Stdin)
	if !isTerminal(os.Stdin) {
		return readLine(r)
	}
	setEcho(false)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		if _, ok := <-sig; ok {
			setEcho(true)
			fmt.Fprintln(os.Stderr)
			os.Exit(130)
		}
	}()
	defer func() { signal.Stop(sig); close(sig) }()
	defer setEcho(true)
	fmt.Fprint(os.Stderr, "New password: ")
	pw, err := readLine(r)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	fmt.Fprint(os.Stderr, "Repeat password: ")
	again, err := readLine(r)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if again != pw {
		return "", errors.New("passwords do not match")
	}
	return pw, nil
}

func cmdUser(args []string) error {
	if len(args) == 0 {
		return errors.New("user: expected add, passwd, role, disable, enable, list or del")
	}
	sub := args[0]
	fs, data := newFlags("user " + sub)
	random := false
	admin := false
	if sub == "add" || sub == "passwd" {
		fs.BoolVar(&random, "random", false, "generate a random password and print it")
	}
	if sub == "add" {
		fs.BoolVar(&admin, "admin", false, "create the user as an administrator")
	}
	pos := parseInterspersed(fs, args[1:])
	st, err := hub.OpenStore(*data)
	if err != nil {
		return err
	}
	switch sub {
	case "add", "passwd":
		if len(pos) != 1 {
			return fmt.Errorf("usage: user %s <user> [--random]", sub)
		}
		name := pos[0]
		if err := hub.ValidUser(name); err != nil {
			return err
		}
		cfg, err := st.Load()
		if err != nil {
			return err
		}
		_, exists := cfg.User(name)
		if sub == "add" && exists {
			return fmt.Errorf("user %q already exists", name)
		}
		if sub == "passwd" && !exists {
			return fmt.Errorf("user %q not found", name)
		}
		pw, err := readPassword(random)
		if err != nil {
			return err
		}
		if err := hub.ValidPassword(pw); err != nil {
			return err
		}
		if sub == "add" {
			role := "user"
			if admin {
				role = "admin"
			}
			if err := st.AddUserRole(name, pw, role); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "user %q (%s) added in %s\n", name, role, st.ConfigPath())
			return nil
		}
		if err := st.SetUserPassword(name, pw); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "password of %q updated (a running hub picks it up within seconds; their existing logins are invalidated)\n", name)
		return nil
	case "role":
		if len(pos) != 2 || (pos[1] != "admin" && pos[1] != "user") {
			return errors.New("usage: user role <user> admin|user")
		}
		if err := st.SetUserRole(pos[0], pos[1]); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "role of %q set to %s\n", pos[0], pos[1])
		return nil
	case "disable", "enable":
		if len(pos) != 1 {
			return fmt.Errorf("usage: user %s <user>", sub)
		}
		if err := st.SetUserDisabled(pos[0], sub == "disable"); err != nil {
			return err
		}
		verb := "disabled"
		if sub == "enable" {
			verb = "enabled"
		}
		fmt.Fprintf(os.Stderr, "user %q %s (a running hub picks it up within seconds)\n", pos[0], verb)
		return nil
	case "list":
		if len(pos) != 0 {
			return errors.New("usage: user list")
		}
		cfg, err := st.Load()
		if err != nil {
			return err
		}
		if len(cfg.Users) == 0 {
			fmt.Fprintln(os.Stderr, "no users")
			return nil
		}
		for _, u := range cfg.Users {
			n := 0
			for _, a := range cfg.Agents {
				if a.Owner == u.Name {
					n++
				}
			}
			role := u.Role
			if role == "" {
				role = "user"
			}
			status := "enabled"
			if u.Disabled {
				status = "disabled"
			}
			fmt.Printf("%-32s %-6s %-8s created %s  machines %d\n", u.Name, role, status, time.Unix(u.Created, 0).Format(time.RFC3339), n)
		}
		return nil
	case "del":
		if len(pos) != 1 {
			return errors.New("usage: user del <user>")
		}
		n, err := st.DelUser(pos[0])
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "user %q deleted with %d machine(s) (a running hub ends their logins and connections within seconds)\n", pos[0], n)
		return nil
	default:
		return fmt.Errorf("user: unknown subcommand %q", sub)
	}
}

func cmdAgent(args []string) error {
	if len(args) == 0 {
		return errors.New("agent: expected add, list or revoke")
	}
	sub := args[0]
	fs, data := newFlags("agent " + sub)
	pos := parseInterspersed(fs, args[1:])
	st, err := hub.OpenStore(*data)
	if err != nil {
		return err
	}
	switch sub {
	case "add":
		if len(pos) != 2 {
			return errors.New("usage: agent add <user> <machine>")
		}
		tok, err := st.AddAgent(pos[0], pos[1])
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "machine %q of user %q added. Token (shown only once; keep it secret):\n", pos[1], pos[0])
		fmt.Println(tok)
		return nil
	case "list":
		if len(pos) > 1 {
			return errors.New("usage: agent list [<user>]")
		}
		cfg, err := st.Load()
		if err != nil {
			return err
		}
		if len(pos) == 1 {
			if _, ok := cfg.User(pos[0]); !ok {
				return fmt.Errorf("user %q not found", pos[0])
			}
		}
		n := 0
		for _, a := range cfg.Agents {
			if len(pos) == 1 && a.Owner != pos[0] {
				continue
			}
			n++
			fmt.Printf("%-32s %-32s created %s\n", a.Owner, a.Name, time.Unix(a.Created, 0).Format(time.RFC3339))
		}
		if n == 0 {
			fmt.Fprintln(os.Stderr, "no machines registered")
		}
		return nil
	case "revoke":
		if len(pos) != 2 {
			return errors.New("usage: agent revoke <user> <machine>")
		}
		if err := st.RevokeAgent(pos[0], pos[1]); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "machine %q of user %q revoked (a running hub disconnects it within seconds)\n", pos[1], pos[0])
		return nil
	default:
		return fmt.Errorf("agent: unknown subcommand %q", sub)
	}
}

func cmdConfig(args []string) error {
	fs, data := newFlags("config")
	pos := parseInterspersed(fs, args)
	if len(pos) == 0 || len(pos) > 2 || pos[0] != "url" {
		return errors.New("usage: config url [<url>]")
	}
	st, err := hub.OpenStore(*data)
	if err != nil {
		return err
	}
	if len(pos) == 2 {
		u, err := st.SaveServerURL(pos[1])
		if err != nil {
			return err
		}
		fmt.Println(u)
		return nil
	}
	sc, err := st.LoadServerConfig()
	if err != nil {
		return err
	}
	if sc == nil {
		return fmt.Errorf("no url configured in %s", st.ServerConfigPath())
	}
	fmt.Println(sc.URL)
	return nil
}

// network is where and how serve listens.
type network struct{ listen, cert, key string }

// resolveNetwork derives the listener from server.json (sc, may be nil). An
// explicit --listen means the network is set up by flags, e.g. behind a proxy.
func resolveNetwork(st *hub.Store, sc *hub.ServerConfig, flags network, listenSet bool) (network, error) {
	if sc == nil || listenSet {
		return flags, nil
	}
	u, port, err := hub.ParseHubURL(sc.URL)
	if err != nil {
		return network{}, err
	}
	n := flags
	n.listen = fmt.Sprintf(":%d", port)
	if n.cert == "" && strings.HasPrefix(u, "https:") {
		n.cert, n.key = st.TLSPaths()
	}
	return n, nil
}

func cmdServe(args []string) error {
	fs, data := newFlags("serve")
	listen := fs.String("listen", "127.0.0.1:8787", "listen address")
	cert := fs.String("tls-cert", "", "TLS certificate file (optional)")
	key := fs.String("tls-key", "", "TLS key file (optional)")
	dist := fs.String("dist", "", "directory whose files are served publicly at /dl/<file> (optional)")
	record := fs.Bool("record", true, "record sessions (set --record=false to disable globally)")
	push := fs.Bool("push", true, "send Web Push notifications (set --push=false to disable)")
	retentionDays := fs.Int("recording-retention", 0, "delete recording segments older than DAYS (0 = keep forever)")
	lowSpaceGB := fs.Int("low-space-gb", 20, "mark storage low when free space drops below N GiB")
	eventRetentionDays := fs.Int("event-retention", 90, "delete activity events older than DAYS (0 = keep forever)")
	pushAllowPrivate := fs.Bool("push-allow-private-endpoints", false, "dev/test only: skip the SSRF guard on push subscribe")
	var proxies stringList
	fs.Var(&proxies, "trusted-proxy", "reverse proxy CIDR whose X-Forwarded-For/-Proto are trusted (repeatable, comma-separated; default none)")
	if pos := parseInterspersed(fs, args); len(pos) != 0 {
		return fmt.Errorf("serve: unexpected argument %q", pos[0])
	}
	if *retentionDays < 0 {
		return errors.New("--recording-retention must be >= 0")
	}
	if *lowSpaceGB < 0 {
		return errors.New("--low-space-gb must be >= 0")
	}
	if *eventRetentionDays < 0 {
		return errors.New("--event-retention must be >= 0")
	}
	if (*cert == "") != (*key == "") {
		return errors.New("--tls-cert and --tls-key must be given together")
	}
	st, err := hub.OpenStore(*data)
	if err != nil {
		return err
	}
	sc, err := st.LoadServerConfig()
	if err != nil {
		return err
	}
	listenSet := false
	fs.Visit(func(f *flag.Flag) { listenSet = listenSet || f.Name == "listen" })
	nw, err := resolveNetwork(st, sc, network{*listen, *cert, *key}, listenSet)
	if err != nil {
		return err
	}
	publicURL := ""
	if sc != nil {
		publicURL = sc.URL
		if *cert == "" && nw.cert != "" {
			if err := st.CheckTLS(sc.URL); err != nil {
				return err
			}
		}
	}
	trusted, err := hub.ParseTrustedProxies(proxies)
	if err != nil {
		return err
	}
	if *dist != "" {
		fi, err := os.Stat(*dist)
		if err != nil {
			return fmt.Errorf("--dist: %w", err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("--dist %s: not a directory", *dist)
		}
	}
	h, err := hub.New(hub.Options{
		DataDir:            *data,
		Static:             web.FS(),
		TrustedProxies:     trusted,
		DistDir:            *dist,
		PublicURL:          publicURL,
		Record:             record,
		Push:               push,
		RecordingRetention: time.Duration(*retentionDays) * 24 * time.Hour,
		EventRetention:     time.Duration(*eventRetentionDays) * 24 * time.Hour,
		LowSpaceBytes:      int64(*lowSpaceGB) << 30,

		PushAllowPrivateEndpoints: *pushAllowPrivate,
	})
	if err != nil {
		return err
	}
	defer h.Close()
	srv := &http.Server{
		Addr:              nw.listen,
		Handler:           h.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ln, err := net.Listen("tcp", nw.listen)
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() {
		scheme := "http"
		if nw.cert != "" {
			scheme = "https"
		}
		log.Printf("cc-fleet-hub listening on %s://%s (data %s)", scheme, ln.Addr(), h.Store().Dir)
		if *dist != "" {
			log.Printf("serving files of %s at /dl/", *dist)
		}
		if len(trusted) > 0 {
			log.Printf("trusting X-Forwarded-For/-Proto from %v", trusted)
		}
		if nw.cert != "" {
			errc <- srv.ServeTLS(ln, nw.cert, nw.key)
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Printf("shutting down")
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}
	return nil
}
