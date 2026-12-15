package arcade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/useteploy/teploy-arcade/internal/backupdest"
)

// transferTimeout bounds one upload or download. Generous on purpose: a
// 2.3 GB archive over a slow uplink takes hours, and rclone's own idle
// timeouts already catch a stalled connection long before this.
const transferTimeout = 12 * time.Hour

// remoteDir is where one schedule keeps one server's copies on a destination.
// Per-schedule folders keep retention independent: a weekly schedule keeping
// 4 can never prune a monthly schedule's copies on the same destination.
func remoteDir(serverID, scheduleID string) string { return serverID + "/" + scheduleID }

var backupNameRe = regexp.MustCompile(`^([0-9]{8}-[0-9]{6}-[0-9]{3}-[A-Za-z0-9-]+)\.tar\.gz(\.age)?$`)

// remoteBackupOf reports the backup ID an object name carries, if it is a
// copy of this server made by this panel. Anything else on the destination
// is never listed for restore and never pruned.
func remoteBackupOf(serverID, name string) (string, bool) {
	m := backupNameRe.FindStringSubmatch(name)
	if m == nil || !strings.HasSuffix(m[1], "-"+serverID) || !validBackupID(m[1]) {
		return "", false
	}
	return m[1], true
}

func (m *Manager) openRemote(ctx context.Context, d *BackupDestination, secrets map[string]string) (*backupdest.Remote, error) {
	o := m.offsite
	id := d.ID
	return backupdest.Open(ctx, d.settings(secrets, o.stateDir(), func(k, v string) { o.setDestSecret(id, k, v) }))
}

// ------------------------------------------------------------ scheduling

// markPending records an owed occurrence before any run slot is sought, so
// a busy panel or a restart cannot lose it.
func (o *offsiteStore) markPending(id, occurrence string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.scheduleLocked(id)
	if s == nil || !s.Enabled || s.Pending != "" || occurrence <= s.Claimed {
		return s != nil && s.Pending == occurrence && occurrence != ""
	}
	next := make([]*BackupSchedule, 0, len(o.schedules))
	for _, x := range o.schedules {
		if x.ID == id {
			cp := cloneSchedule(x)
			cp.Pending, cp.RunState = occurrence, "pending"
			next = append(next, cp)
		} else {
			next = append(next, x)
		}
	}
	return o.commitSchedulesLocked(next) == nil
}

// dispatchBackupSchedules is the backup-schedule half of the scheduler tick.
// It shares the task slots: backups and tasks contend for the same disks.
func (sc *Scheduler) dispatchBackupSchedules(now time.Time) {
	o := sc.mgr.offsite
	for _, s := range o.listSchedules() {
		if !s.Enabled {
			continue
		}
		occ := s.Pending
		if occ == "" {
			d, ok := s.Recurrence.Due(now, s.Claimed)
			if !ok || !o.markPending(s.ID, d) {
				continue
			}
			occ = d
		}
		select {
		case sc.slots <- struct{}{}:
			if err := sc.mgr.startSchedule(s.ID, occ, "scheduler", sc.slots); err != nil && !errors.Is(err, errScheduleRunning) {
				log.Printf("backup schedule %s: %v", s.Name, err)
			}
		default:
		}
	}
}

var errScheduleRunning = errors.New("this schedule is already running")

// RunScheduleNow starts a schedule immediately ("Run now", MCP). It does not
// claim an occurrence, so the next scheduled run still happens.
func (m *Manager) RunScheduleNow(id, actor string) error {
	select {
	case m.sched.slots <- struct{}{}:
	default:
		return fmt.Errorf("all task execution slots are busy; try again shortly")
	}
	return m.startSchedule(id, "", actor, m.sched.slots)
}

// startSchedule claims a run (durably) and executes it on an owned worker.
// The caller has already taken one slot; it is released when the run ends or
// if the claim fails.
func (m *Manager) startSchedule(id, occurrence, actor string, slots chan struct{}) error {
	snap, err := m.offsite.claim(id, occurrence, actor)
	if err != nil {
		<-slots
		return err
	}
	if !m.own(func() {
		defer func() { <-slots }()
		defer recoverPanic("backup schedule " + id)
		m.executeSchedule(snap, actor)
	}) {
		m.offsite.finish(id, 0, context.Canceled)
		<-slots
		return context.Canceled
	}
	return nil
}

// claim marks a run started before anything happens. A scheduled claim
// requires the occurrence still pending; it then becomes the claimed date.
func (o *offsiteStore) claim(id, occurrence, actor string) (*BackupSchedule, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.scheduleLocked(id)
	if s == nil {
		return nil, fmt.Errorf("no such schedule")
	}
	if o.running[id] {
		return nil, errScheduleRunning
	}
	cp := cloneSchedule(s)
	if occurrence != "" {
		if !s.Enabled || s.Pending != occurrence {
			return nil, fmt.Errorf("occurrence %s is no longer pending", occurrence)
		}
		cp.Claimed, cp.Pending = occurrence, ""
	}
	now := time.Now().Unix()
	cp.RunState, cp.LastRun = "running", now
	cp.History = append(cp.History, ScheduleRun{Started: now, Actor: actor, Occurrence: occurrence, State: "running"})
	if len(cp.History) > scheduleHistoryKept {
		cp.History = cp.History[len(cp.History)-scheduleHistoryKept:]
	}
	next := make([]*BackupSchedule, 0, len(o.schedules))
	for _, x := range o.schedules {
		if x.ID == id {
			next = append(next, cp)
		} else {
			next = append(next, x)
		}
	}
	if err := o.commitSchedulesLocked(next); err != nil {
		return nil, err
	}
	o.running[id] = true
	return cloneSchedule(cp), nil
}

func (o *offsiteStore) mutateSchedule(id string, fn func(*BackupSchedule)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	next := make([]*BackupSchedule, 0, len(o.schedules))
	found := false
	for _, x := range o.schedules {
		if x.ID == id {
			cp := cloneSchedule(x)
			fn(cp)
			next = append(next, cp)
			found = true
		} else {
			next = append(next, x)
		}
	}
	if !found {
		return
	}
	if err := o.commitSchedulesLocked(next); err != nil {
		// Status must not vanish because a disk write failed; keep it in
		// memory and say so.
		o.schedules = next
		log.Printf("off-site backups: schedule %s status could not be saved: %v", id, err)
	}
}

func (o *offsiteStore) finish(id string, failures int, runErr error) {
	o.mutateSchedule(id, func(s *BackupSchedule) {
		s.Runs++
		s.RunState = "completed"
		s.LastErr = ""
		if runErr != nil {
			s.RunState = "failed"
			s.LastErr = truncateText(runErr.Error(), 1000)
		}
		if n := len(s.History); n > 0 {
			h := &s.History[n-1]
			h.Finished, h.State, h.Failures = time.Now().Unix(), s.RunState, failures
			if runErr != nil {
				h.Error = truncateText(runErr.Error(), 500)
			}
		}
	})
	o.mu.Lock()
	delete(o.running, id)
	o.mu.Unlock()
}

func (o *offsiteStore) recordTarget(id, server, dest string, fn func(*TargetStatus)) {
	o.mutateSchedule(id, func(s *BackupSchedule) {
		for i := range s.Status {
			if s.Status[i].Server == server && s.Status[i].Destination == dest {
				fn(&s.Status[i])
				return
			}
		}
		st := TargetStatus{Server: server, Destination: dest}
		fn(&st)
		s.Status = append(s.Status, st)
	})
}

type targetFailure struct {
	Server, ServerName, Destination, DestinationName, Error string
}

func (m *Manager) executeSchedule(snap *BackupSchedule, actor string) {
	ctx := m.ctx
	var failures []targetFailure
	fail := func(serverID, serverName, destID, destName string, err error) {
		now := time.Now().Unix()
		msg := truncateText(err.Error(), 1000)
		m.offsite.recordTarget(snap.ID, serverID, destID, func(t *TargetStatus) { t.LastFailure, t.LastError = now, msg })
		failures = append(failures, targetFailure{serverID, serverName, destID, destName, msg})
	}
	destName := func(id string) string {
		if d, _, ok := m.offsite.destination(id); ok {
			return d.Name
		}
		return id
	}
	note := snap.Note
	if note == "" {
		note = "scheduled: " + snap.Name
	}
	for _, sid := range snap.Servers {
		if ctx.Err() != nil {
			break
		}
		s := m.Get(sid)
		if s == nil {
			fail(sid, sid, "", "local", fmt.Errorf("the server no longer exists"))
			continue
		}
		b, archive, err := m.createBackup(s, note, actor, len(snap.Targets) > 0)
		if b == nil {
			if err == nil {
				err = fmt.Errorf("no backup was produced")
			}
			fail(s.ID, s.Name, "", "local", err)
			for _, t := range snap.Targets {
				fail(s.ID, s.Name, t.Destination, destName(t.Destination), fmt.Errorf("skipped: there was no new local backup to copy"))
			}
			continue
		}
		if err != nil {
			// The archive exists, but something around it failed (saves could
			// not be resumed, or it could not be reopened). Report it.
			fail(s.ID, s.Name, "", "local", err)
		} else {
			now := time.Now().Unix()
			m.offsite.recordTarget(snap.ID, s.ID, "", func(t *TargetStatus) {
				t.LastSuccess, t.LastError, t.LastSize, t.LastObject = now, "", b.Size, b.ID
			})
		}
		for _, t := range snap.Targets {
			if archive == nil {
				fail(s.ID, s.Name, t.Destination, destName(t.Destination), fmt.Errorf("skipped: the local archive could not be read"))
				continue
			}
			if ctx.Err() != nil {
				fail(s.ID, s.Name, t.Destination, destName(t.Destination), fmt.Errorf("panel shutting down"))
				continue
			}
			obj, err := m.copyOffsite(ctx, s, b, archive, snap, t, actor)
			if err != nil {
				fail(s.ID, s.Name, t.Destination, destName(t.Destination), err)
				continue
			}
			now := time.Now().Unix()
			m.offsite.recordTarget(snap.ID, s.ID, t.Destination, func(ts *TargetStatus) {
				ts.LastSuccess, ts.LastError, ts.LastSize, ts.LastObject = now, "", obj.Size, obj.Name
			})
		}
		if archive != nil {
			archive.Close()
		}
	}
	var runErr error
	if len(failures) > 0 {
		runErr = fmt.Errorf("%d step(s) failed; first: %s %s: %s", len(failures), failures[0].ServerName, failures[0].DestinationName, failures[0].Error)
	} else if ctx.Err() != nil {
		runErr = fmt.Errorf("stopped: the panel is shutting down")
	}
	m.offsite.finish(snap.ID, len(failures), runErr)
	detail := snap.Name
	if runErr != nil {
		detail += " - " + runErr.Error()
	}
	m.audit(actor, "backup.schedule.run", snap.ID, detail)
	m.broadcastEvent("backup.schedule", snap.ID)
	if len(failures) > 0 {
		m.notifyFailure(snap, failures)
	}
}

// copyOffsite uploads one finished archive and applies the target's
// retention. The archive is read from the descriptor opened while it was
// published, outside every server lock: the quiesce window ended with the
// archive, and holding the filesystem gate through a network transfer would
// block file edits for hours.
func (m *Manager) copyOffsite(ctx context.Context, s *Server, b *Backup, archive *os.File, sched *BackupSchedule, t ScheduleTarget, actor string) (backupdest.Object, error) {
	workDone, err := m.beginWork()
	if err != nil {
		return backupdest.Object{}, err
	}
	defer workDone()
	d, secrets, ok := m.offsite.destination(t.Destination)
	if !ok {
		return backupdest.Object{}, fmt.Errorf("the destination was removed")
	}
	info, err := archive.Stat()
	if err != nil {
		return backupdest.Object{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	r, err := m.openRemote(tctx, d, secrets)
	if err != nil {
		m.audit(actor, "backup.offsite.failed", s.ID, truncateText(d.Name+": "+err.Error(), 400))
		return backupdest.Object{}, err
	}
	defer r.Close()
	dir := remoteDir(s.ID, sched.ID)
	obj, err := r.Upload(tctx, dir, b.ID+".tar.gz", archive, info.Size(), info.ModTime(), d.encryption(secrets))
	if err != nil {
		m.audit(actor, "backup.offsite.failed", s.ID, truncateText(d.Name+": "+err.Error(), 400))
		return backupdest.Object{}, err
	}
	enc := ""
	if obj.Encrypted {
		enc = ", encrypted"
	}
	m.audit(actor, "backup.offsite.upload", s.ID, fmt.Sprintf("%s: %s (%s%s, verified)", d.Name, obj.Name, humanSize(obj.Size), enc))
	// Retention runs only now, after the new copy is verified, and Prune
	// itself refuses unless that copy is listed with its verified size.
	deleted, perr := r.Prune(tctx, dir, t.Keep, obj, func(name string) bool { _, ok := remoteBackupOf(s.ID, name); return ok })
	for _, name := range deleted {
		m.audit(actor, "backup.offsite.prune", s.ID, fmt.Sprintf("%s: %s (keeps %d)", d.Name, name, t.Keep))
	}
	if perr != nil {
		// The copy is safe; an old one lingering is not a failed backup.
		m.audit(actor, "backup.offsite.prune_failed", s.ID, truncateText(d.Name+": "+perr.Error(), 400))
		log.Printf("%s: retention on %s incomplete: %v", s.Name, d.Name, perr)
	}
	return obj, nil
}

// ------------------------------------------------------------ notifications

func checkWebhookURL(raw string) error {
	if len(raw) > 2048 {
		return fmt.Errorf("the webhook URL is too long")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("the webhook URL needs a host and cannot carry credentials or a fragment")
	}
	if u.Scheme == "https" || u.Scheme == "http" && os.Getenv("TEPLOY_ARCADE_ALLOW_PRIVATE_WEBHOOKS") == "1" {
		return nil
	}
	return fmt.Errorf("webhooks require HTTPS; a private HTTP endpoint requires operator opt-in TEPLOY_ARCADE_ALLOW_PRIVATE_WEBHOOKS=1")
}

// webhookClient applies the same outbound policy as plugin downloads: public
// addresses only, checked on the IP actually dialled, no redirects, unless the
// operator opts in to private endpoints.
var webhookClient = &http.Client{
	Timeout: 15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			allowPrivate := os.Getenv("TEPLOY_ARCADE_ALLOW_PRIVATE_WEBHOOKS") == "1"
			for _, ip := range ips {
				if !pluginAddressAllowed(ip, allowPrivate) {
					return nil, fmt.Errorf("webhook destination is not public; private endpoints require TEPLOY_ARCADE_ALLOW_PRIVATE_WEBHOOKS=1")
				}
			}
			d := net.Dialer{Timeout: 10 * time.Second}
			var last error
			for _, ip := range ips {
				c, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return c, nil
				}
				last = err
			}
			if last == nil {
				last = fmt.Errorf("webhook host has no addresses")
			}
			return nil, last
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	},
}

func (m *Manager) notifyFailure(snap *BackupSchedule, failures []targetFailure) {
	if snap.NotifyKind == "" {
		return
	}
	m.offsite.mu.Lock()
	target := m.offsite.secrets[scheduleSecretKey(snap.ID)][notifyURLSecret]
	m.offsite.mu.Unlock()
	if target == "" || checkWebhookURL(target) != nil {
		return
	}
	var body []byte
	switch snap.NotifyKind {
	case "discord":
		var sb strings.Builder
		fmt.Fprintf(&sb, "**Teploy Arcade**: backup schedule \"%s\" had %d failure(s)\n", snap.Name, len(failures))
		for _, f := range failures {
			line := fmt.Sprintf("- %s -> %s: %s\n", f.ServerName, f.DestinationName, f.Error)
			if sb.Len()+len(line) > 1900 {
				sb.WriteString("- ...\n")
				break
			}
			sb.WriteString(line)
		}
		// Error text can carry anything a remote said; it must not ping.
		body, _ = json.Marshal(map[string]any{"content": sb.String(), "allowed_mentions": map[string]any{"parse": []string{}}})
	default:
		type item struct {
			Server          string `json:"server"`
			ServerName      string `json:"server_name"`
			Destination     string `json:"destination"`
			DestinationName string `json:"destination_name"`
			Error           string `json:"error"`
		}
		items := make([]item, 0, len(failures))
		for _, f := range failures {
			items = append(items, item{f.Server, f.ServerName, f.Destination, f.DestinationName, f.Error})
		}
		body, _ = json.Marshal(map[string]any{
			"event": "backup.failed", "schedule_id": snap.ID, "schedule": snap.Name,
			"time": time.Now().UTC().Format(time.RFC3339), "failures": items,
		})
	}
	ctx, cancel := context.WithTimeout(m.ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "teploy-arcade/"+agentVersion)
	res, err := webhookClient.Do(req)
	var ue *url.Error
	if errors.As(err, &ue) {
		// *url.Error quotes the URL, which is the credential.
		err = ue.Err
	}
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
		res.Body.Close()
		if res.StatusCode >= 300 {
			err = fmt.Errorf("HTTP %d", res.StatusCode)
		}
	}
	if err != nil {
		// The URL itself is a credential; the audit names only the outcome.
		m.audit("scheduler", "backup.notify_failed", snap.ID, truncateText(snap.NotifyKind+": "+err.Error(), 300))
		return
	}
	m.audit("scheduler", "backup.notify", snap.ID, snap.NotifyKind)
}

// ------------------------------------------------------------ test & OAuth

// TestDestination runs the probe: write, list, read back, delete a small
// file. For SFTP with no pinned key (or a key that no longer matches), the
// key the server presents is returned so the operator can decide to pin it.
func (m *Manager) TestDestination(ctx context.Context, id, actor string) (map[string]any, error) {
	d, secrets, ok := m.offsite.destination(id)
	if !ok {
		return nil, fmt.Errorf("no such destination")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out := map[string]any{"ok": false}
	scan := func() {
		if key, err := backupdest.ScanHostKey(ctx, d.Options["host"], d.Options["port"]); err == nil {
			out["host_key"] = key
		}
	}
	var testErr error
	if d.Kind == backupdest.KindSFTP && strings.TrimSpace(d.Options["known_hosts"]) == "" {
		testErr = backupdest.ErrHostKeyNotPinned
		scan()
	} else if r, err := m.openRemote(ctx, d, secrets); err != nil {
		testErr = err
	} else {
		testErr = r.Probe(ctx)
		r.Close()
		if testErr == nil && d.Encrypt {
			testErr = d.encryption(secrets).Validate()
		}
	}
	if testErr != nil && d.Kind == backupdest.KindSFTP && backupdest.IsHostKeyError(testErr) {
		scan()
		testErr = fmt.Errorf("the server's host key does not match the pinned one - if the server was reinstalled, verify the new key out of band before pinning it: %w", testErr)
	}
	m.offsite.recordTest(id, testErr)
	if testErr != nil {
		out["error"] = testErr.Error()
		m.audit(actor, "backup.destination.test", id, truncateText(d.Name+": failed: "+testErr.Error(), 400))
		return out, nil
	}
	out["ok"] = true
	m.audit(actor, "backup.destination.test", id, d.Name+": ok")
	return out, nil
}

func (m *Manager) BeginDestinationOAuth(id string) (backupdest.OAuthStart, error) {
	d, secrets, ok := m.offsite.destination(id)
	if !ok {
		return backupdest.OAuthStart{}, fmt.Errorf("no such destination")
	}
	start, err := backupdest.BeginOAuth(d.Kind, d.Options, secrets)
	if err != nil {
		return backupdest.OAuthStart{}, err
	}
	m.offsite.mu.Lock()
	m.offsite.oauth[id] = start
	m.offsite.mu.Unlock()
	return start, nil
}

func (m *Manager) FinishDestinationOAuth(ctx context.Context, id, pasted, actor string) error {
	d, secrets, ok := m.offsite.destination(id)
	if !ok {
		return fmt.Errorf("no such destination")
	}
	m.offsite.mu.Lock()
	start := m.offsite.oauth[id]
	m.offsite.mu.Unlock()
	token, extra, err := backupdest.FinishOAuth(ctx, d.Kind, d.Options, secrets, start, pasted)
	if err != nil {
		return err
	}
	o := m.offsite
	o.mu.Lock()
	defer o.mu.Unlock()
	cur := o.destLocked(id)
	if cur == nil {
		return fmt.Errorf("no such destination")
	}
	nd := cloneDest(cur)
	for k, v := range extra {
		nd.Options[k] = v
	}
	nd.Updated = time.Now().Unix()
	next := make([]*BackupDestination, 0, len(o.dests))
	for _, x := range o.dests {
		if x.ID == id {
			next = append(next, nd)
		} else {
			next = append(next, x)
		}
	}
	ns := cloneSecrets(o.secrets)
	if ns[destSecretKey(id)] == nil {
		ns[destSecretKey(id)] = map[string]string{}
	}
	ns[destSecretKey(id)]["token"] = token
	if err := o.commitDestsLocked(next, ns); err != nil {
		return err
	}
	delete(o.oauth, id)
	m.audit(actor, "backup.destination.oauth", id, d.Name+": signed in")
	return nil
}

// ------------------------------------------------------------ remote restore

type RemoteBackup struct {
	Object       string `json:"object"`
	BackupID     string `json:"backup_id"`
	Schedule     string `json:"schedule"`
	ScheduleName string `json:"schedule_name,omitempty"`
	Size         int64  `json:"size"`
	Modified     int64  `json:"modified"`
	Encrypted    bool   `json:"encrypted"`
}

const maxRemoteListing = 2000

// ListRemoteBackups lists this server's copies on a destination, across every
// schedule folder, newest first.
func (m *Manager) ListRemoteBackups(ctx context.Context, s *Server, destID string) ([]RemoteBackup, error) {
	d, secrets, ok := m.offsite.destination(destID)
	if !ok {
		return nil, fmt.Errorf("no such destination")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	r, err := m.openRemote(ctx, d, secrets)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	_, dirs, err := r.List(ctx, s.ID)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, sc := range m.offsite.listSchedules() {
		names[sc.ID] = sc.Name
	}
	out := []RemoteBackup{}
	for _, dir := range dirs {
		sched := path.Base(dir)
		objs, _, err := r.List(ctx, dir)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			id, ok := remoteBackupOf(s.ID, path.Base(o.Name))
			if !ok {
				continue
			}
			out = append(out, RemoteBackup{Object: o.Name, BackupID: id, Schedule: sched, ScheduleName: names[sched],
				Size: o.Size, Modified: o.ModTime, Encrypted: o.Encrypted})
		}
	}
	// Newest first, then capped: the cap must drop the oldest copies, not
	// whatever the last folder listed happened to hold.
	sort.Slice(out, func(i, j int) bool { return out[i].BackupID > out[j].BackupID })
	if len(out) > maxRemoteListing {
		out = out[:maxRemoteListing]
	}
	return out, nil
}

// validRemoteObject accepts only <serverID>/<scheduleID>/<backup name> for
// this server: the restore path never reaches anything else on a destination.
func validRemoteObject(serverID, object string) (string, bool) {
	parts := strings.Split(object, "/")
	if len(parts) != 3 || parts[0] != serverID || parts[1] == "" || len(parts[1]) > 64 {
		return "", false
	}
	for _, r := range parts[1] {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return "", false
		}
	}
	return remoteBackupOf(serverID, parts[2])
}

// RestoreFromDestination downloads (and decrypts) one off-site copy into a
// private temporary file and hands it to the same restore transaction a
// local backup uses. Nothing is published under the server's backups: a
// downloaded archive carries an old timestamp, and local retention would be
// entitled to prune it between download and restore.
func (m *Manager) RestoreFromDestination(s *Server, destID, object, identity, passphrase, actor string) error {
	workDone, err := m.beginWork()
	if err != nil {
		return err
	}
	defer workDone()
	if _, ok := validRemoteObject(s.ID, object); !ok {
		return fmt.Errorf("that is not a backup of this server")
	}
	if err := m.requireRegistered(s); err != nil {
		return err
	}
	// Checked again under the gate by the restore itself; checked here so a
	// running server does not cost a multi-gigabyte download first.
	if st := s.State(); st != StatusStopped && st != StatusFailed {
		return fmt.Errorf("stop the server before restoring a backup")
	}
	d, secrets, ok := m.offsite.destination(destID)
	if !ok {
		return fmt.Errorf("no such destination")
	}
	var ids []backupdest.Identity
	if strings.HasSuffix(object, backupdest.EncryptedSuffix) {
		pass := passphrase
		if pass == "" && identity == "" {
			pass = secrets[passphraseSecret]
		}
		ids, err = backupdest.ParseIdentities(identity, pass)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(m.ctx, transferTimeout)
	defer cancel()
	r, err := m.openRemote(ctx, d, secrets)
	if err != nil {
		return err
	}
	defer r.Close()

	dir := m.backupDir(s.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmpPath, err := m.downloadArchive(ctx, r, object, dir, ids)
	if tmpPath != "" {
		defer os.Remove(tmpPath)
	}
	if err != nil {
		m.audit(actor, "backup.offsite.restore_failed", s.ID, truncateText(d.Name+": "+err.Error(), 400))
		return err
	}
	return m.restoreArchive(s, actor, "off-site "+d.Name+": "+object, func() (string, error) { return tmpPath, nil })
}

// downloadArchive streams one off-site copy into a private temporary file in
// dir. It deliberately holds NO capacity lease: the lease is per filesystem,
// and a backup of any other server on this disk takes that server's fsMu
// before waiting for it, so a download held under it for hours at network
// speed hung the other server's start, stop and file edits behind it.
// Instead the download is admitted against free space up front and then
// yields: it stops as soon as the disk can no longer hold the rest of it
// plus the reserve, so concurrent local work (which holds the lease) wins.
// The restore that follows takes fsMu and then its own lease, as always.
func (m *Manager) downloadArchive(ctx context.Context, r *backupdest.Remote, object, dir string, ids []backupdest.Identity) (string, error) {
	objs, _, err := r.List(ctx, path.Dir(object))
	if err != nil {
		return "", err
	}
	var size int64 = -1
	for _, o := range objs {
		if o.Name == object {
			size = o.Size
		}
	}
	if size < 0 {
		return "", fmt.Errorf("no such backup on the destination")
	}
	if free, err := diskFree(dir); err == nil && free < size+importFreeMargin {
		return "", fmt.Errorf("downloading this backup needs about %s free and only %s is left on the panel's disk",
			humanSize(size+importFreeMargin), humanSize(free))
	}
	f, err := os.CreateTemp(dir, ".arcade-tmp-remote-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	w := &reserveWriter{w: f, dir: dir, remaining: size}
	if _, err := r.Download(ctx, object, w, ids); err != nil {
		f.Close()
		return name, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return name, err
	}
	return name, f.Close()
}

// reserveWriter re-checks free space every reserveCheckEvery bytes and
// fails the write once the disk cannot hold the rest of the download plus
// the reserve margin - the streaming equivalent of the per-entry checks
// extraction makes.
type reserveWriter struct {
	w         io.Writer
	dir       string
	remaining int64
	since     int64
}

const reserveCheckEvery = 32 << 20

func (rw *reserveWriter) Write(p []byte) (int, error) {
	if rw.since >= reserveCheckEvery {
		rw.since = 0
		if free, err := diskFree(rw.dir); err == nil && free < max(rw.remaining, 0)+importFreeMargin {
			return 0, fmt.Errorf("the panel's disk is filling up (%s free); the download stopped to keep the reserve for running servers", humanSize(free))
		}
	}
	n, err := rw.w.Write(p)
	rw.since += int64(n)
	rw.remaining -= int64(n)
	return n, err
}
