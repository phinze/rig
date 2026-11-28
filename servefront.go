package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The web window wants an https origin: Safari marks any other plain-http
// origin "Not Secure", and an installed web app wears that in its title bar.
// Tailscale serve gives one, a tailnet cert it fetches and renews itself, by
// terminating TLS and proxying to rig serve. But a proxied request's peer is
// tailscaled, not the person, so the whois gate can't see who's asking.
//
// So the front is a unix socket, mode 0600, that only tailscaled (root) and
// this user can open, and tailscale serve proxies to it. Tailscale serve
// replaces X-Forwarded-For with the caller's tailnet address on every request
// (its proxy strips whatever the client sent), so on this socket alone rig
// takes that address as the peer and puts it through the same gate and allow
// list as the tailnet listener. A process that can open the socket runs as
// this user already and could read everything serve guards.
//
// The front answers the window and nothing else. The radar's document and
// /v1/exec stay on the tailnet listener, where other hosts' rigs call them.

// serveFront listens on path and answers the window's routes there for
// tailscale serve, gating each request on the caller it forwards.
func serveFront(ctx context.Context, path string, h http.Handler, g *serveGate) (func(), error) {
	if len(path) >= maxSocketPath {
		return nil, fmt.Errorf("--front %s: a socket path must be under %d bytes", path, maxSocketPath)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Only a stale socket is cleared. Anything else at the path is someone
	// else's, and listening would fail on it anyway.
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(path)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	srv := &http.Server{
		Handler:           frontHandler(g, h),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() { _ = srv.Serve(ln) }()
	return func() {
		_ = srv.Close()
		_ = os.Remove(path)
	}, nil
}

// frontHandler admits a request that tailscale serve forwarded, as the caller
// it names. A request without one didn't come through tailscale serve, and is
// refused rather than taken as anyone.
func frontHandler(g *serveGate, h http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !windowRoute(r.URL.Path) && r.URL.Path != altPrefix && !strings.HasPrefix(r.URL.Path, altPrefix+"/") {
			http.NotFound(rw, r)
			return
		}
		ip := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Forwarded-For")))
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
			http.Error(rw, "the front socket takes requests from tailscale serve, which names its caller", http.StatusForbidden)
			return
		}
		id, err := g.check(r.Context(), net.JoinHostPort(ip.String(), "0"))
		if err != nil {
			http.Error(rw, err.Error(), http.StatusForbidden)
			return
		}
		// Tailscale serve sends Host: localhost to a socket and the page's own
		// host as X-Forwarded-Host. The window's same-origin check on writes
		// compares the page's Origin against Host, so Host has to be the
		// page's.
		host := r.Header.Get("X-Forwarded-Host")
		if host == "" {
			http.Error(rw, "the front socket needs X-Forwarded-Host from tailscale serve", http.StatusBadRequest)
			return
		}
		r.Host = host
		r = r.WithContext(context.WithValue(r.Context(), trustedPeerKey{}, id))
		h.ServeHTTP(rw, r)
	})
}
