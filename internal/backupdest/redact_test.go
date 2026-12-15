package backupdest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"golang.org/x/net/webdav"
)

// A query string in a WebDAV URL or S3 endpoint cannot work - rclone appends
// the object path after it ("/dav?token=x/arcade") - and anything in it
// (an access token) then surfaced verbatim in every connection error, which
// schedule status shows to viewers and MCP tokens.
func TestEndpointURLsCannotCarryAQuery(t *testing.T) {
	for _, s := range []Settings{
		{Kind: KindWebDAV, Path: "a", Options: map[string]string{"url": "https://dav.example.test/dav?access_token=x"}},
		{Kind: KindS3, Path: "bucket", Options: map[string]string{"provider": "Other", "endpoint": "https://s3.example.test/?X-Amz-Credential=x", "access_key_id": "k"}, Secrets: map[string]string{"secret_access_key": "s"}},
	} {
		if err := Validate(s); err == nil {
			t.Errorf("%s accepted a URL with a query: %v", s.Kind, s.Options)
		}
	}
}

// Backends hand out pre-authenticated URLs of their own: OneDrive upload
// sessions (tempauth=...), Drive resumable sessions (upload_id=...), a DAV
// server redirecting a download to a pre-signed object URL. net/http quotes
// the whole URL in a transport error, and those errors became schedule
// status, audit entries and webhook text. Errors leaving this package carry
// no URL query strings or user info, and still unwrap.
func TestRemoteErrorsCarryNoURLQueryOrUserInfo(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	l.Close()
	root := t.TempDir()
	dav := &webdav.Handler{FileSystem: webdav.Dir(root), LockSystem: webdav.NewMemLS()}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, ".tar.gz") {
			http.Redirect(w, r, "http://user:pw@"+dead+"/obj?X-Amz-Signature=PRESIGNED-SECRET", http.StatusTemporaryRedirect)
			return
		}
		dav.ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer func(d time.Duration) { reopenDelay = d }(reopenDelay)
	reopenDelay = time.Millisecond
	ctx, ci := fs.AddConfig(context.Background())
	ci.LowLevelRetries = 1
	r, err := Open(ctx, Settings{Name: "d", Kind: KindWebDAV, Path: "arcade", Options: map[string]string{"url": srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.Backoff = time.Millisecond
	obj, err := r.Upload(ctx, "s1/b1", "20260101-000000-000-s1.tar.gz", bytes.NewReader([]byte("world")), 5, time.Now(), Encryption{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Download(ctx, obj.Name, io.Discard, nil)
	if err == nil {
		t.Fatal("download through a dead redirect succeeded")
	}
	if msg := err.Error(); strings.Contains(msg, "PRESIGNED-SECRET") || strings.Contains(msg, "pw@") {
		t.Fatalf("error leaks the pre-signed URL: %s", msg)
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		t.Errorf("redaction lost the error chain: %v", err)
	}

	got := redactURLs(`Put "https://u:p@api.onedrive.example/rup/abc?tempauth=TOKEN&x=1": EOF; see https://x.test/a#frag and ftp://h/p`)
	want := `Put "https://api.onedrive.example/rup/abc?…": EOF; see https://x.test/a#… and ftp://h/p`
	if got != want {
		t.Errorf("redactURLs:\n got %s\nwant %s", got, want)
	}
}
