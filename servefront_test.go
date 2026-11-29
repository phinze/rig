package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The front socket stands in for tailscale serve's proxy: each request names
// its caller in X-Forwarded-For, and the gate judges that caller exactly as
// it would a direct tailnet peer.
func TestFrontSocketGatesOnTheForwardedCaller(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "rig-front-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "front.sock")

	var asked []string
	g := newServeGate([]string{"me@github"}, func(_ context.Context, ip string) (whoisIdentity, error) {
		asked = append(asked, ip)
		switch ip {
		case "100.64.0.5":
			return whoisIdentity{Login: "me@github", Node: "laptop"}, nil
		case "100.64.0.9":
			return whoisIdentity{Login: "them@github", Node: "theirs"}, nil
		}
		return whoisIdentity{}, errors.New("unknown peer")
	}, false)
	web := newServeWeb("")
	h := http.NewServeMux()
	web.mount(h, g)
	h.HandleFunc("POST /v1/exec", func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusTeapot) })

	closeFront, err := serveFront(context.Background(), sock, h, g)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFront()
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the socket is the owner's alone: %v %v", fi.Mode(), err)
	}

	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
	}}
	const page = "rig.example.ts.net"
	do := func(method, path, xff string, hdr map[string]string) int {
		t.Helper()
		var body *strings.Reader
		if method == "POST" {
			body = strings.NewReader(`{}`)
		} else {
			body = strings.NewReader("")
		}
		// Host is what tailscale serve sends a socket; the page's own host
		// rides in X-Forwarded-Host.
		req, _ := http.NewRequest(method, "http://localhost"+path, body)
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		req.Header.Set("X-Forwarded-Host", page)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if code := do("GET", "/v1/sibling", "", nil); code != http.StatusForbidden {
		t.Fatalf("no forwarded caller: got %d", code)
	}
	if code := do("GET", "/v1/sibling", "127.0.0.1", nil); code != http.StatusForbidden {
		t.Fatalf("a loopback caller isn't a tailnet one: got %d", code)
	}
	if code := do("GET", "/v1/sibling", "100.64.0.5, 100.64.0.9", nil); code != http.StatusForbidden {
		t.Fatalf("a list isn't one caller: got %d", code)
	}
	if code := do("GET", "/v1/sibling", "100.64.0.9", nil); code != http.StatusForbidden {
		t.Fatalf("a caller off the allow list: got %d", code)
	}
	if code := do("GET", "/v1/sibling", "100.64.0.5", nil); code != http.StatusOK {
		t.Fatalf("an allowed caller: got %d", code)
	}
	if code := do("GET", "/apple-touch-icon.png", "100.64.0.5", nil); code != http.StatusOK {
		t.Fatalf("the installed app's icon passes the front: got %d", code)
	}
	if code := do("POST", "/v1/exec", "100.64.0.5", nil); code != http.StatusNotFound {
		t.Fatalf("only the window's routes pass the front: got %d", code)
	}
	if code := do("GET", "/v1/board", "100.64.0.5", nil); code != http.StatusNotFound {
		t.Fatalf("the radar's document stays on the tailnet listener: got %d", code)
	}

	// A write from the page passes the same-origin check, since Host is
	// restored from X-Forwarded-Host; one from another site doesn't.
	json := map[string]string{"Content-Type": "application/json", "Origin": "https://" + page}
	if code := do("POST", "/v1/comments/nope/send", "100.64.0.5", json); code == http.StatusForbidden {
		t.Fatal("a same-origin write through the front was refused")
	}
	json["Origin"] = "https://elsewhere.example"
	if code := do("POST", "/v1/comments/nope/send", "100.64.0.5", json); code != http.StatusForbidden {
		t.Fatalf("a cross-origin write through the front: got %d", code)
	}

	for _, ip := range asked {
		if ip != "100.64.0.5" && ip != "100.64.0.9" {
			t.Fatalf("whois was asked about %q, not a forwarded caller", ip)
		}
	}
}
