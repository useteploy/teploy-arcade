package arcade

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/webdav"
)

// A restore from a destination downloads at network speed - hours for a
// multi-gigabyte world on a slow link. The download used to hold the
// filesystem's capacity lease for all of it, and a backup of ANY other
// server on that disk takes its own server's fsMu before waiting for that
// lease: the other server's start, stop, file edits and plugin installs then
// hung behind somebody else's download. A stalled download must not block a
// backup of another server.
func TestRemoteRestoreDownloadDoesNotHoldTheDiskLease(t *testing.T) {
	_, mgr := newTestAgent(t)
	servers := mgr.List()
	a, b := servers[0], servers[1]

	root := t.TempDir()
	dav := &webdav.Handler{FileSystem: webdav.Dir(root), LockSystem: webdav.NewMemLS()}
	started := make(chan struct{})
	release := make(chan struct{})
	var stall sync.Once
	var stalling bool
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		block := stalling && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, ".tar.gz")
		mu.Unlock()
		if block {
			stall.Do(func() { close(started) })
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		dav.ServeHTTP(w, r)
	}))
	defer srv.Close()

	d, err := mgr.CreateDestination(DestinationInput{Name: strp("dav"), Kind: "webdav", Path: strp("arcade"),
		Options: map[string]string{"url": srv.URL, "vendor": "other"}}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	sched, err := mgr.CreateSchedule(ScheduleInput{Name: strp("w"), Servers: []string{a.ID},
		Targets:    []ScheduleTarget{{Destination: d.ID, Keep: 2}},
		Recurrence: &Recurrence{Every: "daily", Time: "03:00"}}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	if s := runScheduleAndWait(t, mgr, sched.ID); s.LastErr != "" {
		t.Fatalf("upload: %s", s.LastErr)
	}
	list, err := mgr.ListRemoteBackups(context.Background(), a, d.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("remote list: %v %v", list, err)
	}

	mu.Lock()
	stalling = true
	mu.Unlock()
	restored := make(chan error, 1)
	go func() { restored <- mgr.RestoreFromDestination(a, d.ID, list[0].Object, "", "", "tester") }()
	select {
	case <-started:
	case err := <-restored:
		t.Fatalf("restore finished before its download stalled: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the download never started")
	}

	backedUp := make(chan error, 1)
	go func() { _, err := mgr.CreateBackup(b, "", "tester"); backedUp <- err }()
	select {
	case err := <-backedUp:
		if err != nil {
			t.Fatalf("backup of another server: %v", err)
		}
	case <-time.After(10 * time.Second):
		close(release)
		<-backedUp
		<-restored
		t.Fatal("a backup of another server waited on a remote download (and held that server's filesystem gate meanwhile)")
	}
	close(release)
	if err := <-restored; err != nil {
		t.Fatalf("restore: %v", err)
	}
}

// Without the lease, a download yields to whatever else fills the disk: it
// stops once the rest of it plus the reserve no longer fits.
func TestRemoteDownloadStopsBeforeEatingTheReserve(t *testing.T) {
	free := int64(1 << 40)
	restore := diskFree
	diskFree = func(string) (int64, error) { return free, nil }
	defer func() { diskFree = restore }()

	var sink strings.Builder
	w := &reserveWriter{w: &sink, dir: t.TempDir(), remaining: 3 * reserveCheckEvery}
	chunk := strings.Repeat("x", reserveCheckEvery)
	if _, err := w.Write([]byte(chunk)); err != nil {
		t.Fatalf("first chunk with room: %v", err)
	}
	free = 2*reserveCheckEvery + importFreeMargin - 1 // another writer took space
	if _, err := w.Write([]byte(chunk)); err == nil || !strings.Contains(err.Error(), "reserve") {
		t.Fatalf("download kept writing into the reserve: %v", err)
	}
}
