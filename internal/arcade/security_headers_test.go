package arcade

import (
	"crypto/sha256"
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
