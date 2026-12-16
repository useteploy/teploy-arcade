package arcade

import (
	"crypto/sha256"
	"encoding/base64"
	"io/fs"
	"log"
	"net/http"
	"regexp"
	"strings"
)

// Security audit 2026-12, A-2: the panel's pages carried no anti-framing or
// CSP headers. They are set here, on every response, outermost in the chain.
//
// The Content-Security-Policy is written to fit the embedded frontend and
// nothing else:
//
//   - script-src is 'self' plus a hash of the one inline script in
//     index.html (the theme boot, which must run before first paint). No
//     inline handler and no eval: an injected <script> or on*= attribute is
//     refused even where a template escaping bug lets one through, which is
//     the backstop a panel that drives Docker as root wants.
//   - style-src keeps 'unsafe-inline' because the templates carry style=""
//     attributes and set el.style.* directly; inline styles cannot run
//     script.
//   - img-src allows data: (the icon stylesheet's SVG backgrounds) and the
//     one third party the browser ever loads from: the opt-in player-head
//     service.
//   - connect-src is 'self': the API, the /api/events stream and the console
//     socket are same-origin.
//
// frame-ancestors 'none' and X-Frame-Options DENY close the clickjacking
// gap that SameSite=Lax only partly covers (another HTTP service on the same
// host could frame the panel and steer clicks).

// avatarSource is the origin of the opt-in player heads (HEADS_URL in
// app.js). A test pins the two together.
const avatarSource = "https://mc-heads.net"

// cspDirectives are the fixed part; the inline script hashes are appended to
// script-src by contentSecurityPolicy.
const cspDirectives = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: " + avatarSource + "; connect-src 'self'; " +
	"object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"

var scriptOpenTag = regexp.MustCompile(`(?is)<script\b([^>]*)>`)

// inlineScriptHashes returns the CSP hash tokens ('sha256-…') for every
// inline <script> body in the page: the exact bytes between the tag and its
// closing </script>, the way a browser hashes them. Scripts with a src are
// skipped; they are covered by 'self'. Computed from the embedded page at
// startup rather than written into a constant, so the hash cannot drift
// from the script it vouches for.
func inlineScriptHashes(indexHTML []byte) []string {
	var out []string
	for _, m := range scriptOpenTag.FindAllSubmatchIndex(indexHTML, -1) {
		attrs := strings.ToLower(string(indexHTML[m[2]:m[3]]))
		if strings.Contains(attrs, "src=") {
			continue
		}
		body := indexHTML[m[1]:]
		end := strings.Index(strings.ToLower(string(body)), "</script>")
		if end < 0 {
			continue
		}
		sum := sha256.Sum256(body[:end])
		out = append(out, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'")
	}
	return out
}

// contentSecurityPolicy builds the policy for the embedded frontend. An
// unreadable index.html leaves the policy strict without a hash: the theme
// boot script is then refused (a wrong first-paint theme) and the page still
// works, which is the right way for this to fail.
func contentSecurityPolicy(web fs.FS) string {
	csp := cspDirectives
	if web == nil {
		return csp
	}
	indexHTML, err := fs.ReadFile(web, "index.html")
	if err != nil {
		log.Printf("security headers: cannot read index.html for the inline script hash; it will be refused: %v", err)
		return csp
	}
	hashes := inlineScriptHashes(indexHTML)
	if len(hashes) == 0 {
		return csp
	}
	return strings.Replace(csp, "script-src 'self'", "script-src 'self' "+strings.Join(hashes, " "), 1)
}

// securityHeaders sets the baseline headers on every response.
func securityHeaders(csp string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("Content-Security-Policy", csp)
			h.Set("X-Content-Type-Options", "nosniff")
			// Nothing here needs a referrer, and the URL path can name a
			// server; the panel's own requests already opt out one by one.
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("X-Frame-Options", "DENY")
			next.ServeHTTP(w, r)
		})
	}
}
