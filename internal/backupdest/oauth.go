package backupdest

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/lib/oauthutil"
	"golang.org/x/oauth2"
)

// OAuth for Drive, OneDrive and Dropbox, without a public redirect URL.
//
// A LAN-only panel cannot receive the provider's redirect. The flow therefore
// uses each provider's registered loopback redirect: the operator opens the
// sign-in link on any machine with a browser, approves, and lands on a
// http://127.0.0.1:53682/... (or localhost) URL that fails to load - nothing
// listens there. They copy that URL from the address bar and paste it back;
// the panel checks its state, and exchanges the code (with PKCE) itself.
//
// Alternatively the token printed by `rclone authorize` on another machine is
// accepted as-is, which is rclone's own headless flow.
//
// The default client IDs and endpoints are rclone v1.76.1's (MIT), because a
// token is only refreshable by the client that minted it and the backends
// refresh with these unless the operator configures their own client - which
// the panel recommends, to avoid the shared client's quotas.

type oauthProvider struct {
	authURL, tokenURL string
	clientID          string
	obscuredSecret    string
	scopes            []string
	redirectURL       string
	params            []oauth2.AuthCodeOption
	// rcloneOffline: rclone adds access_type=offline for these.
	offline bool
}

// oauthProviders is a variable, not a constant table, only so tests can point
// the endpoints at a fake. Production never writes it.
var oauthProviders = map[string]*oauthProvider{
	KindDrive: {
		authURL: "https://accounts.google.com/o/oauth2/auth", tokenURL: "https://oauth2.googleapis.com/token",
		clientID: "202264815644.apps.googleusercontent.com", obscuredSecret: "eX8GpZTVx3vxMWVkuuBdDWmAUE6rGhTwVrvG9GhllYccSdj2-mvHVg",
		redirectURL: oauthutil.RedirectURL, offline: true,
		// Google issues a refresh token on a repeat consent only when asked.
		params: []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("prompt", "consent")},
	},
	KindOneDrive: {
		authURL: "https://login.microsoftonline.com/common/oauth2/v2.0/authorize", tokenURL: "https://login.microsoftonline.com/common/oauth2/v2.0/token",
		clientID: "b15665d9-eda6-4092-8539-0eec376afd59", obscuredSecret: "_JUdzh3LnKNqSPcf4Wu5fgMFIQOI8glZu_akYgR8yf6egowNBg-R",
		scopes:      []string{"Files.Read", "Files.ReadWrite", "Files.Read.All", "Files.ReadWrite.All", "offline_access"},
		redirectURL: oauthutil.RedirectLocalhostURL, offline: true,
	},
	KindDropbox: {
		authURL: "https://www.dropbox.com/oauth2/authorize", tokenURL: "https://api.dropboxapi.com/oauth2/token",
		clientID: "5jcck7diasz0rqy", obscuredSecret: "fRS5vVLr2v6FbyXYnIgjwBuUAt0osq_QZTXAEcmZ7g",
		scopes:      []string{"files.metadata.write", "files.content.write", "files.content.read", "sharing.write", "account_info.read"},
		redirectURL: oauthutil.RedirectLocalhostURL,
		params:      []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("token_access_type", "offline")},
	},
}

// graphEndpoint resolves a OneDrive account's drive; a test seam like the
// provider table.
var graphEndpoint = "https://graph.microsoft.com/v1.0"

func oauthConfigFor(kind string, options, secrets map[string]string) (*oauthutil.Config, *oauthProvider, error) {
	p := oauthProviders[kind]
	if p == nil {
		return nil, nil, fmt.Errorf("%s destinations do not use OAuth", kind)
	}
	cfg := &oauthutil.Config{
		AuthURL: p.authURL, TokenURL: p.tokenURL, ClientID: p.clientID,
		ClientSecret: obscure.MustReveal(p.obscuredSecret),
		Scopes:       append([]string{}, p.scopes...), RedirectURL: p.redirectURL,
	}
	if id := strings.TrimSpace(options["client_id"]); id != "" {
		cfg.ClientID, cfg.ClientSecret = id, secrets["client_secret"]
	}
	if kind == KindDrive {
		scope := options["scope"]
		if scope == "" {
			scope = "drive.file"
		}
		cfg.Scopes = []string{"https://www.googleapis.com/auth/" + scope}
	}
	return cfg, p, nil
}

// OAuthStart is a sign-in in progress. State and Verifier stay with the
// panel; only the link and instructions go to the browser.
type OAuthStart struct {
	AuthURL       string    `json:"auth_url"`
	RedirectURL   string    `json:"redirect_url"`
	RcloneCommand string    `json:"rclone_command"`
	Expires       time.Time `json:"expires"`
	State         string    `json:"-"`
	Verifier      string    `json:"-"`
}

// BeginOAuth prepares a sign-in link.
func BeginOAuth(kind string, options, secrets map[string]string) (OAuthStart, error) {
	cfg, p, err := oauthConfigFor(kind, options, secrets)
	if err != nil {
		return OAuthStart{}, err
	}
	var st [24]byte
	if _, err := rand.Read(st[:]); err != nil {
		return OAuthStart{}, err
	}
	state := hex.EncodeToString(st[:])
	verifier := oauth2.GenerateVerifier()
	opts := append([]oauth2.AuthCodeOption{}, p.params...)
	if p.offline {
		opts = append(opts, oauth2.AccessTypeOffline)
	}
	opts = append(opts, oauth2.S256ChallengeOption(verifier))
	authURL := cfg.MakeOauth2Config().AuthCodeURL(state, opts...)

	// The rclone-authorize alternative. Non-secret options travel as rclone's
	// own base64 config blob; a client secret is never echoed back out.
	blob := map[string]string{}
	if kind == KindDrive {
		blob["scope"] = strings.TrimPrefix(cfg.Scopes[0], "https://www.googleapis.com/auth/")
	}
	if id := strings.TrimSpace(options["client_id"]); id != "" {
		blob["client_id"] = id
		blob["client_secret"] = "YOUR_CLIENT_SECRET"
	}
	cmd := fmt.Sprintf("rclone authorize %q", kind)
	if len(blob) > 0 {
		b, _ := json.Marshal(blob)
		cmd += fmt.Sprintf(" %q", base64.RawStdEncoding.EncodeToString(b))
	}
	return OAuthStart{
		AuthURL: authURL, RedirectURL: cfg.RedirectURL, RcloneCommand: cmd,
		Expires: time.Now().Add(15 * time.Minute), State: state, Verifier: verifier,
	}, nil
}

// FinishOAuth turns what the operator pasted into a stored token. pasted is
// either the full redirect URL the browser landed on (its state must match
// this sign-in), or the output of `rclone authorize` (a token JSON object, or
// rclone's base64 config blob carrying one).
//
// It returns the token JSON to store as the "token" secret and, for OneDrive,
// the drive_id/drive_type options the backend requires.
func FinishOAuth(ctx context.Context, kind string, options, secrets map[string]string, start OAuthStart, pasted string) (_ string, _ map[string]string, err error) {
	defer func() { err = clean(err) }()
	cfg, _, err := oauthConfigFor(kind, options, secrets)
	if err != nil {
		return "", nil, err
	}
	pasted = strings.TrimSpace(pasted)
	if len(pasted) > 64<<10 {
		return "", nil, fmt.Errorf("pasted text is too long")
	}
	var tok *oauth2.Token
	switch {
	case strings.HasPrefix(pasted, "http://") || strings.HasPrefix(pasted, "https://"):
		if start.State == "" || time.Now().After(start.Expires) {
			return "", nil, fmt.Errorf("this sign-in has expired; start it again")
		}
		u, err := url.Parse(pasted)
		if err != nil {
			return "", nil, fmt.Errorf("that is not the URL the sign-in redirected to")
		}
		q := u.Query()
		if e := q.Get("error"); e != "" {
			return "", nil, fmt.Errorf("the provider refused the sign-in: %s", truncate(e+" "+q.Get("error_description"), 300))
		}
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(start.State)) != 1 {
			return "", nil, fmt.Errorf("that URL belongs to a different sign-in; start again and paste the URL from this one")
		}
		code := q.Get("code")
		if code == "" {
			return "", nil, fmt.Errorf("the URL carries no authorization code")
		}
		xctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		xctx = context.WithValue(xctx, oauth2.HTTPClient, &http.Client{Timeout: 30 * time.Second})
		tok, err = cfg.MakeOauth2Config().Exchange(xctx, code, oauth2.VerifierOption(start.Verifier))
		if err != nil {
			return "", nil, fmt.Errorf("the provider did not accept the code: %s", oauthErrorText(err))
		}
	default:
		tok, err = parsePastedToken(pasted)
		if err != nil {
			return "", nil, err
		}
	}
	if tok.AccessToken == "" {
		return "", nil, fmt.Errorf("the provider returned no access token")
	}
	if tok.RefreshToken == "" {
		return "", nil, fmt.Errorf("the provider returned no refresh token, so access would stop within the hour; remove the app's access in your account settings and sign in again")
	}
	b, err := json.Marshal(tok)
	if err != nil {
		return "", nil, err
	}
	extra := map[string]string{}
	if kind == KindOneDrive {
		id, typ, err := oneDriveDefaultDrive(ctx, tok.AccessToken)
		if err != nil {
			return "", nil, fmt.Errorf("signed in, but your OneDrive could not be found: %w", err)
		}
		extra["drive_id"], extra["drive_type"] = id, typ
	}
	return string(b), extra, nil
}

func parsePastedToken(pasted string) (*oauth2.Token, error) {
	// rclone authorize brackets its output with paste markers; accept the
	// whole block as copied.
	if i := strings.Index(pasted, "--->"); i >= 0 {
		pasted = pasted[i+4:]
	}
	if i := strings.Index(pasted, "<---"); i >= 0 {
		pasted = pasted[:i]
	}
	pasted = strings.TrimSpace(pasted)
	if !strings.HasPrefix(pasted, "{") {
		// rclone's config blob: base64 of {"token": "...json..."}.
		raw, err := base64.RawStdEncoding.DecodeString(strings.Join(strings.Fields(pasted), ""))
		if err != nil {
			return nil, fmt.Errorf("paste the URL your browser landed on, or the output of rclone authorize")
		}
		var blob map[string]string
		if err := json.Unmarshal(raw, &blob); err != nil || blob["token"] == "" {
			return nil, fmt.Errorf("the rclone authorize output carries no token")
		}
		pasted = blob["token"]
	}
	tok := new(oauth2.Token)
	if err := json.Unmarshal([]byte(pasted), tok); err != nil {
		return nil, fmt.Errorf("the pasted token is not valid JSON")
	}
	return tok, nil
}

func oauthErrorText(err error) string {
	if re, ok := err.(*oauth2.RetrieveError); ok {
		if re.ErrorCode != "" {
			return truncate(re.ErrorCode+" "+re.ErrorDescription, 300)
		}
		return fmt.Sprintf("HTTP %d", re.Response.StatusCode)
	}
	return truncate(err.Error(), 300)
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

func oneDriveDefaultDrive(ctx context.Context, accessToken string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, graphEndpoint+"/me/drive", nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("Microsoft Graph answered HTTP %d", res.StatusCode)
	}
	var d struct {
		ID        string `json:"id"`
		DriveType string `json:"driveType"`
	}
	if err := json.Unmarshal(body, &d); err != nil || d.ID == "" || d.DriveType == "" {
		return "", "", fmt.Errorf("Microsoft Graph returned no drive")
	}
	return d.ID, d.DriveType, nil
}

// OAuthClient returns an HTTP client authorised with the destination's stored
// token, refreshing it through the same configuration path the backends use;
// a refreshed token reaches Settings.OnSecretUpdate. Test connection uses it
// to check a token before touching any file.
func OAuthClient(ctx context.Context, s Settings) (_ *http.Client, err error) {
	defer func() { err = clean(err) }()
	cfg, _, err := oauthConfigFor(s.Kind, s.Options, s.Secrets)
	if err != nil {
		return nil, err
	}
	if s.Secrets["token"] == "" {
		return nil, fmt.Errorf("this destination is not signed in yet")
	}
	ri, err := fs.Find(s.Kind)
	if err != nil {
		return nil, err
	}
	m, err := buildConfig(s, ri)
	if err != nil {
		return nil, err
	}
	client, _, err := oauthutil.NewClient(ctx, "arcade-"+s.Name, m, cfg)
	return client, err
}
