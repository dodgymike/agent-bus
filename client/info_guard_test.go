package client

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestNoBusRequestBypassesPinnedTLSConfig is the NEGATIVE half of the pinning
// guards (invariant 11).
//
// guard_test.go proves the pin check exists and is paired. It cannot see a
// request that never goes near it: an http.Get, a second http.Client, a raw
// tls.Dial, or a Config.HTTPClient set from inside this package or the CLI each
// reach the bus over a connection that pinnedTLSConfig never configured. Those
// compile, connect, and pass every positive test, because the default verifier
// fails closed on a self-signed bus only until someone "fixes" that too.
//
// So this walks every NON-test file under client/ and cmd/agent-busctl/ (the
// code that ships) and requires that the only transport is the one
// newHTTPClient in client/transport.go builds, and that newHTTPClient still
// calls pinnedTLSConfig. The checker is a function over source text so the same
// test also runs it against fixtures of each bypass shape: a checker that is
// never seen rejecting anything proves nothing when it passes.
func TestNoBusRequestBypassesPinnedTLSConfig(t *testing.T) {
	t.Run("fixtures", func(t *testing.T) {
		for _, tc := range bypassFixtures {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				files := map[string][]byte{"transport.go": []byte(cleanTransportFixture)}
				for name, src := range tc.files {
					files[name] = []byte(src)
				}
				got, err := checkBusRequestBypass(files)
				if err != nil {
					t.Fatalf("checker: %v", err)
				}
				if tc.want == "" {
					if len(got) != 0 {
						t.Fatalf("clean fixture produced violations:\n%s", strings.Join(got, "\n"))
					}
					return
				}
				for _, v := range got {
					if strings.Contains(v, tc.want) {
						return
					}
				}
				t.Fatalf("fixture %s: no violation containing %q; got:\n%s", tc.name, tc.want, strings.Join(got, "\n"))
			})
		}
	})

	t.Run("tree", func(t *testing.T) {
		files := map[string][]byte{}
		walkGoFiles(t, false, func(path string, src []byte) {
			files[filepath.Clean(path)] = src
		})
		if _, ok := files["transport.go"]; !ok {
			t.Fatalf("transport.go was not scanned; the guard is looking in the wrong place")
		}
		got, err := checkBusRequestBypass(files)
		if err != nil {
			t.Fatalf("checker: %v", err)
		}
		for _, v := range got {
			t.Error(v)
		}
	})
}

// transportFile is the one file allowed to build an http.Client, relative to
// the client package directory.
const transportFile = "transport.go"

// transportFunc is the one function allowed to build it.
const transportFunc = "newHTTPClient"

// clientImportPath is this package's import path, used to find client.Config
// literals in the CLI.
const clientImportPath = "github.com/dodgymike/agent-bus/client"

// checkBusRequestBypass returns one message per violation across files, keyed
// by path (the client package's own files are bare names like "transport.go").
func checkBusRequestBypass(files map[string][]byte) ([]string, error) {
	var out []string
	var clientLits, transportLits, funcDecls int
	var callsPin bool

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, path := range paths {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, files[path], 0)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %v", path, err)
		}
		isTransport := filepath.Clean(path) == transportFile
		at := func(n ast.Node) string { return fset.Position(n.Pos()).String() }
		bad := func(n ast.Node, msg string) { out = append(out, at(n)+": "+msg) }

		pkgOf := map[string]string{} // local name -> import path
		clientLocal := ""            // local name of the client package, in a file that imports it
		for _, imp := range f.Imports {
			ip, _ := strconv.Unquote(imp.Path.Value)
			switch ip {
			case "net/http/httptest", "net/http/httputil":
				// Both build their own transports (httptest.Server.Client,
				// httputil.ReverseProxy's DefaultTransport fallback), and
				// neither belongs in code that ships.
				bad(imp, "imports "+ip+": it builds its own http transport, which does not use pinnedTLSConfig; it is for tests only")
				continue
			case clientImportPath:
				clientLocal = "client"
				if imp.Name != nil {
					clientLocal = imp.Name.Name
				}
				continue
			}
			if ip != "net/http" && ip != "crypto/tls" && ip != "net" {
				continue
			}
			local := filepath.Base(ip)
			if imp.Name != nil {
				local = imp.Name.Name
			}
			if local == "." || local == "_" {
				bad(imp, "dot or blank import of "+ip+": its identifiers become unqualified and this guard cannot see a bypass made through them; import it by name")
				continue
			}
			pkgOf[local] = ip
		}
		// sel reports the import path and name of pkg.Name, if pkg is one of
		// the three watched imports.
		sel := func(e ast.Expr) (string, string, bool) {
			s, ok := e.(*ast.SelectorExpr)
			if !ok {
				return "", "", false
			}
			id, ok := s.X.(*ast.Ident)
			if !ok {
				return "", "", false
			}
			ip, ok := pkgOf[id.Name]
			return ip, s.Sel.Name, ok
		}
		// transportType reports "http.Client" or "http.Transport" when e names
		// one of them directly.
		transportType := func(e ast.Expr) (string, bool) {
			ip, name, ok := sel(e)
			if ok && ip == "net/http" && (name == "Client" || name == "Transport") {
				return "http." + name, true
			}
			return "", false
		}
		// heldByValue returns the http.Client/Transport types reachable from e
		// WITHOUT a pointer: through arrays, slices, maps and inline structs. A
		// zero value at any of those positions is a usable client on the
		// default transport. A pointer, func, chan or interface holds no value
		// of its own, so the walk stops there.
		var heldByValue func(e ast.Expr) []string
		heldByValue = func(e ast.Expr) []string {
			if name, ok := transportType(e); ok {
				return []string{name}
			}
			switch t := e.(type) {
			case *ast.ParenExpr:
				return heldByValue(t.X)
			case *ast.ArrayType:
				return heldByValue(t.Elt)
			case *ast.MapType:
				return append(heldByValue(t.Key), heldByValue(t.Value)...)
			case *ast.StructType:
				var got []string
				for _, fld := range t.Fields.List {
					got = append(got, heldByValue(fld.Type)...)
				}
				return got
			}
			return nil
		}
		// nestedHeld is heldByValue minus the case where e IS the type: that
		// case is a direct construction, reported by constructed() with its
		// own message and its newHTTPClient exemption.
		nestedHeld := func(n ast.Node, e ast.Expr) {
			if _, direct := transportType(e); direct {
				return
			}
			for _, name := range heldByValue(e) {
				bad(n, "holds an "+name+" by value inside a container type: its zero value is a usable client on the default transport, which does not use pinnedTLSConfig")
			}
		}
		// isConfigType reports whether e names client.Config: the bare
		// identifier inside package client, or <client import>.Config in a
		// file that imports it.
		isConfigType := func(e ast.Expr) bool {
			if id, ok := e.(*ast.Ident); ok {
				return f.Name.Name == "client" && id.Name == "Config"
			}
			if s, ok := e.(*ast.SelectorExpr); ok {
				if id, ok := s.X.(*ast.Ident); ok {
					return clientLocal != "" && id.Name == clientLocal && s.Sel.Name == "Config"
				}
			}
			return false
		}

		inspect := func(fn string, root ast.Node) {
			inTransport := isTransport && fn == transportFunc
			constructed := func(n ast.Node, typ ast.Expr) {
				ip, name, ok := sel(typ)
				if !ok {
					return
				}
				switch {
				case ip == "net/http" && (name == "Client" || name == "Transport"):
					if !inTransport {
						bad(n, "constructs http."+name+" outside "+transportFunc+" in client/"+transportFile+": a transport built anywhere else does not use pinnedTLSConfig, so it either trusts nothing (self-signed bus) or is one edit away from trusting anything")
						return
					}
					if name == "Client" {
						clientLits++
					} else {
						transportLits++
					}
				case ip == "crypto/tls" && name == "Dialer":
					bad(n, "constructs tls.Dialer: a raw TLS dial bypasses the pinned http transport; every bus request goes through Client.do")
				case ip == "net" && name == "Dialer" && !inTransport:
					bad(n, "constructs net.Dialer outside "+transportFunc+": a raw socket to the bus bypasses the pinned TLS configuration")
				}
			}
			ast.Inspect(root, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.FuncDecl:
					if x.Name.Name == transportFunc && x.Recv == nil {
						funcDecls++
						if !isTransport {
							bad(x, transportFunc+" defined outside client/"+transportFile+": the guard trusts only the one in that file")
						}
					}
				case *ast.SelectorExpr:
					ip, name, ok := sel(x)
					if !ok {
						break
					}
					switch ip {
					case "net/http":
						switch name {
						case "DefaultClient", "DefaultTransport", "Get", "Post", "PostForm", "Head":
							bad(x, "uses http."+name+": the default client has no pin and no client certificate, so a request through it is not the pinned mTLS connection invariant 11 requires")
						}
					case "crypto/tls":
						switch name {
						case "Dial", "DialWithDialer", "Client":
							bad(x, "uses tls."+name+": a raw TLS connection bypasses pinnedTLSConfig; every bus request goes through Client.do")
						}
					case "net":
						switch name {
						case "Dial", "DialTimeout", "DialTCP":
							bad(x, "uses net."+name+": a raw socket to the bus bypasses the pinned TLS configuration")
						}
					}
				case *ast.TypeSpec:
					// `type hc = http.Client` (or `type hc http.Client`) makes
					// every later construction a bare identifier, invisible to
					// the selector checks; the same for client.Config and the
					// HTTPClient checks.
					if ip, name, ok := sel(x.Type); ok &&
						((ip == "net/http" && (name == "Client" || name == "Transport")) ||
							((ip == "crypto/tls" || ip == "net") && name == "Dialer")) {
						bad(x, "declares a type from "+filepath.Base(ip)+"."+name+": a construction of the new type is a bare identifier this guard cannot follow; use the stdlib type by name")
					}
					if isConfigType(x.Type) {
						bad(x, "declares a type from client.Config: literals of the new type could set HTTPClient where this guard does not look; use client.Config by name")
					}
				case *ast.Field:
					// Struct fields, parameters and named results. A named
					// result of type http.Client is a zero client the
					// function can use without any construction expression.
					if name, ok := transportType(x.Type); ok {
						bad(x, "holds an "+name+" by value: its zero value is a usable client on the default transport, which does not use pinnedTLSConfig; hold a pointer to the one newHTTPClient builds")
					} else {
						nestedHeld(x, x.Type)
					}
				case *ast.CompositeLit:
					constructed(x, x.Type)
					if x.Type != nil {
						nestedHeld(x, x.Type)
					}
					if isConfigType(x.Type) {
						for _, el := range x.Elts {
							if _, keyed := el.(*ast.KeyValueExpr); !keyed {
								bad(x, "unkeyed Config literal: a positional element can set HTTPClient with no key for this guard to see; name every field")
								break
							}
						}
					}
					for _, el := range x.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "HTTPClient" {
								bad(kv, "sets HTTPClient: Config.HTTPClient replaces the pinned transport entirely; it is for embedders only and nothing in client/ or the CLI may set it")
							}
						}
					}
				case *ast.CallExpr:
					if id, ok := x.Fun.(*ast.Ident); ok && (id.Name == "new" || id.Name == "make") && len(x.Args) >= 1 {
						if id.Name == "new" {
							constructed(x, x.Args[0])
						}
						nestedHeld(x, x.Args[0])
					}
					if inTransport {
						if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "pinnedTLSConfig" {
							callsPin = true
						}
					}
				case *ast.ValueSpec:
					// var hc http.Client is a usable client on the default
					// transport; treat it as a construction.
					if x.Type != nil {
						constructed(x, x.Type)
						nestedHeld(x, x.Type)
					}
				case *ast.AssignStmt:
					for _, lhs := range x.Lhs {
						if s, ok := lhs.(*ast.SelectorExpr); ok && s.Sel.Name == "HTTPClient" {
							bad(x, "assigns .HTTPClient: Config.HTTPClient replaces the pinned transport entirely; it is for embedders only and nothing in client/ or the CLI may set it")
						}
					}
				}
				return true
			})
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil {
				inspect(fd.Name.Name, fd)
				continue
			}
			inspect("", d)
		}
	}

	if funcDecls == 0 {
		out = append(out, transportFunc+" not found in client/"+transportFile+": the pinned transport was deleted or moved, so this guard cannot vouch for it")
	} else if !callsPin {
		out = append(out, transportFunc+" in client/"+transportFile+" does not call pinnedTLSConfig: pinning is no longer applied to the only transport")
	}
	if funcDecls > 0 && (clientLits != 1 || transportLits != 1) {
		out = append(out, fmt.Sprintf("%s builds %d http.Client and %d http.Transport, want exactly one of each", transportFunc, clientLits, transportLits))
	}
	return out, nil
}

// cleanTransportFixture is the minimum shape of client/transport.go the guard
// accepts.
const cleanTransportFixture = `package client

import (
	"crypto/tls"
	"net"
	"net/http"
)

func newHTTPClient(pins BusPinSet, cert *tls.Certificate) HTTPDoer {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if !pins.IsEmpty() {
		cfg = pinnedTLSConfig(pins, cert)
	}
	return &http.Client{Transport: &http.Transport{
		DialContext:     (&net.Dialer{}).DialContext,
		TLSClientConfig: cfg,
	}}
}
`

var bypassFixtures = []struct {
	name  string
	files map[string]string
	want  string // substring of the expected violation; "" means none
}{
	{"clean", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\nfunc f() string { return http.MethodGet }\n"}, ""},
	{"http.Get", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\nfunc f() { http.Get(\"https://bus\") }\n"}, "uses http.Get"},
	{"aliased DefaultClient", map[string]string{"other.go": "package client\n\nimport h \"net/http\"\n\nfunc f() { h.DefaultClient.Do(nil) }\n"}, "uses http.DefaultClient"},
	{"dot import", map[string]string{"other.go": "package client\n\nimport . \"net/http\"\n\nfunc f() { Get(\"x\") }\n"}, "dot or blank import of net/http"},
	{"http.Client elsewhere", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\nfunc f() *http.Client { return &http.Client{} }\n"}, "constructs http.Client outside newHTTPClient"},
	{"http.Transport elsewhere", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\nfunc f() http.RoundTripper { return &http.Transport{} }\n"}, "constructs http.Transport outside newHTTPClient"},
	{"new(http.Client)", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\nfunc f() *http.Client { return new(http.Client) }\n"}, "constructs http.Client outside newHTTPClient"},
	{"var http.Client", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\nvar hc http.Client\n"}, "constructs http.Client outside newHTTPClient"},
	{"tls.Dial", map[string]string{"other.go": "package client\n\nimport \"crypto/tls\"\n\nfunc f() { tls.Dial(\"tcp\", \"bus:443\", nil) }\n"}, "uses tls.Dial"},
	{"tls.Dialer", map[string]string{"other.go": "package client\n\nimport \"crypto/tls\"\n\nvar d = &tls.Dialer{}\n"}, "constructs tls.Dialer"},
	{"net.Dial", map[string]string{"other.go": "package client\n\nimport \"net\"\n\nfunc f() { net.Dial(\"tcp\", \"bus:443\") }\n"}, "uses net.Dial"},
	{"net.Dialer elsewhere", map[string]string{"other.go": "package client\n\nimport \"net\"\n\nvar d = net.Dialer{}\n"}, "constructs net.Dialer outside newHTTPClient"},
	{"assign HTTPClient", map[string]string{"other.go": "package client\n\nfunc f(cfg *Config, x HTTPDoer) { cfg.HTTPClient = x }\n"}, "assigns .HTTPClient"},
	{"HTTPClient key", map[string]string{"other.go": "package client\n\nfunc f(x HTTPDoer) Config { return Config{HTTPClient: x} }\n"}, "sets HTTPClient"},
	{"second newHTTPClient", map[string]string{"../cmd/agent-busctl/x.go": "package main\n\nimport \"net/http\"\n\nfunc newHTTPClient() *http.Client { return &http.Client{} }\n"}, "newHTTPClient defined outside client/transport.go"},
	{"newHTTPClient without pinnedTLSConfig", map[string]string{"transport.go": strings.Replace(cleanTransportFixture, "cfg = pinnedTLSConfig(pins, cert)", "_ = cert", 1)}, "does not call pinnedTLSConfig"},
	{"newHTTPClient deleted", map[string]string{"transport.go": "package client\n"}, "newHTTPClient not found"},
	{"two clients in newHTTPClient", map[string]string{"transport.go": strings.Replace(cleanTransportFixture, "return &http.Client{", "_ = &http.Client{}\n\treturn &http.Client{", 1)}, "builds 2 http.Client"},
	// A type alias or defined type turns http.Client into a bare identifier,
	// which the selector-based checks above cannot see at the construction site.
	{"type alias of http.Client", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\ntype hc = http.Client\n\nfunc f() *hc { return &hc{} }\n"}, "declares a type from http.Client"},
	{"defined type of http.Transport", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\ntype rt http.Transport\n"}, "declares a type from http.Transport"},
	// A zero http.Client held by value is a usable client on the default
	// transport, whether it sits in a struct, a slice or a map.
	{"struct field http.Client", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\ntype holder struct{ http.Client }\n\nfunc f() holder { return holder{} }\n"}, "holds an http.Client by value"},
	{"slice of http.Client", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\nfunc f() { c := make([]http.Client, 1); _ = c }\n"}, "holds an http.Client by value"},
	{"map of http.Transport", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\nvar m map[string]http.Transport\n"}, "holds an http.Transport by value"},
	{"named result http.Client", map[string]string{"other.go": "package client\n\nimport \"net/http\"\n\nfunc f() (c http.Client) { return }\n"}, "holds an http.Client by value"},
	// httptest and httputil build their own transports.
	{"httptest import", map[string]string{"../cmd/agent-busctl/x.go": "package main\n\nimport \"net/http/httptest\"\n\nfunc f() { _ = httptest.NewServer(nil).Client() }\n"}, "imports net/http/httptest"},
	{"httputil import", map[string]string{"other.go": "package client\n\nimport \"net/http/httputil\"\n\nvar p = &httputil.ReverseProxy{}\n"}, "imports net/http/httputil"},
	// An unkeyed Config literal sets HTTPClient by position, with no key for
	// the HTTPClient check to see.
	{"positional Config in client", map[string]string{"other.go": "package client\n\nfunc f(x HTTPDoer) Config { return Config{\"\", \"\", x} }\n"}, "unkeyed Config literal"},
	{"positional client.Config in CLI", map[string]string{"../cmd/agent-busctl/x.go": "package main\n\nimport c \"github.com/dodgymike/agent-bus/client\"\n\nvar cfg = c.Config{\"\", \"\", nil}\n"}, "unkeyed Config literal"},
	{"alias of client.Config", map[string]string{"../cmd/agent-busctl/x.go": "package main\n\nimport \"github.com/dodgymike/agent-bus/client\"\n\ntype cfg = client.Config\n"}, "declares a type from client.Config"},
	{"defined type of Config in client", map[string]string{"other.go": "package client\n\ntype cfg Config\n"}, "declares a type from client.Config"},
	{"keyed Config is fine", map[string]string{"../cmd/agent-busctl/x.go": "package main\n\nimport \"github.com/dodgymike/agent-bus/client\"\n\nvar cfg = client.Config{BusURL: \"https://bus\"}\n\nvar p *client.Config\n"}, ""},
}
