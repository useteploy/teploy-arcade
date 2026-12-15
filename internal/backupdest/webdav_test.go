package backupdest

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"golang.org/x/net/webdav"
)

// WebDAV (Fylun Files, Nextcloud, any DAV share) against an in-process
// server with basic auth: probe, encrypted upload through a temporary name,
// listing, retention and download.
func TestWebDAVRoundTripWithBasicAuth(t *testing.T) {
	root := t.TempDir()
	dav := &webdav.Handler{FileSystem: webdav.Dir(root), LockSystem: webdav.NewMemLS()}
	var denied atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "arcade" || p != "dav-app-password" {
			denied.Add(1)
			w.Header().Set("WWW-Authenticate", `Basic realm="dav"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		dav.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ctx := context.Background()
	settings := func(pass string) Settings {
		return Settings{Name: "fylun", Kind: KindWebDAV, Path: "/arcade",
			Options: map[string]string{"url": srv.URL, "vendor": "other", "user": "arcade"},
			Secrets: map[string]string{"pass": pass}}
	}

	if r, err := Open(ctx, settings("wrong")); err == nil {
		perr := r.Probe(ctx)
		r.Close()
		if perr == nil {
			t.Fatal("a wrong password passed the probe")
		}
	}
	if denied.Load() == 0 {
		t.Fatal("the server never saw an unauthenticated attempt")
	}

	r, err := Open(ctx, settings("dav-app-password"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.Backoff = time.Millisecond
	if err := r.Probe(ctx); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(root, "arcade", ".arcade-probe-*")); len(left) != 0 {
		t.Fatalf("probe left %v", left)
	}

	recipient := mustX25519Pair(t)
	enc := Encryption{Recipients: []string{recipient.pub}}
	var objs []Object
	for i, name := range []string{"20260101-000000-000-s1.tar.gz", "20260102-000000-000-s1.tar.gz", "20260103-000000-000-s1.tar.gz"} {
		data := randomBytes(t, 300_000+i)
		obj, err := r.Upload(ctx, "s1/b1", name, bytes.NewReader(data), int64(len(data)), time.Now(), enc)
		if err != nil {
			t.Fatalf("upload %s: %v", name, err)
		}
		objs = append(objs, obj)
		deleted, err := r.Prune(ctx, "s1/b1", 2, obj, func(n string) bool { return strings.HasSuffix(n, "-s1.tar.gz.age") })
		if err != nil {
			t.Fatal(err)
		}
		if i == 2 && (len(deleted) != 1 || !strings.Contains(deleted[0], "20260101")) {
			t.Fatalf("retention deleted %v", deleted)
		}
		if i == 2 {
			ids, err := ParseIdentities(recipient.priv, "")
			if err != nil {
				t.Fatal(err)
			}
			var back bytes.Buffer
			if _, err := r.Download(ctx, obj.Name, &back, ids); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(back.Bytes(), data) {
				t.Fatal("webdav round trip differs")
			}
		}
	}
	ents, _ := os.ReadDir(filepath.Join(root, "arcade", "s1", "b1"))
	if len(ents) != 2 {
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("on the share: %v", names)
	}
	for _, e := range ents {
		if IsPartial(e.Name()) {
			t.Fatalf("partial left: %s", e.Name())
		}
	}
}

type x25519Pair struct{ pub, priv string }

func mustX25519Pair(t *testing.T) x25519Pair {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return x25519Pair{id.Recipient().String(), id.String()}
}
