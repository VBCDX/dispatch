// Command dispatch is the Dispatch server: the API, the web app and the
// agent WebSocket in one binary.
//
//	dispatch [serve]                     run the server (the default)
//	dispatch user create --email E ...   create a local account
//	dispatch healthcheck                 exit 0 if /healthz answers (for containers)
//	dispatch check                       validate the settings (and control-plane mode's cert + key); start nothing
//	dispatch version                     print "dispatch <version>"
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/VBCDX/dispatch/internal/auth"
	"github.com/VBCDX/dispatch/internal/bus"
	"github.com/VBCDX/dispatch/internal/config"
	"github.com/VBCDX/dispatch/internal/seed"
	"github.com/VBCDX/dispatch/internal/server"
	"github.com/VBCDX/dispatch/internal/store"
	"github.com/VBCDX/dispatch/internal/vbcdx"
	"github.com/VBCDX/dispatch/web"
)

// version is the release version, stamped by the release build
// (-ldflags "-X main.version=<version>"); a source build says what it is.
var version = "0.0.0-dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, serve); err != nil {
		fmt.Fprintln(os.Stderr, "dispatch:", err)
		os.Exit(exitCode(err))
	}
}

// run dispatches to a subcommand. serve is passed in so tests can check
// which arguments would start the server without starting it.
func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, serve func(context.Context) error) error {
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	// `dispatch <command> [<sub>] … --help` prints that command's help and
	// runs nothing: no server, no request, no database.
	if !isHelpFlag(cmd) && cmd != "help" && wantsHelp(args) {
		h, ok := commandHelp(cmd, args)
		if !ok {
			return unknownCommand(cmd, "(dispatch --help lists them)")
		}
		_, err := io.WriteString(stdout, h)
		return err
	}
	switch cmd {
	case "serve":
		if err := noArgs("serve", args); err != nil {
			return err
		}
		return serve(ctx)
	case "user":
		return userCmd(ctx, args, stdin, stdout)
	case "seed":
		return seedCmd(ctx, args, stdout)
	case "agent":
		return agentCmd(ctx, args, stdout)
	case "link":
		return linkCmd(args, stdout)
	case "healthcheck":
		if err := noArgs("healthcheck", args); err != nil {
			return err
		}
		return healthcheck(ctx)
	case "check":
		return checkCmd(args, stdout)
	case "version", "--version":
		if err := noArgs("version", args); err != nil {
			return err
		}
		_, err := fmt.Fprintf(stdout, "dispatch %s\n", version)
		return err
	case "help", "-h", "--h", "-help", "--help":
		_, err := io.WriteString(stdout, usage)
		return err
	default:
		return unknownCommand(cmd, "(want serve, user, seed, agent, link, healthcheck, check, version or help)")
	}
}

func newLogger(level string) *slog.Logger {
	var l slog.Level // Info, and still Info when level does not parse
	_ = l.UnmarshalText([]byte(level))
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: l}))
}

// listen is net.Listen; a test swaps in a listener whose Accept fails (to reach
// serve's early return) or one it has already bound (so its port is never free).
var listen = net.Listen

func serve(ctx context.Context) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	log := newLogger(cfg.LogLevel)

	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	log.Info("database ready", "dialect", st.Dialect())

	if err := bootstrapAdmin(ctx, st, cfg.Bootstrap, log); err != nil {
		return err
	}
	if cfg.SeedDemoData {
		if err := seedIfEmpty(ctx, st, log); err != nil {
			return err
		}
	}

	b, err := bus.Start(ctx, bus.Options{StoreDir: cfg.NATSStoreDir})
	if err != nil {
		return err
	}
	defer b.Close()
	log.Info("embedded NATS ready", "store_dir", cfg.NATSStoreDir)

	var oidc *auth.OIDC
	if cfg.AuthMode.Zitadel() {
		if cfg.SessionSecret == "" {
			log.Warn("SESSION_SECRET is not set: a Zitadel sign-in in progress fails if Dispatch restarts or another instance takes the callback")
		}
		oidc = auth.NewOIDC(cfg.OIDC, cfg.SecureCookies(), auth.NewSealer(cfg.SessionSecret))
	}

	srv := server.New(cfg, st, b, oidc, web.Dist(), log)
	go srv.RunMaintenance(ctx, 10*time.Minute)
	go srv.RunArchiver(ctx)

	hs := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	ln, err := listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	errc := make(chan error, 2)
	go func() { errc <- hs.Serve(ln) }()
	log.Info("dispatch listening", "addr", cfg.ListenAddr, "public_url", cfg.PublicURL.String(), "auth_mode", cfg.AuthMode)

	var ls *http.Server
	if cfg.Link != nil {
		if ls, err = startLink(ctx, cfg.Link, srv, errc, log); err != nil {
			return err
		}
	}

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	srv.CloseAgentConnections()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if ls != nil {
		_ = ls.Shutdown(shutdownCtx)
	}
	return hs.Shutdown(shutdownCtx)
}

// pushInterval is how often control-plane mode offers due push deliveries.
const pushInterval = 5 * time.Second

// startLink serves control-plane mode's link listener: only vbcdx-control's
// certificate gets in, and every request's assertion is checked against
// the control plane's keys, fetched now and on an unknown kid.
func startLink(ctx context.Context, lc *config.Link, srv *server.Server, errc chan<- error, log *slog.Logger) (*http.Server, error) {
	id, err := vbcdx.LoadIdentity(lc.CertFile, lc.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("control-plane mode: %w", err)
	}
	keys := id.NewKeysClient(lc.ControlURL)
	fctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	fetchedAt := time.Now().Unix()
	jwks, err := keys.Fetch(fctx)
	cancel()
	if err != nil {
		// Start anyway: the first assertion fetches them.
		log.Warn("control-plane mode: the control plane's keys are not reachable yet", "control", lc.ControlURL.String(), "err", err)
	}
	ls := &http.Server{
		Addr:              lc.Addr,
		Handler:           srv.LinkHandler(vbcdx.NewVerifier("dispatch", jwks, fetchedAt), keys.Fetch),
		TLSConfig:         id.ServerTLS(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	ln, err := listen("tcp", lc.Addr)
	if err != nil {
		return nil, err
	}
	go func() { errc <- ls.ServeTLS(ln, "", "") }()
	// Push: offer each pending push delivery to the control
	// plane, on the same service certificate. Only in control-plane mode.
	go srv.RunPush(ctx, id.NewPointerClient(lc.ControlURL), pushInterval)
	log.Info("control-plane mode: link listening", "addr", lc.Addr, "control", lc.ControlURL.String())
	return ls, nil
}

// bootstrapStore is the slice of *store.Store the bootstrap path needs, so the
// lost-race branch below has a deterministic test.
type bootstrapStore interface {
	CountUsers(ctx context.Context) (int, error)
	CreateLocalUser(ctx context.Context, email, name, passwordHash string) (store.User, error)
}

// bootstrapAdmin creates the BOOTSTRAP_ADMIN_* account, but only into an
// empty database, so the variables are safe to leave set but do nothing
// after the first start.
func bootstrapAdmin(ctx context.Context, st bootstrapStore, b config.Bootstrap, log *slog.Logger) error {
	if b.Email == "" {
		return nil
	}
	n, err := st.CountUsers(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		log.Info("BOOTSTRAP_ADMIN_* ignored: users already exist; you can remove these variables")
		return nil
	}
	u, err := createLocalUser(ctx, st, b.Email, b.Name, b.Password)
	if errors.Is(err, store.ErrExists) {
		// Another instance won the concurrent first start (both saw an empty
		// database); the account it created is the one we wanted. The sentinel
		// must survive createLocalUser's wrapping for this branch to fire.
		log.Info("bootstrap account was created by another instance; starting")
		return nil
	}
	if err != nil {
		return fmt.Errorf("bootstrap account: %w", err)
	}
	log.Info("bootstrap account created; remove BOOTSTRAP_ADMIN_PASSWORD from the environment", "user", u.ID)
	return nil
}

func createLocalUser(ctx context.Context, st bootstrapStore, email, name, password string) (store.User, error) {
	email = server.NormalizeEmail(email)
	if err := checkEmail(email); err != nil {
		return store.User{}, err
	}
	if err := auth.ValidatePassword(password); err != nil {
		return store.User{}, err
	}
	hash := auth.HashPassword(password)
	if name == "" {
		name, _, _ = strings.Cut(email, "@")
	}
	u, err := st.CreateLocalUser(ctx, email, name, hash)
	if errors.Is(err, store.ErrExists) {
		// Keep the sentinel in the chain: bootstrapAdmin's lost-race branch
		// depends on errors.Is(err, store.ErrExists).
		return store.User{}, fmt.Errorf("a local account for %s already exists: %w", email, store.ErrExists)
	}
	return u, err
}

// checkEmail is the shape check for a local account's email. Its error
// never repeats the value.
func checkEmail(email string) error {
	if !strings.Contains(email, "@") || strings.ContainsAny(email, " \t\r\n") {
		return errors.New("the email address isn't valid: it needs an @ and no spaces")
	}
	return nil
}

func userCmd(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 || args[0] != "create" {
		return usageError{errors.New(synopsisOf("user create"))}
	}
	fs := flag.NewFlagSet("user create", flag.ContinueOnError)
	email := fs.String("email", "", "email address (required)")
	name := fs.String("name", "", "display name (defaults to the part before @)")
	fromStdin := fs.Bool("password-stdin", false, "read the password from standard input instead of prompting")
	if err := parseFlags(fs, args[1:], "user create"); err != nil {
		return err
	}
	if *email == "" {
		return usagef("--email is required; %s", synopsisOf("user create"))
	}
	// A malformed value is a usage error (2), found before anything is
	// opened: the email before the password is asked for, the password
	// before the database.
	if err := checkEmail(server.NormalizeEmail(*email)); err != nil {
		return usageError{fmt.Errorf("--email: %w", err)}
	}
	password, err := readPassword(stdin, stdout, *fromStdin)
	if err != nil {
		if errors.Is(err, errPasswordsDiffer) {
			return usageError{err}
		}
		return err
	}
	if err := auth.ValidatePassword(password); err != nil {
		return usageError{err}
	}

	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	u, err := createLocalUser(ctx, st, *email, *name, password)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "created %s (%s)\n", u.Email, u.ID)
	return nil
}

// seedIfEmpty loads the demo data when the database has no organizations.
func seedIfEmpty(ctx context.Context, st *store.Store, log *slog.Logger) error {
	n, err := st.CountOrgs(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		log.Info("SEED_DEMO_DATA is on but the database already has organizations; not seeding")
		return nil
	}
	rows, err := seed.Load(ctx, st, time.Now())
	if err != nil {
		return err
	}
	log.Info("loaded demo data", "rows", rows, "org", seed.DemoOrgID)
	return nil
}

func seedCmd(ctx context.Context, args []string, stdout io.Writer) error {
	if err := noArgs("seed", args); err != nil {
		return err
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	rows, err := seed.Load(ctx, st, time.Now())
	if err != nil {
		return err
	}
	if rows == 0 {
		fmt.Fprintln(stdout, "demo data already loaded; nothing to do")
		return nil
	}
	fmt.Fprintf(stdout, "loaded demo data: %d rows\n", rows)
	return nil
}

func healthcheck(ctx context.Context) error {
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080" // config.go's default
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	// A bad value is never repeated (it would be, in a DNS or parse error).
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return errors.New("LISTEN_ADDR must be host:port or :port")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", nil)
	if err != nil {
		return errors.New("LISTEN_ADDR doesn't make a URL") // the parse error would repeat it
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err // names host:port only: the shape was checked above
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz returned %s", res.Status)
	}
	return nil
}
