package arcade

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Off-site backups end to end against the local backend: real archives of
// simulated servers, real uploads, retention, encryption, restore, failure
// reporting. No network and no cloud credentials.

func strp(s string) *string { return &s }
func boolp(b bool) *bool    { return &b }

func newLocalDestination(t *testing.T, mgr *Manager, name string, in DestinationInput) (*BackupDestination, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "offsite-"+name)
	in.Name, in.Kind, in.Path = strp(name), "local", strp(root)
	d, err := mgr.CreateDestination(in, "tester")
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}
	return d, root
}

func runScheduleAndWait(t *testing.T, mgr *Manager, id string) *BackupSchedule {
	t.Helper()
	before, _ := mgr.offsite.schedule(id)
	if err := mgr.RunScheduleNow(id, "tester"); err != nil {
		t.Fatalf("run now: %v", err)
	}
	var after *BackupSchedule
	waitFor(t, 60*time.Second, func() bool {
		after, _ = mgr.offsite.schedule(id)
		mgr.offsite.mu.Lock()
		running := mgr.offsite.running[id]
		mgr.offsite.mu.Unlock()
		return !running && after.Runs > before.Runs
	})
	return after
}

func remoteNames(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	slices.Sort(out)
	return out
}

func statusFor(s *BackupSchedule, server, dest string) TargetStatus {
	for _, st := range s.Status {
		if st.Server == server && st.Destination == dest {
			return st
		}
	}
	return TargetStatus{}
}

func auditHas(mgr *Manager, action, contains string) bool {
	for _, e := range mgr.auth.Audit(0) {
		if e.Action == action && strings.Contains(e.Target+" "+e.Detail, contains) {
			return true
		}
	}
	return false
}

func TestScheduleCopiesEveryServerAndKeepsNewestN(t *testing.T) {
	_, mgr := newTestAgent(t)
	servers := mgr.List()
	a, b := servers[0], servers[1]
	d, root := newLocalDestination(t, mgr, "nas", DestinationInput{})

	sched, err := mgr.CreateSchedule(ScheduleInput{
		Name: strp("nightly"), Servers: []string{a.ID, b.ID},
		Targets:    []ScheduleTarget{{Destination: d.ID, Keep: 2}},
		Recurrence: &Recurrence{Every: "daily", Time: "03:00"},
	}, "tester")
	if err != nil {
		t.Fatal(err)
	}

	var runs [][]string
	for i := 0; i < 3; i++ {
		s := runScheduleAndWait(t, mgr, sched.ID)
		if s.RunState != "completed" || s.LastErr != "" {
			t.Fatalf("run %d: state %s err %q", i, s.RunState, s.LastErr)
		}
		runs = append(runs, remoteNames(t, filepath.Join(root, a.ID, sched.ID)))
		time.Sleep(5 * time.Millisecond) // distinct millisecond backup ids
	}
	if len(runs[0]) != 1 || len(runs[1]) != 2 || len(runs[2]) != 2 {
		t.Fatalf("copies per run = %v, want 1, 2, 2", runs)
	}
	// Retention dropped the oldest and kept the newest two.
	if slices.Contains(runs[2], runs[0][0]) || !slices.Contains(runs[2], runs[1][1]) {
		t.Fatalf("wrong copy pruned: %v", runs)
	}
	if got := remoteNames(t, filepath.Join(root, b.ID, sched.ID)); len(got) != 2 {
		t.Fatalf("second server copies = %v", got)
	}

	// Remote copies are byte-identical to the local archives.
	for _, name := range runs[2] {
		remote, _ := os.ReadFile(filepath.Join(root, a.ID, sched.ID, name))
		local, err := os.ReadFile(filepath.Join(mgr.backupDir(a.ID), name))
		if err != nil || string(remote) != string(local) {
			t.Fatalf("%s differs from the local archive (%v)", name, err)
		}
	}

	s, _ := mgr.offsite.schedule(sched.ID)
	for _, id := range []string{a.ID, b.ID} {
		local, remote := statusFor(s, id, ""), statusFor(s, id, d.ID)
		if local.LastSuccess == 0 || remote.LastSuccess == 0 || remote.LastSize == 0 || remote.LastError != "" {
			t.Fatalf("status for %s: local %+v remote %+v", id, local, remote)
		}
	}
	if len(s.History) != 3 || s.Runs != 3 {
		t.Fatalf("history %d runs %d", len(s.History), s.Runs)
	}
	for _, act := range []string{"backup.offsite.upload", "backup.offsite.prune", "backup.schedule.run"} {
		if !auditHas(mgr, act, "") {
			t.Errorf("no %s audit entry", act)
		}
	}

	// A running schedule cannot be started twice, and a destination in use
	// cannot be deleted.
	if err := mgr.DeleteDestination(d.ID, "tester"); err == nil {
		t.Error("a destination a schedule targets was deleted")
	}
	// Listing for restore shows exactly the kept copies.
	list, err := mgr.ListRemoteBackups(context.Background(), a, d.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("remote list: %v %v", list, err)
	}
}

// A failed upload must leave every earlier copy where it was, record the
// failure against the right server and destination, and tell the webhook.
func TestFailedCopyKeepsOldCopiesAndNotifies(t *testing.T) {
	t.Setenv("TEPLOY_ARCADE_ALLOW_PRIVATE_WEBHOOKS", "1")
	var mu sync.Mutex
	var hooks []map[string]any
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		hooks = append(hooks, body)
		mu.Unlock()
		w.WriteHeader(204)
	}))
	defer hook.Close()

	_, mgr := newTestAgent(t)
	a := mgr.List()[0]
	d, root := newLocalDestination(t, mgr, "usb", DestinationInput{})
	sched, err := mgr.CreateSchedule(ScheduleInput{
		Name: strp("hourly-ish"), Servers: []string{a.ID},
		Targets:    []ScheduleTarget{{Destination: d.ID, Keep: 1}},
		Recurrence: &Recurrence{Every: "daily", Time: "03:00"},
		NotifyKind: strp("webhook"), NotifyURL: hook.URL + "/hook?token=s3cret",
	}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	runScheduleAndWait(t, mgr, sched.ID)
	dir := filepath.Join(root, a.ID, sched.ID)
	good := remoteNames(t, dir)
	if len(good) != 1 {
		t.Fatalf("first run copies = %v", good)
	}
	mu.Lock()
	if len(hooks) != 0 {
		t.Fatal("a successful run notified")
	}
	mu.Unlock()

	// Break the destination: its root becomes a file. The copy fails before
	// anything is written; the earlier copy is moved aside, untouched.
	aside := root + ".aside"
	if err := os.Rename(root, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := runScheduleAndWait(t, mgr, sched.ID)
	if s.RunState != "failed" || s.LastErr == "" {
		t.Fatalf("broken destination: state %s err %q", s.RunState, s.LastErr)
	}
	st := statusFor(s, a.ID, d.ID)
	if st.LastFailure == 0 || st.LastError == "" || st.LastSuccess == 0 {
		t.Fatalf("failure not recorded (or success forgotten): %+v", st)
	}
	if local := statusFor(s, a.ID, ""); local.LastFailure != 0 {
		t.Fatalf("the local archive step was blamed: %+v", local)
	}
	if got := remoteNames(t, filepath.Join(aside, a.ID, sched.ID)); !slices.Equal(got, good) {
		t.Fatalf("earlier copies changed after a failed run: %v -> %v", good, got)
	}
	waitFor(t, 10*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return len(hooks) == 1 })
	mu.Lock()
	if hooks[0]["event"] != "backup.failed" || hooks[0]["schedule_id"] != sched.ID {
		t.Fatalf("webhook payload: %v", hooks[0])
	}
	mu.Unlock()
	if !auditHas(mgr, "backup.offsite.failed", a.ID) || !auditHas(mgr, "backup.notify", sched.ID) {
		t.Error("failure or notification not audited")
	}
	for _, e := range mgr.auth.Audit(0) {
		if strings.Contains(e.Detail, "s3cret") {
			t.Fatalf("the webhook URL reached the audit log: %+v", e)
		}
	}

	// Repaired, the next run succeeds and retention (keep 1) then removes
	// the old copy - only after the new one is verified.
	os.Remove(root)
	if err := os.Rename(aside, root); err != nil {
		t.Fatal(err)
	}
	s = runScheduleAndWait(t, mgr, sched.ID)
	if s.RunState != "completed" {
		t.Fatalf("after repair: %s %q", s.RunState, s.LastErr)
	}
	after := remoteNames(t, dir)
	if len(after) != 1 || after[0] == good[0] {
		t.Fatalf("after repair copies = %v (was %v)", after, good)
	}
}

// Restore from a remote, through an encrypted destination: download, decrypt,
// and the same restore transaction a local backup uses.
func TestRestoreFromAnEncryptedDestination(t *testing.T) {
	_, mgr := newTestAgent(t)
	s := mgr.List()[0]
	d, root := newLocalDestination(t, mgr, "vault", DestinationInput{
		Encrypt: boolp(true), Passphrase: "correct horse battery staple",
	})
	sched, err := mgr.CreateSchedule(ScheduleInput{
		Name: strp("weekly"), Servers: []string{s.ID},
		Targets:    []ScheduleTarget{{Destination: d.ID, Keep: 3}},
		Recurrence: &Recurrence{Every: "weekly", Time: "04:00", Weekdays: []int{0}},
	}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.WriteFile(s, "world/level.dat", "the world as it was"); err != nil {
		t.Fatal(err)
	}
	runScheduleAndWait(t, mgr, sched.ID)

	names := remoteNames(t, filepath.Join(root, s.ID, sched.ID))
	if len(names) != 1 || !strings.HasSuffix(names[0], ".tar.gz.age") {
		t.Fatalf("encrypted copy = %v", names)
	}
	raw, _ := os.ReadFile(filepath.Join(root, s.ID, sched.ID, names[0]))
	if !strings.HasPrefix(string(raw), "age-encryption.org/v1") {
		t.Fatal("the remote copy is not age-encrypted")
	}

	// Remove every local backup so the remote copy is the only one.
	local, _ := mgr.ListBackups(s)
	for _, b := range local {
		if err := mgr.DeleteBackup(s, b.ID, "tester"); err != nil {
			t.Fatal(err)
		}
	}
	if err := mgr.WriteFile(s, "world/level.dat", "griefed"); err != nil {
		t.Fatal(err)
	}

	object := s.ID + "/" + sched.ID + "/" + names[0]
	if err := mgr.RestoreFromDestination(s, d.ID, object, "", "wrong passphrase!", "tester"); err == nil {
		t.Fatal("a wrong passphrase restored")
	}
	if got, _ := mgr.ReadFile(s, "world/level.dat"); got != "griefed" {
		t.Fatalf("a failed restore changed the world: %q", got)
	}
	for _, bad := range []string{"../" + object, s.ID + "/../x/" + names[0], "other/" + sched.ID + "/" + names[0]} {
		if err := mgr.RestoreFromDestination(s, d.ID, bad, "", "", "tester"); err == nil {
			t.Errorf("object %q was accepted", bad)
		}
	}
	// No passphrase supplied: the destination's stored one is used.
	if err := mgr.RestoreFromDestination(s, d.ID, object, "", "", "tester"); err != nil {
		t.Fatalf("restore from destination: %v", err)
	}
	if got, _ := mgr.ReadFile(s, "world/level.dat"); got != "the world as it was" {
		t.Fatalf("restored world = %q", got)
	}
	// The download was a private temporary file: nothing was published
	// under backups/ and nothing was left behind.
	ents, _ := os.ReadDir(mgr.backupDir(s.ID))
	for _, e := range ents {
		if strings.Contains(e.Name(), "remote") || strings.HasPrefix(e.Name(), ".arcade-tmp") {
			t.Fatalf("download left %s behind", e.Name())
		}
	}
	if !auditHas(mgr, "backup.restore", "off-site vault") {
		t.Error("restore from a destination not audited")
	}
}

func TestDestinationSecretsAreWriteOnlyAndPrivate(t *testing.T) {
	srv, mgr := newAuthedTestAgent(t)
	defer srv.Close()
	admin, operator, viewer := threeUsers(t, mgr)

	body := `{"name":"fylun","kind":"webdav","path":"/backups","options":{"url":"https://files.example.test/dav","user":"arcade"},"secrets":{"pass":"hunter2-secret"},"encrypt":true,"passphrase":"a long passphrase here"}`
	code, out := doAsBody(t, srv.URL, admin, "POST", "/api/backup/destinations", body)
	if code != 201 {
		t.Fatalf("create = %d %s", code, out)
	}
	var created map[string]any
	_ = json.Unmarshal([]byte(out), &created)
	id, _ := created["id"].(string)
	for _, who := range []string{admin, operator, viewer} {
		for _, p := range []string{"/api/backup/destinations", "/api/backup/overview", "/api/backup/schedules"} {
			_, out := doAsBody(t, srv.URL, who, "GET", p, "")
			if strings.Contains(out, "hunter2") || strings.Contains(out, "long passphrase") {
				t.Fatalf("%s leaked a secret: %s", p, out)
			}
		}
	}
	if !strings.Contains(out, `"pass"`) || !strings.Contains(out, `"passphrase_set":true`) {
		t.Fatalf("the view does not say which secrets are set: %s", out)
	}
	for _, f := range []string{destinationsFileName, secretsFileName} {
		info, err := os.Stat(filepath.Join(mgr.dataDir, f))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v (%v)", f, info, err)
		}
	}
	if raw, _ := os.ReadFile(filepath.Join(mgr.dataDir, destinationsFileName)); strings.Contains(string(raw), "hunter2") {
		t.Fatal("a secret was written to the settings file")
	}
	for _, e := range mgr.auth.Audit(0) {
		if strings.Contains(e.Detail, "hunter2") {
			t.Fatal("a secret reached the audit log")
		}
	}

	// An update without secrets keeps them; clearing removes them.
	if code, out := doAsBody(t, srv.URL, admin, "PATCH", "/api/backup/destinations/"+id, `{"name":"fylun2"}`); code != 200 {
		t.Fatalf("patch = %d %s", code, out)
	}
	if _, sec, _ := mgr.offsite.destination(id); sec["pass"] != "hunter2-secret" {
		t.Fatal("an unrelated update dropped a secret")
	}

	// Roles: viewers see the overview, only admins see or change destinations,
	// operators may run a schedule.
	checks := []struct {
		token, method, path, body string
		want                      int
	}{
		{viewer, "GET", "/api/backup/overview", "", 200},
		{viewer, "GET", "/api/backup/destinations", "", 403},
		{operator, "GET", "/api/backup/destinations", "", 403},
		{operator, "POST", "/api/backup/destinations", body, 403},
		{operator, "DELETE", "/api/backup/destinations/" + id, "", 403},
		{operator, "POST", "/api/backup/destinations/" + id + "/test", "{}", 403},
		{viewer, "POST", "/api/backup/schedules/nope/run", "{}", 403},
		{operator, "POST", "/api/backup/schedules/nope/run", "{}", 400},
		{operator, "POST", "/api/servers/" + mgr.List()[0].ID + "/offsite/" + id + "/restore", `{"object":"x"}`, 403},
		{viewer, "GET", "/api/servers/" + mgr.List()[0].ID + "/offsite/" + id + "/backups", "", 403},
	}
	for _, c := range checks {
		if got, out := doAsBody(t, srv.URL, c.token, c.method, c.path, c.body); got != c.want {
			t.Errorf("%s %s = %d, want %d (%s)", c.method, c.path, got, c.want, out)
		}
	}
}

func doAsBody(t *testing.T, base, token, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cookie", "gss_session="+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestLocalDestinationMustBeOutsideTheDataDirectory(t *testing.T) {
	_, mgr := newTestAgent(t)
	for _, p := range []string{mgr.dataDir, filepath.Join(mgr.dataDir, "backups", "x"), filepath.Dir(mgr.dataDir), "/", "relative/path"} {
		if _, err := mgr.CreateDestination(DestinationInput{Name: strp("x"), Kind: "local", Path: strp(p)}, "tester"); err == nil {
			t.Errorf("local destination %q accepted", p)
		}
	}
	if _, err := mgr.CreateDestination(DestinationInput{Name: strp("x"), Kind: "local", Path: strp(t.TempDir()),
		Encrypt: boolp(true), Recipients: []string{"age1pq1notreal"}}, "tester"); err == nil {
		t.Error("an invalid recipient was accepted")
	}
}

// The agent surface: read-only listings and "run now", scoped to the token's
// servers, with no secrets, no delete and no restore.
func TestMCPBackupToolsAreScopedAndSecretFree(t *testing.T) {
	t.Setenv("TEPLOY_ARCADE_ALLOW_PRIVATE_WEBHOOKS", "1")
	srv, mgr := newTestAgent(t)
	defer srv.Close()
	servers := mgr.List()
	a, b := servers[0], servers[1]
	d, _ := newLocalDestination(t, mgr, "nas", DestinationInput{Encrypt: boolp(true), Passphrase: "passphrase-not-for-agents"})
	mine, err := mgr.CreateSchedule(ScheduleInput{Name: strp("mine"), Servers: []string{a.ID},
		Targets: []ScheduleTarget{{Destination: d.ID, Keep: 1}}, Recurrence: &Recurrence{Every: "daily", Time: "01:00"},
		NotifyKind: strp("discord"), NotifyURL: "http://127.0.0.1:1/webhook-secret"}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	both, err := mgr.CreateSchedule(ScheduleInput{Name: strp("both"), Servers: []string{a.ID, b.ID},
		Recurrence: &Recurrence{Every: "daily", Time: "02:00"}}, "tester")
	if err != nil {
		t.Fatal(err)
	}

	tok, err := mgr.mcp.IssueScoped("agent", []string{a.ID}, []string{"server.read", "backup.read", "backup.run"})
	if err != nil {
		t.Fatal(err)
	}
	call := func(name string, args map[string]any) (string, bool) {
		return toolText(t, rpc(t, srv, tok, "tools/call", map[string]any{"name": name, "arguments": args}))
	}
	out, isErr := call("arcade_list_backup_schedules", map[string]any{})
	if isErr || !strings.Contains(out, mine.ID) || strings.Contains(out, both.ID) {
		t.Fatalf("schedules visible to a token scoped to one server: %s", out)
	}
	out, isErr = call("arcade_list_backup_destinations", map[string]any{})
	if isErr || !strings.Contains(out, d.ID) {
		t.Fatalf("destinations: %s", out)
	}
	for _, leak := range []string{"passphrase-not-for-agents", "webhook-secret", "/offsite-", "notify"} {
		if strings.Contains(out, leak) {
			t.Fatalf("MCP listing leaked %q", leak)
		}
	}
	if out, isErr = call("arcade_run_backup_schedule", map[string]any{"id": both.ID}); !isErr {
		t.Fatalf("ran a schedule covering an out-of-scope server: %s", out)
	}
	if out, isErr = call("arcade_run_backup_schedule", map[string]any{"id": mine.ID}); isErr {
		t.Fatalf("run in scope: %s", out)
	}
	waitFor(t, 60*time.Second, func() bool { s, _ := mgr.offsite.schedule(mine.ID); return s.Runs == 1 })

	// A token without backup.read sees nothing.
	plain, _ := mgr.mcp.IssueScoped("plain", []string{a.ID}, []string{"server.read"})
	out, isErr = toolText(t, rpc(t, srv, plain, "tools/call", map[string]any{"name": "arcade_list_backup_schedules", "arguments": map[string]any{}}))
	if !isErr {
		t.Fatalf("a token without backup.read listed schedules: %s", out)
	}
	// No destructive or secret-bearing tool exists.
	list := rpc(t, srv, tok, "tools/list", map[string]any{})
	raw, _ := json.Marshal(list)
	for _, banned := range []string{"restore", "delete_backup", "destination_secret", "create_destination"} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("MCP exposes %q", banned)
		}
	}
}

func TestDeletingAServerRemovesItFromSchedules(t *testing.T) {
	_, mgr := newTestAgent(t)
	servers := mgr.List()
	a, b := servers[0], servers[1]
	only, err := mgr.CreateSchedule(ScheduleInput{Name: strp("only-a"), Servers: []string{a.ID},
		Recurrence: &Recurrence{Every: "monthly", Time: "05:00", MonthDay: 31}}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	shared, err := mgr.CreateSchedule(ScheduleInput{Name: strp("a-and-b"), Servers: []string{a.ID, b.ID},
		Recurrence: &Recurrence{Every: "daily", Time: "05:00"}}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	mgr.offsite.dropServer(a.ID)
	s1, _ := mgr.offsite.schedule(only.ID)
	s2, _ := mgr.offsite.schedule(shared.ID)
	if s1.Enabled || len(s1.Servers) != 0 {
		t.Fatalf("a schedule left with no servers stays enabled: %+v", s1)
	}
	if !slices.Equal(s2.Servers, []string{b.ID}) || !s2.Enabled {
		t.Fatalf("shared schedule after delete: %+v", s2)
	}
}

// A schedule is claimed durably before it runs: a panel restarted after the
// claim neither replays nor skips it, and a schedule left "running" by a
// crash comes back as interrupted.
func TestScheduleStateSurvivesARestart(t *testing.T) {
	_, mgr := newTestAgent(t)
	a := mgr.List()[0]
	sched, err := mgr.CreateSchedule(ScheduleInput{Name: strp("n"), Servers: []string{a.ID},
		Recurrence: &Recurrence{Every: "daily", Time: "03:00"}}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.offsite.claim(sched.ID, "", "tester"); err != nil {
		t.Fatal(err)
	}
	re := newOffsiteStore(mgr.dataDir)
	s, ok := re.schedule(sched.ID)
	if !ok || s.RunState != "interrupted" || s.Claimed != sched.Claimed {
		t.Fatalf("after restart: %+v", s)
	}
	if _, due := s.Recurrence.Due(time.Now(), s.Claimed); due {
		t.Fatal("a fresh schedule owes a run after restart")
	}
	mgr.offsite.finish(sched.ID, 0, nil)
}

// The scheduler tick starts an owed occurrence exactly once.
func TestSchedulerTickRunsAnOwedOccurrenceOnce(t *testing.T) {
	_, mgr := newTestAgent(t)
	a := mgr.List()[0]
	sched, err := mgr.CreateSchedule(ScheduleInput{Name: strp("tick"), Servers: []string{a.ID},
		Recurrence: &Recurrence{Every: "daily", Time: "00:00", TZ: "UTC"}}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	// Pretend the last claimed occurrence was two days ago: one run is owed
	// (catch-up runs once, not once per missed day).
	old := time.Now().UTC().AddDate(0, 0, -2).Format(civilLayout)
	mgr.offsite.mutateSchedule(sched.ID, func(s *BackupSchedule) { s.Claimed = old })
	latest, _, _ := sched.Recurrence.Latest(time.Now())

	mgr.sched.dispatchBackupSchedules(time.Now())
	waitFor(t, 60*time.Second, func() bool {
		s, _ := mgr.offsite.schedule(sched.ID)
		return s.Runs == 1 && s.RunState == "completed"
	})
	s, _ := mgr.offsite.schedule(sched.ID)
	if s.Claimed != latest || s.Pending != "" || s.History[0].Occurrence != latest || s.History[0].Actor != "scheduler" {
		t.Fatalf("after the tick: %+v", s)
	}
	for i := 0; i < 3; i++ {
		mgr.sched.dispatchBackupSchedules(time.Now())
	}
	time.Sleep(200 * time.Millisecond)
	if s, _ := mgr.offsite.schedule(sched.ID); s.Runs != 1 {
		t.Fatalf("the same occurrence ran %d times", s.Runs)
	}
	if list, _ := mgr.ListBackups(a); len(list) != 1 || !strings.Contains(list[0].Note, "tick") {
		t.Fatalf("local backup from the tick: %+v", list)
	}
}

// The schedule dialog sends the recurrence with every save. Renaming a
// schedule (or changing its note) while an occurrence waits for a run slot
// must not drop that occurrence, nor re-claim the calendar; only a changed
// rule rebases it.
func TestEditingAScheduleKeepsAPendingOccurrence(t *testing.T) {
	_, mgr := newTestAgent(t)
	a := mgr.List()[0]
	rec := Recurrence{Every: "weekly", Time: "06:00", Weekdays: []int{0}, TZ: "America/Los_Angeles"}
	sched, err := mgr.CreateSchedule(ScheduleInput{Name: strp("weekly"), Servers: []string{a.ID}, Recurrence: &rec}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().AddDate(0, 0, -14).Format(civilLayout)
	mgr.offsite.mutateSchedule(sched.ID, func(s *BackupSchedule) { s.Claimed = old })
	owed, ok := sched.Recurrence.Due(time.Now(), old)
	if !ok || !mgr.offsite.markPending(sched.ID, owed) {
		t.Fatal("could not mark an occurrence pending")
	}

	same := Recurrence{Every: "weekly", Time: "06:00", Weekdays: []int{0, 0}, TZ: "America/Los_Angeles"}
	if _, err := mgr.UpdateSchedule(sched.ID, ScheduleInput{Name: strp("weekly offsite"), Note: strp("n"), Recurrence: &same}, "tester"); err != nil {
		t.Fatal(err)
	}
	s, _ := mgr.offsite.schedule(sched.ID)
	if s.Pending != owed || s.Claimed != old {
		t.Fatalf("an edit that kept the rule dropped the owed run: pending %q claimed %q, want %q %q", s.Pending, s.Claimed, owed, old)
	}

	changed := Recurrence{Every: "weekly", Time: "07:00", Weekdays: []int{0}, TZ: "America/Los_Angeles"}
	if _, err := mgr.UpdateSchedule(sched.ID, ScheduleInput{Recurrence: &changed}, "tester"); err != nil {
		t.Fatal(err)
	}
	s, _ = mgr.offsite.schedule(sched.ID)
	latest, _, _ := changed.Latest(time.Now())
	if s.Pending != "" || s.Claimed != latest {
		t.Fatalf("a changed rule did not rebase: pending %q claimed %q", s.Pending, s.Claimed)
	}
}

// The browse listing is capped, and the cap keeps the NEWEST copies across
// every schedule folder: it used to stop each folder's loop at the cap but
// carry on through the next folder, and cut by listing order, not by age.
func TestRemoteListingCapKeepsTheNewestAcrossSchedules(t *testing.T) {
	_, mgr := newTestAgent(t)
	s := mgr.List()[0]
	d, root := newLocalDestination(t, mgr, "many", DestinationInput{})
	write := func(sched string, day, n int) {
		dir := filepath.Join(root, s.ID, sched)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("2026%04d-%06d-000-%s.tar.gz", day, i, s.ID)
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	write("a-old", 101, 1500)   // January: older, listed first
	write("bnewer", 1201, 1500) // December: newer
	write("c-more", 601, 100)   // a third folder past the cap
	list, err := mgr.ListRemoteBackups(context.Background(), s, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != maxRemoteListing {
		t.Fatalf("listing returned %d copies, cap is %d", len(list), maxRemoteListing)
	}
	for _, b := range list[:1500] {
		if b.Schedule != "bnewer" {
			t.Fatalf("an older copy displaced a newer one: %+v", b)
		}
	}
}
