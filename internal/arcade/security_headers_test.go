package arcade

import (
	"context"
	"crypto/sha256"
	gotls "crypto/tls"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

const frontendDir = "../../cmd/teploy-arcade/frontend"

// Security audit 2026-12, A-2: every response carries the anti-framing,
// content-type, referrer and CSP headers, whatever the handler does.
func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	h := securityHeaders(contentSecurityPolicy(fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<script>var boot=1;</script>")}}))(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTeapot)
		}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/x", nil))
	hdr := rec.Header()
	for name, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
		"X-Frame-Options":        "DENY",
	} {
		if got := hdr.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	csp := hdr.Get("Content-Security-Policy")
	for _, want := range []string{
		"default-src 'self'",
		"style-src 'self' 'unsafe-inline'",
		"img-src 'self' data: " + avatarSource,
		"connect-src 'self'",
		"object-src 'none'",
		"base-uri 'self'",
		"form-action 'self'",
		"frame-ancestors 'none'",
	} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP lacks %q: %s", want, csp)
		}
	}
	if rec.Code != http.StatusTeapot || hdr.Get("Content-Type") != "application/json" {
		t.Fatalf("the handler's own response was altered: %d %s", rec.Code, hdr.Get("Content-Type"))
	}
}

// The inline script hash is the browser's: sha256 over the exact bytes
// between <script> and </script>. External scripts get no hash.
func TestInlineScriptHashIsTheBrowserHash(t *testing.T) {
	page := `<html><head><script>var boot=1;</script>
<script src="app.js"></script><SCRIPT type="text/javascript">var two = "2";</SCRIPT></head></html>`
	got := inlineScriptHashes([]byte(page))
	want := func(body string) string {
		sum := sha256.Sum256([]byte(body))
		return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	if len(got) != 2 || got[0] != want("var boot=1;") || got[1] != want(`var two = "2";`) {
		t.Fatalf("hashes = %v", got)
	}
	csp := contentSecurityPolicy(fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte(page)}})
	for _, h := range got {
		if !strings.Contains(csp, h) {
			t.Errorf("CSP lacks %s: %s", h, csp)
		}
	}
	// The directive is still 'self' plus hashes: no wildcard, no unsafe-inline
	// for scripts.
	if !strings.HasPrefix(csp, "default-src 'self'; script-src 'self' 'sha256-") {
		t.Fatalf("script-src = %q", csp)
	}
	if strings.Contains(csp, "unsafe-eval") || strings.Contains(csp, "*") {
		t.Fatalf("a wildcard or unsafe-eval slipped into the policy: %s", csp)
	}
}

// An unreadable page leaves the policy strict; the hash is simply absent.
func TestContentSecurityPolicyWithoutAPageStaysStrict(t *testing.T) {
	csp := contentSecurityPolicy(nil)
	if !strings.Contains(csp, "script-src 'self';") || strings.Contains(csp, "sha256-") {
		t.Fatalf("nil FS policy = %q", csp)
	}
	csp = contentSecurityPolicy(fstest.MapFS{})
	if strings.Contains(csp, "sha256-") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("policy without index.html = %q", csp)
	}
}

// The policy is only as good as its fit with the frontend. These read the
// shipped sources so a later edit that breaks the fit fails here, naming the
// reason, rather than in a browser with a refused request.
func TestFrontendFitsTheContentSecurityPolicy(t *testing.T) {
	index, err := os.ReadFile(filepath.Join(frontendDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	appJS, err := os.ReadFile(filepath.Join(frontendDir, "app.js"))
	if err != nil {
		t.Fatal(err)
	}

	// Exactly one inline script, and the CSP hashes it.
	if n := strings.Count(strings.ToLower(string(index)), "<script"); n != 1+strings.Count(strings.ToLower(string(index)), "<script src=") {
		t.Fatalf("index.html has %d <script tags beyond its external scripts; every inline one needs its hash in the CSP", n-strings.Count(strings.ToLower(string(index)), "<script src="))
	}
	csp := contentSecurityPolicy(os.DirFS(frontendDir))
	for _, h := range inlineScriptHashes(index) {
		if !strings.Contains(csp, h) {
			t.Errorf("the policy does not vouch for index.html's inline script: %s", h)
		}
	}
	// The opt-in head service named in app.js is the one the policy allows.
	headsURL := regexp.MustCompile(`HEADS_URL = '([^']+)'`).FindStringSubmatch(string(appJS))
	if headsURL == nil {
		t.Fatal("app.js no longer declares HEADS_URL; update the CSP's img-src with the new source")
	}
	if u, err := url.Parse(headsURL[1]); err != nil || u.Scheme+"://"+u.Host != avatarSource {
		t.Fatalf("app.js HEADS_URL %q is not the CSP's %s", headsURL[1], avatarSource)
	}

	// No inline event handler anywhere in the markup the frontend writes:
	// script-src has no 'unsafe-inline', so one would be refused at runtime.
	files, err := filepath.Glob(filepath.Join(frontendDir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	inlineHandler := regexp.MustCompile(`<[^>]*\son[a-z]+\s*=`)
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(f, ".css") || strings.HasSuffix(f, ".svg") {
			continue
		}
		if m := inlineHandler.Find(data); m != nil {
			t.Errorf("%s writes an inline event handler (%q); the CSP refuses it - use addEventListener", filepath.Base(f), m)
		}
		if strings.Contains(string(data), "javascript:") {
			t.Errorf("%s contains a javascript: URL", filepath.Base(f))
		}
		if regexp.MustCompile(`\beval\(|new Function\(`).Match(data) {
			t.Errorf("%s uses eval or new Function; the CSP refuses both", filepath.Base(f))
		}
	}

	// The fallback that used to be an inline onerror is a capturing listener.
	if !strings.Contains(string(appJS), "installHeadFallback();") || !strings.Contains(string(appJS), "addEventListener('error', dropBrokenHead, true)") {
		t.Error("the broken-head fallback must be the capturing listener (installHeadFallback), not an inline handler")
	}
}

// A-2's clickjacking half: framing is refused by both mechanisms browsers
// honour, on the page and on every other response.
func TestPanelCannotBeFramed(t *testing.T) {
	h := securityHeaders(contentSecurityPolicy(nil))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	for _, target := range []string{"/", "/app.js", "/api/me"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Header().Get("X-Frame-Options") != "DENY" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("%s can be framed: %v", target, rec.Header())
		}
	}
}

// ─── Trusted proxies and the Secure cookie ────────────────────────────────

func mustProxies(t *testing.T, list ...string) trustedProxies {
	t.Helper()
	p, err := parseTrustedProxies(list)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseTrustedProxies(t *testing.T) {
	p := mustProxies(t, "127.0.0.1", "10.0.0.0/8", "::1", " 192.0.2.0/24 ", "")
	if len(p) != 4 {
		t.Fatalf("parsed %d prefixes: %v", len(p), p)
	}
	// A bare IP is that address alone.
	if p[0].String() != "127.0.0.1/32" || p[2].String() != "::1/128" {
		t.Fatalf("bare IPs = %v, %v", p[0], p[2])
	}
	for _, bad := range []string{"localhost", "caddy", "10.0.0.0/33", "10.0.0.0/8/9", "proxy.example", "http://127.0.0.1"} {
		if _, err := parseTrustedProxies([]string{bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if p, err := parseTrustedProxies(nil); err != nil || len(p) != 0 {
		t.Fatalf("empty list = %v err=%v", p, err)
	}
}

// Security audit 2026-12, A-1/R07: X-Forwarded-Proto is believed only when
// the connection came from an address the operator listed.
func TestForwardedProtoTrustedOnlyFromListedProxies(t *testing.T) {
	proxies := mustProxies(t, "127.0.0.1", "10.0.0.0/8")
	cases := []struct {
		name       string
		peer, xfp  string
		trusted    trustedProxies
		wantSecure bool
	}{
		{"loopback proxy, https", "127.0.0.1:40000", "https", proxies, true},
		{"cidr proxy, https", "10.1.2.3:40000", "https", proxies, true},
		{"ipv4-mapped loopback (a dual-stack listener's RemoteAddr)", "[::ffff:127.0.0.1]:40000", "https", proxies, true},
		{"case-insensitive", "127.0.0.1:40000", "HTTPS", proxies, true},
		{"client scheme is the first hop", "127.0.0.1:40000", "https, http", proxies, true},
		{"proxy says http", "127.0.0.1:40000", "http", proxies, false},
		{"first hop is http", "127.0.0.1:40000", "http, https", proxies, false},
		{"garbage", "127.0.0.1:40000", "h2c", proxies, false},
		{"no header", "127.0.0.1:40000", "", proxies, false},
		{"unlisted peer claims https", "192.0.2.9:40000", "https", proxies, false},
		{"lan peer claims https", "192.168.1.9:40000", "https", proxies, false},
		{"other private range", "172.16.0.9:40000", "https", proxies, false},
		{"nobody is trusted", "127.0.0.1:40000", "https", nil, false},
		{"malformed peer", "not-an-address", "https", proxies, false},
	}
	for _, c := range cases {
		var secure bool
		h := requestScheme(c.trusted, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			secure = secureRequest(withPublicOrigin(r, ""))
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/login", nil)
		req.RemoteAddr = c.peer
		if c.xfp != "" {
			req.Header.Set("X-Forwarded-Proto", c.xfp)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
		if secure != c.wantSecure {
			t.Errorf("%s: secure = %v, want %v", c.name, secure, c.wantSecure)
		}
	}
}

// The two things that made a cookie Secure before are unchanged: TLS on the
// connection itself, and a declared public origin - with or without proxies.
func TestSecureCookieStillFollowsTLSAndPublicOrigin(t *testing.T) {
	plain := httptest.NewRequest(http.MethodGet, "/api/login", nil)
	if secureRequest(withPublicOrigin(plain, "")) {
		t.Fatal("a plain request with no public origin is not secure")
	}
	if !secureRequest(withPublicOrigin(plain, "https://panel.example.com")) {
		t.Fatal("a declared public origin is secure")
	}
	// httptest.NewRequest cannot set TLS on a server-side request directly;
	// the TLS field is what the server fills in for a TLS connection.
	tls := plain.Clone(context.Background())
	tls.TLS = &gotls.ConnectionState{}
	if !secureRequest(withPublicOrigin(tls, "")) {
		t.Fatal("a TLS connection is secure")
	}
	// An untrusted peer's header never leaks into the flag through the chain.
	var secure bool
	h := requestScheme(mustProxies(t, "10.0.0.0/8"), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		secure = secureRequest(withPublicOrigin(r, ""))
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/login", nil)
	req.RemoteAddr = "192.0.2.9:40000"
	req.Header.Set("X-Forwarded-Proto", "https")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if secure {
		t.Fatal("an untrusted peer's X-Forwarded-Proto made the request secure")
	}
}

// End to end for the cookie: behind a trusted TLS proxy the session cookie
// is Secure, which is what keeps it off the wire were the proxy to be
// bypassed; from anyone else the header changes nothing.
func TestSessionCookieSecureBehindTrustedProxy(t *testing.T) {
	issue := func(peer string) *httptest.ResponseRecorder {
		h := requestScheme(mustProxies(t, "127.0.0.1"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			setSessionCookie(w, withPublicOrigin(r, ""), &Session{Token: "t", Expires: time.Now().Add(time.Hour)})
		}))
		req := httptest.NewRequest(http.MethodPost, "/api/login", nil)
		req.RemoteAddr = peer
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	cookies := issue("127.0.0.1:40000").Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("behind a trusted proxy the session cookie must be Secure: %+v", cookies)
	}
	cookies = issue("192.0.2.9:40000").Result().Cookies()
	if len(cookies) != 1 || cookies[0].Secure {
		t.Fatalf("a direct client's claim made the cookie Secure: %+v", cookies)
	}
}

// A typo in the proxy list refuses to start rather than quietly leaving the
// proxy untrusted.
func TestRunRefusesAMalformedTrustedProxyList(t *testing.T) {
	err := RunContext(context.Background(), Config{Host: "127.0.0.1", Port: 0, DataDir: filepath.Join(t.TempDir(), "never"), NoAuth: true, TrustedProxies: []string{"caddy"}})
	if err == nil || !strings.Contains(err.Error(), "trusted-proxies") {
		t.Fatalf("err = %v, want a trusted-proxies error", err)
	}
}
