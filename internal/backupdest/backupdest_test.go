package backupdest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/oauth2"
)

func localRemote(t *testing.T) (*Remote, string) {
	t.Helper()
	dir := t.TempDir()
	r, err := Open(context.Background(), Settings{Name: "t", Kind: KindLocal, Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	r.Backoff = time.Millisecond
	t.Cleanup(r.Close)
	return r, dir
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// The encrypted size is computed before a byte of payload exists (that is
// what lets an encrypted multi-GB upload use sized, chunked uploads). Every
// chunk boundary case must match what age actually writes.
func TestEncryptedSizeIsExactAtEveryChunkBoundary(t *testing.T) {
	x, _ := age.GenerateX25519Identity()
	pq, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	encs := map[string]Encryption{
		"x25519":     {Recipients: []string{x.Recipient().String()}},
		"mlkem768":   {Recipients: []string{pq.Recipient().String()}},
		"passphrase": {Passphrase: "correct horse battery"},
		"two-x25519": {Recipients: []string{x.Recipient().String(), mustX25519(t)}},
	}
	for name, enc := range encs {
		for _, n := range []int{0, 1, ageChunk - 1, ageChunk, ageChunk + 1, 3*ageChunk + 17, 2 * ageChunk} {
			plain := randomBytes(t, n)
			r, size, stop, err := encryptStream(bytes.NewReader(plain), int64(n), enc)
			if err != nil {
				t.Fatalf("%s/%d: %v", name, n, err)
			}
			out, err := io.ReadAll(r)
			stop()
			if err != nil {
				t.Fatalf("%s/%d: %v", name, n, err)
			}
			if int64(len(out)) != size {
				t.Fatalf("%s/%d: predicted %d bytes, age wrote %d", name, n, size, len(out))
			}
		}
	}
}

func mustX25519(t *testing.T) string {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return id.Recipient().String()
}

func sshEd25519(t *testing.T) (string, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	var pemBuf bytes.Buffer
	if err := pemEncode(&pemBuf, block); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))), pemBuf.Bytes()
}

// Encryption round trip through a real backend, for every recipient type the
// panel accepts: upload encrypted, download, decrypt, compare bytes.
func TestEncryptionRoundTripThroughADestination(t *testing.T) {
	r, root := localRemote(t)
	x, _ := age.GenerateX25519Identity()
	pq, _ := age.GenerateHybridIdentity()
	sshPub, sshPEM := sshEd25519(t)
	cases := []struct {
		name     string
		enc      Encryption
		identity string
		pass     string
	}{
		{"x25519", Encryption{Recipients: []string{x.Recipient().String()}}, x.String(), ""},
		{"post-quantum", Encryption{Recipients: []string{pq.Recipient().String()}}, pq.String(), ""},
		{"ssh-ed25519", Encryption{Recipients: []string{sshPub}}, string(sshPEM), ""},
		{"passphrase", Encryption{Passphrase: "a long enough passphrase"}, "", "a long enough passphrase"},
	}
	plain := randomBytes(t, 3*ageChunk+5)
	for _, c := range cases {
		if err := c.enc.Validate(); err != nil {
			t.Fatalf("%s: validate: %v", c.name, err)
		}
		obj, err := r.Upload(context.Background(), "srv", c.name+".tar.gz", bytes.NewReader(plain), int64(len(plain)), time.Now(), c.enc)
		if err != nil {
			t.Fatalf("%s: upload: %v", c.name, err)
		}
		if !obj.Encrypted || !strings.HasSuffix(obj.Name, ".tar.gz.age") {
			t.Fatalf("%s: object not marked encrypted: %+v", c.name, obj)
		}
		onDisk, _ := os.ReadFile(filepath.Join(root, obj.Name))
		if bytes.Contains(onDisk, plain[:64]) {
			t.Fatalf("%s: plaintext visible on the destination", c.name)
		}
		ids, err := ParseIdentities(c.identity, c.pass)
		if err != nil {
			t.Fatalf("%s: identities: %v", c.name, err)
		}
		var back bytes.Buffer
		if _, err := r.Download(context.Background(), obj.Name, &back, ids); err != nil {
			t.Fatalf("%s: download: %v", c.name, err)
		}
		if !bytes.Equal(back.Bytes(), plain) {
			t.Fatalf("%s: decrypted bytes differ", c.name)
		}
		// The wrong key is refused rather than producing garbage.
		other, _ := age.GenerateX25519Identity()
		if _, err := r.Download(context.Background(), obj.Name, io.Discard, []age.Identity{other}); err == nil {
			t.Fatalf("%s: a foreign key decrypted the backup", c.name)
		}
	}
}

func TestEncryptionRefusesWhatAgeRefuses(t *testing.T) {
	x, _ := age.GenerateX25519Identity()
	pq, _ := age.GenerateHybridIdentity()
	for name, enc := range map[string]Encryption{
		"passphrase+recipient": {Recipients: []string{x.Recipient().String()}, Passphrase: "a long enough passphrase"},
		"pq+classic mix":       {Recipients: []string{x.Recipient().String(), pq.Recipient().String()}},
		"private key":          {Recipients: []string{x.String()}},
		"plugin":               {Recipients: []string{"age1yubikey1qwt50d05nh5vutpdzmlg5wn80xq5negm4uj9ghv0snvdd3yysf5yw3rhl3t"}},
		"short passphrase":     {Passphrase: "short"},
	} {
		if err := enc.Validate(); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// A failed transfer must not leave a file under the backup's final name - a
// restore listing would offer it - and the retry must be a clean new attempt.
type failingReaderAt struct {
	data   []byte
	failAt int64
	fails  atomic.Int32
}

func (f *failingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > f.failAt && f.fails.Load() > 0 {
		f.fails.Add(-1)
		return 0, errors.New("disk read error")
	}
	return bytes.NewReader(f.data).ReadAt(p, off)
}

func TestFailedUploadLeavesNoFinalObjectAndRetries(t *testing.T) {
	r, root := localRemote(t)
	data := randomBytes(t, 300_000)
	src := &failingReaderAt{data: data, failAt: 100_000}
	src.fails.Store(1)
	r.Attempts = 2
	obj, err := r.Upload(context.Background(), "a", "b.tar.gz", src, int64(len(data)), time.Now(), Encryption{})
	if err != nil {
		t.Fatalf("retry did not recover: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(root, obj.Name))
	if !bytes.Equal(got, data) {
		t.Fatal("uploaded bytes differ")
	}

	src.fails.Store(10)
	r.Attempts = 2
	if _, err := r.Upload(context.Background(), "a", "c.tar.gz", src, int64(len(data)), time.Now(), Encryption{}); err == nil {
		t.Fatal("persistent failure reported success")
	}
	ents, _ := os.ReadDir(filepath.Join(root, "a"))
	for _, e := range ents {
		if e.Name() != "b.tar.gz" {
			t.Fatalf("failed upload left %s behind", e.Name())
		}
	}
}

func TestPruneNeverDeletesBeforeTheNewCopyIsVerified(t *testing.T) {
	r, root := localRemote(t)
	ctx := context.Background()
	ours := func(name string) bool { return strings.HasSuffix(name, ".tar.gz") }
	var names []string
	for i := 0; i < 4; i++ {
		name := fmt.Sprintf("2026010%d-000000-000-s1.tar.gz", i+1)
		names = append(names, name)
		if _, err := r.Upload(ctx, "s1", name, bytes.NewReader([]byte("x")), 1, time.Now(), Encryption{}); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int { e, _ := os.ReadDir(filepath.Join(root, "s1")); return len(e) }

	// Missing new copy: nothing deleted.
	if _, err := r.Prune(ctx, "s1", 1, Object{Name: "s1/20260109-000000-000-s1.tar.gz", Size: 1}, ours); err == nil || count() != 4 {
		t.Fatalf("pruned with no verified new copy: err=%v count=%d", err, count())
	}
	// Present but a different size than verified: nothing deleted.
	if _, err := r.Prune(ctx, "s1", 1, Object{Name: "s1/" + names[3], Size: 99}, ours); err == nil || count() != 4 {
		t.Fatalf("pruned against a size mismatch: err=%v count=%d", err, count())
	}
	// A foreign file is never a candidate.
	os.WriteFile(filepath.Join(root, "s1", "notes.txt"), []byte("mine"), 0o600)
	// The verified copy sorts OLDEST (clock moved back): it must survive,
	// with keep-1 of the others.
	deleted, err := r.Prune(ctx, "s1", 2, Object{Name: "s1/" + names[0], Size: 1}, ours)
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 2 {
		t.Fatalf("deleted %v", deleted)
	}
	for _, keep := range []string{names[0], names[3], "notes.txt"} {
		if _, err := os.Stat(filepath.Join(root, "s1", keep)); err != nil {
			t.Fatalf("%s was pruned", keep)
		}
	}
	// keep 0 keeps everything.
	if d, _ := r.Prune(ctx, "s1", 0, Object{}, ours); len(d) != 0 {
		t.Fatal("keep=0 deleted")
	}
}

func TestProbeWritesReadsAndRemoves(t *testing.T) {
	r, root := localRemote(t)
	if err := r.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(root)
	if len(ents) != 0 {
		t.Fatalf("probe left %v", ents)
	}
}

func TestValidateRejectsUnknownAndMisplacedFields(t *testing.T) {
	for name, s := range map[string]Settings{
		"unknown kind":         {Kind: "ftp", Path: "x"},
		"relative local":       {Kind: KindLocal, Path: "backups"},
		"root local":           {Kind: KindLocal, Path: "/"},
		"secret as option":     {Kind: KindSFTP, Path: "x", Options: map[string]string{"host": "h", "user": "u", "pass": "p"}},
		"option as secret":     {Kind: KindSFTP, Path: "x", Options: map[string]string{"host": "h", "user": "u"}, Secrets: map[string]string{"host": "h"}},
		"newline":              {Kind: KindSFTP, Path: "x", Options: map[string]string{"host": "h\nx", "user": "u"}},
		"s3 without bucket":    {Kind: KindS3, Path: "", Options: map[string]string{"provider": "AWS", "access_key_id": "a"}, Secrets: map[string]string{"secret_access_key": "s"}},
		"s3 other no endpoint": {Kind: KindS3, Path: "b", Options: map[string]string{"provider": "Other", "access_key_id": "a"}, Secrets: map[string]string{"secret_access_key": "s"}},
		"webdav creds in url":  {Kind: KindWebDAV, Path: "x", Options: map[string]string{"url": "https://u:p@h/dav"}},
		"dotdot":               {Kind: KindWebDAV, Path: "a/../b", Options: map[string]string{"url": "https://h/dav"}},
	} {
		if err := Validate(s); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// ---------------------------------------------------------------- OAuth

func withProvider(t *testing.T, kind string, p *oauthProvider) {
	t.Helper()
	old := oauthProviders[kind]
	oauthProviders[kind] = p
	t.Cleanup(func() { oauthProviders[kind] = old })
}

func TestOAuthPasteBackFlowChecksStateAndUsesPKCE(t *testing.T) {
	var gotVerifier string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("code") != "the-code" {
			http.Error(w, `{"error":"invalid_grant"}`, 400)
			return
		}
		gotVerifier = r.Form.Get("code_verifier")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"at1","refresh_token":"rt1","token_type":"Bearer","expires_in":3600}`))
	}))
	defer srv.Close()
	withProvider(t, KindDropbox, &oauthProvider{authURL: srv.URL + "/auth", tokenURL: srv.URL + "/token", clientID: "cid", obscuredSecret: "fRS5vVLr2v6FbyXYnIgjwBuUAt0osq_QZTXAEcmZ7g", redirectURL: "http://localhost:53682/"})

	start, err := BeginOAuth(KindDropbox, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(start.AuthURL)
	if u.Query().Get("code_challenge") == "" || u.Query().Get("state") != start.State {
		t.Fatalf("auth URL lacks PKCE or state: %s", start.AuthURL)
	}
	// Another sign-in's redirect is refused.
	if _, _, err := FinishOAuth(context.Background(), KindDropbox, nil, nil, start, "http://localhost:53682/?state=other&code=the-code"); err == nil {
		t.Fatal("foreign state accepted")
	}
	tok, _, err := FinishOAuth(context.Background(), KindDropbox, nil, nil, start, "http://localhost:53682/?state="+start.State+"&code=the-code")
	if err != nil {
		t.Fatal(err)
	}
	if gotVerifier != start.Verifier {
		t.Fatal("PKCE verifier not sent with the exchange")
	}
	var parsed oauth2.Token
	if json.Unmarshal([]byte(tok), &parsed) != nil || parsed.RefreshToken != "rt1" {
		t.Fatalf("token not stored: %s", tok)
	}
	// Expired sign-ins are refused.
	start.Expires = time.Now().Add(-time.Second)
	if _, _, err := FinishOAuth(context.Background(), KindDropbox, nil, nil, start, "http://localhost:53682/?state="+start.State+"&code=the-code"); err == nil {
		t.Fatal("expired sign-in accepted")
	}
	// rclone authorize output, both shapes.
	if _, _, err := FinishOAuth(context.Background(), KindDropbox, nil, nil, OAuthStart{}, "Paste the following into your remote machine --->\n{\"access_token\":\"a\",\"refresh_token\":\"r\"}\n<---End paste"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := FinishOAuth(context.Background(), KindDropbox, nil, nil, OAuthStart{}, `{"access_token":"a"}`); err == nil {
		t.Fatal("token without refresh token accepted")
	}
}

// A refreshed OAuth token is handed back for persistence: otherwise the next
// run starts from a token the provider may already have rotated away.
func TestOAuthTokenRefreshIsPersisted(t *testing.T) {
	var refreshes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			r.ParseForm()
			if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt-old" {
				http.Error(w, "bad", 400)
				return
			}
			refreshes.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"access_token":"at-new","refresh_token":"rt-new","token_type":"Bearer","expires_in":3600}`))
		case "/api":
			if r.Header.Get("Authorization") != "Bearer at-new" {
				http.Error(w, "stale token", 401)
				return
			}
			w.Write([]byte("ok"))
		}
	}))
	defer srv.Close()
	withProvider(t, KindDropbox, &oauthProvider{authURL: srv.URL + "/auth", tokenURL: srv.URL + "/token", clientID: "cid", obscuredSecret: "fRS5vVLr2v6FbyXYnIgjwBuUAt0osq_QZTXAEcmZ7g"})

	expired, _ := json.Marshal(oauth2.Token{AccessToken: "at-old", RefreshToken: "rt-old", TokenType: "Bearer", Expiry: time.Now().Add(-time.Hour)})
	var mu sync.Mutex
	persisted := map[string]string{}
	client, err := OAuthClient(context.Background(), Settings{
		Name: "d1", Kind: KindDropbox, Path: "x",
		Secrets: map[string]string{"token": string(expired)},
		OnSecretUpdate: func(k, v string) {
			mu.Lock()
			persisted[k] = v
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Get(srv.URL + "/api")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || refreshes.Load() != 1 {
		t.Fatalf("status %d after %d refreshes", res.StatusCode, refreshes.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	var stored oauth2.Token
	if err := json.Unmarshal([]byte(persisted["token"]), &stored); err != nil || stored.AccessToken != "at-new" || stored.RefreshToken != "rt-new" {
		t.Fatalf("refreshed token not persisted: %q", persisted["token"])
	}
}

func TestOneDriveSignInResolvesTheDrive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"access_token":"at","refresh_token":"rt","token_type":"Bearer","expires_in":3600}`))
		case "/v1.0/me/drive":
			if r.Header.Get("Authorization") != "Bearer at" {
				http.Error(w, "no", 401)
				return
			}
			w.Write([]byte(`{"id":"b!drive","driveType":"personal"}`))
		}
	}))
	defer srv.Close()
	withProvider(t, KindOneDrive, &oauthProvider{authURL: srv.URL + "/auth", tokenURL: srv.URL + "/token", clientID: "cid", obscuredSecret: "fRS5vVLr2v6FbyXYnIgjwBuUAt0osq_QZTXAEcmZ7g"})
	old := graphEndpoint
	graphEndpoint = srv.URL + "/v1.0"
	defer func() { graphEndpoint = old }()
	start, _ := BeginOAuth(KindOneDrive, nil, nil)
	_, extra, err := FinishOAuth(context.Background(), KindOneDrive, nil, nil, start, "http://localhost:53682/?code=c&state="+start.State)
	if err != nil {
		t.Fatal(err)
	}
	if extra["drive_id"] != "b!drive" || extra["drive_type"] != "personal" {
		t.Fatalf("drive not resolved: %v", extra)
	}
}

// ---------------------------------------------------------------- SFTP

type sftpFixture struct {
	addr    string
	hostKey ssh.PublicKey
	root    string
}

func pemEncode(w io.Writer, block *pem.Block) error { return pem.Encode(w, block) }

func startSFTP(t *testing.T, password string) sftpFixture {
	t.Helper()
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		if c.User() == "arcade" && string(p) == password {
			return nil, nil
		}
		return nil, errors.New("denied")
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					nc.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					if nch.ChannelType() != "session" {
						nch.Reject(ssh.UnknownChannelType, "no")
						continue
					}
					ch, in, err := nch.Accept()
					if err != nil {
						continue
					}
					go func() {
						for req := range in {
							ok := req.Type == "subsystem" && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp"
							req.Reply(ok, nil)
							if ok {
								srv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(root))
								if err == nil {
									_ = srv.Serve()
								}
								ch.Close()
								return
							}
						}
					}()
				}
			}()
		}
	}()
	return sftpFixture{addr: ln.Addr().String(), hostKey: signer.PublicKey(), root: root}
}

func TestSFTPRequiresAPinnedHostKeyAndRoundTrips(t *testing.T) {
	fx := startSFTP(t, "s3cret-pass")
	host, port, _ := net.SplitHostPort(fx.addr)
	base := Settings{Name: "sftp1", Kind: KindSFTP, Path: "backups", StateDir: t.TempDir(),
		Options: map[string]string{"host": host, "port": port, "user": "arcade"},
		Secrets: map[string]string{"pass": "s3cret-pass"}}
	ctx := context.Background()

	if _, err := Open(ctx, base); !errors.Is(err, ErrHostKeyNotPinned) {
		t.Fatalf("unpinned host accepted: %v", err)
	}
	key, err := ScanHostKey(ctx, host, port)
	if err != nil {
		t.Fatal(err)
	}
	if key.Fingerprint != ssh.FingerprintSHA256(fx.hostKey) {
		t.Fatalf("scanned %s, server has %s", key.Fingerprint, ssh.FingerprintSHA256(fx.hostKey))
	}

	// A different pinned key is refused before any password is sent.
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	otherSigner, _ := ssh.NewSignerFromKey(otherPriv)
	wrong := base
	wrong.Options = map[string]string{"host": host, "port": port, "user": "arcade",
		"known_hosts": strings.Replace(key.KnownHosts, strings.Fields(key.KnownHosts)[2], strings.Fields(string(ssh.MarshalAuthorizedKey(otherSigner.PublicKey())))[1], 1)}
	if r, err := Open(ctx, wrong); err == nil {
		perr := r.Probe(ctx)
		r.Close()
		if perr == nil {
			t.Fatal("a mismatched host key was accepted")
		}
	}

	good := base
	good.Options = map[string]string{"host": host, "port": port, "user": "arcade", "known_hosts": key.KnownHosts}
	r, err := Open(ctx, good)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.Backoff = time.Millisecond
	if err := r.Probe(ctx); err != nil {
		t.Fatalf("probe: %v", err)
	}
	data := randomBytes(t, 700_000)
	enc := Encryption{Passphrase: "sftp round trip passphrase"}
	obj, err := r.Upload(ctx, "s1/sched", "20260101-000000-000-s1.tar.gz", bytes.NewReader(data), int64(len(data)), time.Now(), enc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fx.root, "backups", obj.Name)); err != nil {
		t.Fatalf("object not on the server: %v", err)
	}
	objs, _, err := r.List(ctx, "s1/sched")
	if err != nil || len(objs) != 1 || IsPartial(objs[0].Name) {
		t.Fatalf("listing %v %v", objs, err)
	}
	ids, _ := ParseIdentities("", "sftp round trip passphrase")
	var back bytes.Buffer
	if _, err := r.Download(ctx, obj.Name, &back, ids); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(back.Bytes(), data) {
		t.Fatal("sftp round trip differs")
	}
}

// Local archives are 0600 in a 0700 data directory. A copy on a local or
// mounted destination (often a shared NAS) must not be more readable than
// the original: rclone's local backend creates files 0666 and folders 0777
// minus the umask, which left world-readable worlds - server.properties and
// its RCON password included - on the share.
func TestLocalDestinationCopiesArePrivate(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	root := filepath.Join(t.TempDir(), "nas", "arcade")
	r, err := Open(context.Background(), Settings{Name: "t", Kind: KindLocal, Path: root})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	obj, err := r.Upload(context.Background(), "s1/b1", "20260101-000000-000-s1.tar.gz", bytes.NewReader([]byte("world")), 5, time.Now(), Encryption{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{root, filepath.Join(root, "s1"), filepath.Join(root, "s1", "b1"), filepath.Join(root, filepath.FromSlash(obj.Name))} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is %v: readable by other users", p, st.Mode().Perm())
		}
	}
}

// The destination dialog iterates every kind's fields, and its first
// (default) kind is "local", which has none. A nil slice serialised as null
// and the dialog threw before it attached its Save handler: Add destination
// could not add anything until another type was chosen and back.
func TestEveryKindSerialisesItsFieldsAsAList(t *testing.T) {
	b, err := json.Marshal(Kinds())
	if err != nil {
		t.Fatal(err)
	}
	var kinds []map[string]any
	if err := json.Unmarshal(b, &kinds); err != nil {
		t.Fatal(err)
	}
	for _, k := range kinds {
		if _, ok := k["fields"].([]any); !ok {
			t.Errorf("%v: fields = %v, want a JSON list", k["kind"], k["fields"])
		}
	}
}

// Test connection is usually the first thing to touch a new local
// destination; its probe created the folder with rclone's 0777-less-umask
// before any upload could create it privately.
func TestLocalProbeCreatesThePrivateFolder(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	root := filepath.Join(t.TempDir(), "mnt", "copies")
	r, err := Open(context.Background(), Settings{Name: "t", Kind: KindLocal, Path: root})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("the probe created %s as %v", root, st.Mode().Perm())
	}
}
