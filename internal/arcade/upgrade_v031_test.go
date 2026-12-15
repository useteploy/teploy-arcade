package arcade

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testdata/upgrade-v0.31.0 is a data directory written by a real v0.31.0
// panel (built from the tag, driven through its own HTTP API): five seeded
// servers, two tasks (a daily one and a one-shot with seconds), two backups of
// one server (one with a .note), retention 5, a second user and an MCP token.
// The live panel jumps from v0.31.0 straight to this branch, so this is the
// state it will meet.
func copyFixture(t *testing.T, name string) string {
	t.Helper()
	src := filepath.Join("testdata", name)
	dst := filepath.Join(t.TempDir(), "data")
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if base := d.Name(); base == "users.json" || base == "audit.json" || base == "mcp-tokens.json" {
			mode = 0o600
		}
		return os.WriteFile(target, b, mode)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestUpgradeFromV031LoadsEveryStateFileWithoutLoss(t *testing.T) {
	dir := copyFixture(t, "upgrade-v0.31.0")
	tasksBefore, _ := os.ReadFile(filepath.Join(dir, "tasks.json"))
	serversBefore, _ := os.ReadFile(filepath.Join(dir, "servers.json"))

	if err := LoadTemplates(dir); err != nil {
		t.Fatalf("templates: %v", err)
	}
	m := NewManager(dir, NewHub())
	t.Cleanup(m.Close)
	if err := m.auth.Load(); err != nil {
		t.Fatalf("users: %v", err)
	}
	if err := m.Load(); err != nil {
		t.Fatalf("servers: %v", err)
	}

	// Servers: all five, same identities, retention preserved.
	want := []string{"s397801", "s397802", "s397803", "s397804", "s397805"}
	for _, id := range want {
		if m.Get(id) == nil {
			t.Fatalf("server %s lost on upgrade", id)
		}
	}
	if got := len(m.List()); got != len(want) {
		t.Fatalf("expected %d servers, got %d", len(want), got)
	}
	s := m.Get("s397801")
	s.mu.Lock()
	keep, name := s.BackupKeep, s.Name
	s.mu.Unlock()
	if keep != 5 || name != "My Purpur Server" {
		t.Fatalf("server record changed: keep=%d name=%q", keep, name)
	}

	// Users: both accounts, original password still works.
	if _, err := m.auth.Login("admin", "fixture-password"); err != nil {
		t.Fatalf("admin cannot sign in after upgrade: %v", err)
	}
	if _, err := m.auth.Login("viewer1", "fixture-password-2"); err != nil {
		t.Fatalf("viewer cannot sign in after upgrade: %v", err)
	}

	// Audit: the legacy audit.json history is still readable.
	found := false
	for _, e := range m.auth.Audit(0) {
		if e.Action == "backup.create" && strings.Contains(e.Detail, "20261214-200628-316-s397801") {
			found = true
		}
	}
	if !found {
		t.Fatal("v0.31.0 audit history lost")
	}

	// Tasks: both, unchanged, and the file is not rewritten by loading.
	tasks := m.sched.List("s397801")
	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(tasks))
	}
	byName := map[string]*Task{}
	for _, tk := range tasks {
		byName[tk.Name] = tk
	}
	daily, once := byName["Nightly backup"], byName["One-shot restart"]
	if daily == nil || once == nil || !daily.Repeat || once.Repeat || !daily.Enabled || !once.Enabled ||
		daily.Time != "04:00" || once.Time != "05:30:15" || daily.Commands != "say backing up; !backup nightly" {
		t.Fatalf("tasks changed on load: %+v %+v", daily, once)
	}
	// They still behave as v0.31.0 tasks: host-local clock, daily repeat.
	now := time.Date(2027, 1, 2, 3, 0, 0, 0, time.Local)
	if next := daily.NextRun(now); next.Hour() != 4 || next.Day() != 2 {
		t.Fatalf("daily task next run = %v", next)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "tasks.json")); !bytes.Equal(after, tasksBefore) {
		t.Fatal("loading rewrote tasks.json")
	}

	// Backups: both archives and the note, still restorable.
	list, err := m.ListBackups(s)
	if err != nil || len(list) != 2 {
		t.Fatalf("backups: %v %v", list, err)
	}
	notes := map[string]string{}
	for _, b := range list {
		notes[b.ID] = b.Note
	}
	if notes["20261214-200628-316-s397801"] != "before upgrade" {
		t.Fatalf("backup note lost: %v", notes)
	}
	if err := m.RestoreBackup(s, "20261214-200628-316-s397801", "test"); err != nil {
		t.Fatalf("a v0.31.0 backup does not restore: %v", err)
	}

	// Off-site state starts empty and loading creates none of its files: a
	// panel rolled back to v0.31.0 finds its data dir as it left it.
	if len(m.offsite.listDestinations()) != 0 || len(m.offsite.listSchedules()) != 0 {
		t.Fatal("off-site state invented on upgrade")
	}
	for _, f := range []string{destinationsFileName, secretsFileName, schedulesFileName} {
		if _, err := os.Stat(filepath.Join(dir, f)); !os.IsNotExist(err) {
			t.Fatalf("%s created by loading", f)
		}
	}
	// servers.json may be rewritten by Load (it was before this branch too);
	// it must still carry every v0.31.0 server.
	after, _ := os.ReadFile(filepath.Join(dir, "servers.json"))
	for _, id := range want {
		if bytes.Contains(serversBefore, []byte(id)) && !bytes.Contains(after, []byte(id)) {
			t.Fatalf("servers.json lost %s", id)
		}
	}

	// Documented upgrade behaviour inherited from main (not this branch):
	// v0.31.0 MCP tokens predate scoped tokens and must be reissued.
	toks := m.mcp.List()
	if len(toks) != 1 || toks[0]["requires_reissue"] != true {
		t.Fatalf("v0.31.0 MCP token state: %v", toks)
	}
}
