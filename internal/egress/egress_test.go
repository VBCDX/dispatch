package egress

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// dialers lists, per import path, the identifiers whose use opens (or
// builds something that opens) an outbound connection: HTTP, raw TCP/UDP
// and TLS dialers, name lookups and address resolution, raw sockets,
// proxies, mail and RPC clients, any way to start a subprocess (a curl
// shell-out), textproto, and the database drivers.
var dialers = map[string][]string{
	"net/http":                          {"Client", "Transport", "DefaultClient", "DefaultTransport", "Get", "Head", "Post", "PostForm", "NewRequest", "NewRequestWithContext"},
	"net/http/httputil":                 {"ReverseProxy", "NewSingleHostReverseProxy"},
	"net":                               {"Dial", "DialTimeout", "Dialer", "DialTCP", "DialUDP", "DialIP", "DialUnix", "ListenPacket", "ListenUDP", "ListenIP", "ListenMulticastUDP", "ListenConfig", "LookupHost", "LookupIP", "LookupAddr", "LookupCNAME", "LookupMX", "LookupNS", "LookupTXT", "LookupSRV", "LookupPort", "LookupNetIP", "ResolveTCPAddr", "ResolveUDPAddr", "ResolveIPAddr", "Resolver", "DefaultResolver"},
	"crypto/tls":                        {"Dial", "DialWithDialer", "Dialer"},
	"net/textproto":                     {"Dial"},
	"syscall":                           {"Socket", "Connect", "Sendto", "Sendmsg", "ForkExec", "Exec"},
	"golang.org/x/sys/unix":             {"Socket", "Connect", "Sendto", "Sendmsg"},
	"golang.org/x/net/proxy":            {"Dial", "FromURL", "SOCKS5", "FromEnvironment", "FromEnvironmentUsing"},
	"net/smtp":                          {"Dial", "SendMail", "NewClient"},
	"net/rpc":                           {"Dial", "DialHTTP", "DialHTTPPath"},
	"os/exec":                           {"Command", "CommandContext", "Cmd"},
	"os":                                {"StartProcess"},
	"database/sql":                      {"Open", "OpenDB"},
	"github.com/jackc/pgx/v5":           {"Connect", "ConnectConfig"},
	"github.com/jackc/pgx/v5/pgconn":    {"Connect", "ConnectConfig"},
	"github.com/jackc/pgx/v5/pgxpool":   {"New", "NewWithConfig"},
	"github.com/jackc/pgx/v5/stdlib":    {"OpenDB", "GetConnector"},
	"github.com/coder/websocket":        {"Dial"},
	"github.com/coreos/go-oidc/v3/oidc": {"NewProvider", "NewRemoteKeySet"},
	"golang.org/x/oauth2":               {"Config", "NewClient"},
	"github.com/nats-io/nats.go":        {"Connect", "GetDefaultOptions", "Options"},
}

// allowed is every non-test file that may use a dialer, and why. pinned
// names, per file, the exact dialer identifiers it may use: a file named
// here that starts using one more is a new outbound call just like a file
// that is not named at all.
var allowed = map[string]string{
	"internal/vbcdx/link.go":         "the control-plane link: the key set, over mTLS, no redirects",
	"internal/vbcdx/pointers.go":     "the control-plane link: push pointer offers, over the same client",
	"internal/store/store.go":        "the database: Postgres at DATABASE_URL (outbound, to the operator's own database), or a local SQLite file",
	"internal/auth/oidc.go":          "standalone sign-in to the configured identity provider (off in control-plane mode)",
	"internal/bus/bus.go":            "the embedded NATS server, connected in process (no socket)",
	"cmd/dispatch/main.go":           "the healthcheck subcommand, to this host's own listener",
	"internal/agentclient/client.go": "the agent-side client (dispatch agent): runs in the agent's environment, not the server",
}

var pinned = map[string][]string{
	"internal/vbcdx/link.go":         {"net/http.Client", "net/http.NewRequestWithContext", "net/http.Transport"},
	"internal/vbcdx/pointers.go":     {"net/http.Client", "net/http.NewRequestWithContext"},
	"internal/store/store.go":        {"database/sql.Open"},
	"internal/auth/oidc.go":          {"github.com/coreos/go-oidc/v3/oidc.NewProvider", "golang.org/x/oauth2.Config", "net/http.Client"},
	"internal/bus/bus.go":            {"github.com/nats-io/nats.go.Connect"},
	"cmd/dispatch/main.go":           {"net/http.DefaultClient", "net/http.NewRequestWithContext"},
	"internal/agentclient/client.go": {"github.com/coder/websocket.Dial"},
}

// uses returns the dialer identifiers a Go source file uses, as
// "importpath.Name".
func uses(t *testing.T, fset *token.FileSet, name string, src any) []string {
	t.Helper()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	local := map[string]string{} // local package name → import path
	var out []string
	for _, im := range f.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		if _, ok := dialers[p]; !ok {
			continue
		}
		if im.Name != nil && im.Name.Name == "." {
			// A dot import puts the whole package in scope, so no selector
			// names it and the scan below cannot see a call through it.
			// Refuse the shape rather than try to name the call.
			out = append(out, p+".*")
			continue
		}
		n := p[strings.LastIndex(p, "/")+1:]
		switch {
		case im.Name != nil:
			n = im.Name.Name
		case p == "github.com/coreos/go-oidc/v3/oidc":
			n = "oidc"
		case p == "github.com/nats-io/nats.go":
			n = "nats"
		case p == "github.com/jackc/pgx/v5":
			n = "pgx"
		}
		local[n] = p
	}
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		if p, ok := local[id.Name]; ok && slices.Contains(dialers[p], sel.Sel.Name) {
			out = append(out, p+"."+sel.Sel.Name)
		}
		return true
	})
	return out
}

func TestOnlyTheNamedFilesOpenOutboundConnections(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	used := map[string]bool{}
	for _, dir := range []string{"cmd", "internal", "web"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			// Test helpers: fake servers for tests, never linked into the
			// binary. Named exactly, so a production package cannot hide
			// itself behind a directory whose name merely contains these.
			if strings.HasPrefix(rel, "internal/auth/oidctest/") || strings.HasPrefix(rel, "internal/store/storetest/") {
				return nil
			}
			u := uses(t, fset, path, nil)
			if len(u) == 0 {
				return nil
			}
			if _, ok := allowed[rel]; !ok {
				t.Errorf("%s opens an outbound connection (%s): the server's only outbound calls are the control-plane link and its database; argue any other in allowed", rel, strings.Join(u, ", "))
				return nil
			}
			for _, id := range u {
				if !slices.Contains(pinned[rel], id) {
					t.Errorf("%s now uses %s, which its pin does not allow (%s): a new outbound call needs its own argument in allowed and pinned", rel, id, strings.Join(pinned[rel], ", "))
				}
			}
			used[rel] = true
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for f := range allowed {
		if !used[f] {
			t.Errorf("allowed names %s, which no longer opens a connection: remove it", f)
		}
	}
}

// The detector itself: each dialer shape is found, under a renamed import
// too, and a file without one is clean.
func TestUsesFindsEachDialerShape(t *testing.T) {
	cases := []struct {
		name, src string
		want      []string
	}{
		{"client", "package p\nimport \"net/http\"\nvar c = &http.Client{}", []string{"net/http.Client"}},
		{"post", "package p\nimport \"net/http\"\nfunc f() { http.Post(\"\", \"\", nil) }", []string{"net/http.Post"}},
		{"renamed", "package p\nimport h \"net/http\"\nfunc f() { h.Get(\"\") }", []string{"net/http.Get"}},
		{"dot import", "package p\nimport . \"net/http\"\nvar _ = Client{}", []string{"net/http.*"}},
		{"net dial", "package p\nimport \"net\"\nfunc f() { net.Dial(\"tcp\", \"\") }", []string{"net.Dial"}},
		{"tls dial", "package p\nimport \"crypto/tls\"\nfunc f() { tls.Dial(\"tcp\", \"\", nil) }", []string{"crypto/tls.Dial"}},
		{"websocket", "package p\nimport \"github.com/coder/websocket\"\nfunc f() { websocket.Dial(nil, \"\", nil) }", []string{"github.com/coder/websocket.Dial"}},
		{"oidc", "package p\nimport \"github.com/coreos/go-oidc/v3/oidc\"\nfunc f() { oidc.NewProvider(nil, \"\") }", []string{"github.com/coreos/go-oidc/v3/oidc.NewProvider"}},
		{"nats", "package p\nimport \"github.com/nats-io/nats.go\"\nfunc f() { nats.Connect(\"\") }", []string{"github.com/nats-io/nats.go.Connect"}},
		{"nats options", "package p\nimport \"github.com/nats-io/nats.go\"\nfunc f() { nats.GetDefaultOptions() }", []string{"github.com/nats-io/nats.go.GetDefaultOptions"}},
		{"reverse proxy", "package p\nimport \"net/http/httputil\"\nvar _ = httputil.NewSingleHostReverseProxy(nil)", []string{"net/http/httputil.NewSingleHostReverseProxy"}},
		{"dns lookup", "package p\nimport \"net\"\nfunc f() { net.LookupHost(\"example.com\") }", []string{"net.LookupHost"}},
		{"resolver", "package p\nimport \"net\"\nvar r = &net.Resolver{}", []string{"net.Resolver"}},
		{"udp", "package p\nimport \"net\"\nfunc f() { net.ListenPacket(\"udp\", \":0\") }", []string{"net.ListenPacket"}},
		{"udp listen config", "package p\nimport \"net\"\nvar c = &net.ListenConfig{}", []string{"net.ListenConfig"}},
		{"resolve udp", "package p\nimport \"net\"\nfunc f() { net.ResolveUDPAddr(\"udp\", \"\") }", []string{"net.ResolveUDPAddr"}},
		{"raw socket", "package p\nimport \"syscall\"\nfunc f() { syscall.Socket(2, 1, 0) }", []string{"syscall.Socket"}},
		{"fork exec", "package p\nimport \"syscall\"\nfunc f() { syscall.ForkExec(\"\", nil, nil) }", []string{"syscall.ForkExec"}},
		{"unix connect", "package p\nimport \"golang.org/x/sys/unix\"\nfunc f() { unix.Connect(0, nil) }", []string{"golang.org/x/sys/unix.Connect"}},
		{"proxy", "package p\nimport \"golang.org/x/net/proxy\"\nfunc f() { proxy.SOCKS5(\"tcp\", \"\", nil, nil) }", []string{"golang.org/x/net/proxy.SOCKS5"}},
		{"smtp", "package p\nimport \"net/smtp\"\nfunc f() { smtp.SendMail(\"\", nil, \"\", nil, nil) }", []string{"net/smtp.SendMail"}},
		{"rpc", "package p\nimport \"net/rpc\"\nfunc f() { rpc.DialHTTP(\"tcp\", \"\") }", []string{"net/rpc.DialHTTP"}},
		{"textproto", "package p\nimport \"net/textproto\"\nfunc f() { textproto.Dial(\"tcp\", \"\") }", []string{"net/textproto.Dial"}},
		{"subprocess", "package p\nimport \"os/exec\"\nfunc f() { exec.Command(\"curl\", \"https://example.com\") }", []string{"os/exec.Command"}},
		{"subprocess struct", "package p\nimport \"os/exec\"\nfunc f() { c := &exec.Cmd{}; _ = c.Start() }", []string{"os/exec.Cmd"}},
		{"start process", "package p\nimport \"os\"\nfunc f() { os.StartProcess(\"\", nil, nil) }", []string{"os.StartProcess"}},
		{"database", "package p\nimport \"database/sql\"\nfunc f() { sql.Open(\"pgx\", \"\") }", []string{"database/sql.Open"}},
		{"pgx", "package p\nimport \"github.com/jackc/pgx/v5\"\nfunc f() { pgx.Connect(nil, \"\") }", []string{"github.com/jackc/pgx/v5.Connect"}},
		{"pgxpool", "package p\nimport \"github.com/jackc/pgx/v5/pgxpool\"\nfunc f() { pgxpool.New(nil, \"\") }", []string{"github.com/jackc/pgx/v5/pgxpool.New"}},
		{"pgx stdlib", "package p\nimport \"github.com/jackc/pgx/v5/stdlib\"\nfunc f() { stdlib.OpenDB(nil) }", []string{"github.com/jackc/pgx/v5/stdlib.OpenDB"}},
		{"signals only", "package p\nimport \"syscall\"\nvar s = syscall.SIGTERM", nil},
		{"server only", "package p\nimport \"net/http\"\nfunc f(w http.ResponseWriter) { http.Error(w, \"\", 500) }", nil},
		{"same name, other package", "package p\nimport \"example.com/http\"\nfunc f() { http.Post() }", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := uses(t, token.NewFileSet(), c.name+".go", c.src)
			if !slices.Equal(got, c.want) {
				t.Errorf("uses = %v, want %v", got, c.want)
			}
		})
	}
}
