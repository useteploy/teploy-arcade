package arcade

import (
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/useteploy/teploy-arcade/internal/backupdest"
)

// Off-site backups: destinations (where copies go) and backup schedules (when,
// of which servers, to which destinations, keeping how many).
//
// State lives in three files beside servers.json, all 0600 in the 0700 data
// directory and none of them read by v0.31.0, so a panel rolled back simply
// ignores them:
//
//	backup-destinations.json  non-secret destination settings
//	backup-secrets.json       passwords, keys, OAuth tokens, webhook URLs
//	backup-schedules.json     schedules, their claims and per-target status
//
// Secrets are split out so the settings file can be shown, and so nothing
// that renders destinations can leak a credential by forgetting a field. They
// are write-only through the API. The codebase has no panel-held encryption
// key for state at rest (users.json and mcp-tokens.json rely on file and
// directory permissions too), so neither do these: a key on the same disk as
// the ciphertext would add ceremony, not protection.
//
// Lock order: offsite.mu may be held while the manager's registry lock is
// taken for reading (existence checks in validation), never the reverse, and
// nothing that takes a server's fsMu, editMu or the scheduler lock is ever
// called while holding it.

type BackupDestination struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Kind    string            `json:"kind"`
	Path    string            `json:"path"`
	Options map[string]string `json:"options,omitempty"`
	// Encryption: public recipients are not secret; a passphrase is.
	Encrypt     bool     `json:"encrypt"`
	Recipients  []string `json:"recipients,omitempty"`
	Created     int64    `json:"created"`
	Updated     int64    `json:"updated"`
	LastTest    int64    `json:"last_test,omitempty"`
	LastTestErr string   `json:"last_test_err,omitempty"`
}

type ScheduleTarget struct {
	Destination string `json:"destination"`
	// Keep is how many copies of each server this schedule keeps on the
	// destination; 0 keeps every copy.
	Keep int `json:"keep"`
}

// TargetStatus is the latest outcome for one server on one destination. An
// empty Destination is the local archive step every run starts with.
type TargetStatus struct {
	Server      string `json:"server"`
	Destination string `json:"destination"`
	LastSuccess int64  `json:"last_success,omitempty"`
	LastFailure int64  `json:"last_failure,omitempty"`
	LastError   string `json:"last_error,omitempty"`
	LastSize    int64  `json:"last_size,omitempty"`
	LastObject  string `json:"last_object,omitempty"`
}

type ScheduleRun struct {
	Started    int64  `json:"started"`
	Finished   int64  `json:"finished,omitempty"`
	Actor      string `json:"actor"`
	Occurrence string `json:"occurrence,omitempty"`
	State      string `json:"state"`
	Failures   int    `json:"failures"`
	Error      string `json:"error,omitempty"`
}

type BackupSchedule struct {
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Enabled    bool             `json:"enabled"`
	Servers    []string         `json:"servers"`
	Targets    []ScheduleTarget `json:"targets"`
	Recurrence Recurrence       `json:"recurrence"`
	Note       string           `json:"note,omitempty"`
	// NotifyKind is "", "webhook" or "discord"; the URL is a secret.
	NotifyKind string `json:"notify_kind,omitempty"`
	Created    int64  `json:"created"`

	// Claimed is the civil date of the last occurrence a run was started
	// for; Pending is one owed but waiting for a free run slot. Both are
	// written before any side effect, so a restart neither replays nor
	// skips an occurrence.
	Claimed  string         `json:"claimed,omitempty"`
	Pending  string         `json:"pending,omitempty"`
	RunState string         `json:"run_state,omitempty"`
	LastRun  int64          `json:"last_run,omitempty"`
	LastErr  string         `json:"last_err,omitempty"`
	Runs     int            `json:"runs"`
	Status   []TargetStatus `json:"status,omitempty"`
	History  []ScheduleRun  `json:"history,omitempty"`
}

const (
	maxDestinations      = 64
	maxSchedules         = 128
	maxScheduleTargets   = 16
	maxScheduleServers   = 256
	scheduleHistoryKept  = 20
	passphraseSecret     = "age_passphrase"
	notifyURLSecret      = "notify_url"
	offsiteStateDirName  = "backup-dest"
	destinationsFileName = "backup-destinations.json"
	secretsFileName      = "backup-secrets.json"
	schedulesFileName    = "backup-schedules.json"
)

type offsiteStore struct {
	mu        sync.Mutex
	dir       string
	dests     []*BackupDestination
	secrets   map[string]map[string]string // "dest:<id>" / "schedule:<id>" -> key -> value
	schedules []*BackupSchedule
	oauth     map[string]backupdest.OAuthStart
	running   map[string]bool
}

func destSecretKey(id string) string     { return "dest:" + id }
func scheduleSecretKey(id string) string { return "schedule:" + id }

func newOffsiteStore(dataDir string) *offsiteStore {
	o := &offsiteStore{dir: dataDir, secrets: map[string]map[string]string{},
		oauth: map[string]backupdest.OAuthStart{}, running: map[string]bool{}}
	load := func(name string, into any) {
		path := filepath.Join(dataDir, name)
		b, err := os.ReadFile(path)
		if err != nil {
			if !os.IsNotExist(err) {
				log.Printf("off-site backups: cannot read %s: %v", name, err)
			}
			return
		}
		if err := json.Unmarshal(b, into); err != nil {
			quarantine(path, err)
		}
	}
	load(destinationsFileName, &o.dests)
	load(secretsFileName, &o.secrets)
	load(schedulesFileName, &o.schedules)
	if o.secrets == nil {
		o.secrets = map[string]map[string]string{}
	}

	keptDests := o.dests[:0]
	seen := map[string]bool{}
	for _, d := range o.dests {
		if d == nil || d.ID == "" || seen[d.ID] {
			log.Printf("off-site backups: dropped an invalid destination record")
			continue
		}
		if _, ok := backupdest.Spec(d.Kind); !ok {
			log.Printf("off-site backups: dropped destination %q of unknown type %q", d.Name, d.Kind)
			continue
		}
		seen[d.ID] = true
		keptDests = append(keptDests, d)
	}
	o.dests = keptDests

	keptSched := o.schedules[:0]
	seen = map[string]bool{}
	for _, sc := range o.schedules {
		if sc == nil || sc.ID == "" || seen[sc.ID] {
			log.Printf("off-site backups: dropped an invalid schedule record")
			continue
		}
		if err := sc.Recurrence.Validate(); err != nil {
			log.Printf("off-site backups: dropped schedule %q: %v", sc.Name, err)
			continue
		}
		seen[sc.ID] = true
		if sc.RunState == "running" {
			// Same rule as tasks: an interrupted run is reported and never
			// replayed. Its occurrence stays claimed.
			sc.RunState = "interrupted"
			sc.LastErr = "panel stopped during this run; some copies may be missing - check the status below or run it again"
			if n := len(sc.History); n > 0 && sc.History[n-1].Finished == 0 {
				sc.History[n-1].State = "interrupted"
			}
		}
		keptSched = append(keptSched, sc)
	}
	o.schedules = keptSched
	return o
}

func (o *offsiteStore) path(name string) string { return filepath.Join(o.dir, name) }
func (o *offsiteStore) stateDir() string        { return filepath.Join(o.dir, offsiteStateDirName) }

func writeJSONPrivate(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b, 0o600)
}

func cloneSecrets(in map[string]map[string]string) map[string]map[string]string {
	out := make(map[string]map[string]string, len(in))
	for k, v := range in {
		out[k] = maps.Clone(v)
	}
	return out
}

func (o *offsiteStore) destLocked(id string) *BackupDestination {
	for _, d := range o.dests {
		if d.ID == id {
			return d
		}
	}
	return nil
}

func (o *offsiteStore) scheduleLocked(id string) *BackupSchedule {
	for _, s := range o.schedules {
		if s.ID == id {
			return s
		}
	}
	return nil
}

func cloneDest(d *BackupDestination) *BackupDestination {
	cp := *d
	cp.Options = maps.Clone(d.Options)
	cp.Recipients = slices.Clone(d.Recipients)
	return &cp
}

func cloneSchedule(s *BackupSchedule) *BackupSchedule {
	cp := *s
	cp.Servers = slices.Clone(s.Servers)
	cp.Targets = slices.Clone(s.Targets)
	cp.Recurrence.Weekdays = slices.Clone(s.Recurrence.Weekdays)
	cp.Status = slices.Clone(s.Status)
	cp.History = slices.Clone(s.History)
	return &cp
}

// destination returns a copy of one destination and its secrets.
func (o *offsiteStore) destination(id string) (*BackupDestination, map[string]string, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	d := o.destLocked(id)
	if d == nil {
		return nil, nil, false
	}
	return cloneDest(d), maps.Clone(o.secrets[destSecretKey(id)]), true
}

func (o *offsiteStore) schedule(id string) (*BackupSchedule, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.scheduleLocked(id)
	if s == nil {
		return nil, false
	}
	return cloneSchedule(s), true
}

func (o *offsiteStore) listDestinations() []*BackupDestination {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]*BackupDestination, 0, len(o.dests))
	for _, d := range o.dests {
		out = append(out, cloneDest(d))
	}
	return out
}

func (o *offsiteStore) listSchedules() []*BackupSchedule {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]*BackupSchedule, 0, len(o.schedules))
	for _, s := range o.schedules {
		out = append(out, cloneSchedule(s))
	}
	return out
}

// commitDestsLocked persists a prospective destination list and secret map,
// then publishes both. Secrets are written first: an orphaned secret is inert,
// a destination whose credentials were never written is not. If the second
// write fails, the first is put back.
func (o *offsiteStore) commitDestsLocked(next []*BackupDestination, secrets map[string]map[string]string) error {
	prevSecrets := o.secrets
	if err := writeJSONPrivate(o.path(secretsFileName), secrets); err != nil {
		return err
	}
	if err := writeJSONPrivate(o.path(destinationsFileName), next); err != nil {
		if rerr := writeJSONPrivate(o.path(secretsFileName), prevSecrets); rerr != nil {
			log.Printf("off-site backups: could not roll back %s: %v", secretsFileName, rerr)
		}
		return err
	}
	o.dests, o.secrets = next, secrets
	return nil
}

func (o *offsiteStore) commitSchedulesLocked(next []*BackupSchedule) error {
	if err := writeJSONPrivate(o.path(schedulesFileName), next); err != nil {
		return err
	}
	o.schedules = next
	return nil
}

func (o *offsiteStore) commitSecretsLocked(secrets map[string]map[string]string) error {
	if err := writeJSONPrivate(o.path(secretsFileName), secrets); err != nil {
		return err
	}
	o.secrets = secrets
	return nil
}

// ------------------------------------------------------------ destinations

// DestinationInput is a create or update. Secrets are write-only: a key that
// is absent (or empty) leaves the stored value alone; ClearSecrets removes
// named ones.
type DestinationInput struct {
	Name         *string           `json:"name"`
	Kind         string            `json:"kind"`
	Path         *string           `json:"path"`
	Options      map[string]string `json:"options"`
	Secrets      map[string]string `json:"secrets"`
	ClearSecrets []string          `json:"clear_secrets"`
	Encrypt      *bool             `json:"encrypt"`
	Recipients   []string          `json:"recipients"`
	Passphrase   string            `json:"passphrase"`
}

func destinationSecretKeys(kind string) []string {
	spec, _ := backupdest.Spec(kind)
	return append(spec.SecretKeys(), passphraseSecret)
}

func (d *BackupDestination) encryption(secrets map[string]string) backupdest.Encryption {
	if !d.Encrypt {
		return backupdest.Encryption{}
	}
	return backupdest.Encryption{Recipients: slices.Clone(d.Recipients), Passphrase: secrets[passphraseSecret]}
}

func (d *BackupDestination) settings(secrets map[string]string, stateDir string, onUpdate func(k, v string)) backupdest.Settings {
	rs := map[string]string{}
	for k, v := range secrets {
		if k != passphraseSecret {
			rs[k] = v
		}
	}
	return backupdest.Settings{Name: d.ID, Kind: d.Kind, Path: d.Path, Options: maps.Clone(d.Options),
		Secrets: rs, StateDir: stateDir, OnSecretUpdate: onUpdate}
}

// validateDestination checks a candidate as a whole; secrets are the merged
// set the destination would hold after the write.
func (m *Manager) validateDestination(d *BackupDestination, secrets map[string]string) error {
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" || len(d.Name) > 80 || strings.ContainsAny(d.Name, "\r\n\x00") {
		return fmt.Errorf("a destination needs a name of at most 80 characters")
	}
	if err := backupdest.Validate(d.settings(secrets, "", nil)); err != nil {
		return err
	}
	if d.Kind == backupdest.KindLocal {
		// Backups next to the data they protect are not off-site; inside a
		// server's tree the game itself could read or replace them.
		// Compared both as written and with symlinks resolved (the folder
		// need not exist yet, so its deepest existing ancestor is resolved).
		data, _ := filepath.Abs(m.dataDir)
		for _, dp := range []string{data, resolveExisting(data)} {
			for _, tp := range []string{d.Path, resolveExisting(d.Path)} {
				if relativeWithin(dp, tp) || relativeWithin(tp, dp) {
					return fmt.Errorf("a local destination must be outside the panel's data directory (%s)", m.dataDir)
				}
			}
		}
	}
	if d.Encrypt {
		if err := d.encryption(secrets).Validate(); err != nil {
			return err
		}
		if len(d.Recipients) == 0 && secrets[passphraseSecret] == "" {
			return fmt.Errorf("encryption needs at least one recipient or a passphrase")
		}
	}
	return nil
}

// resolveExisting resolves symlinks in the longest existing prefix of p and
// appends the rest unchanged.
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	var rest []string
	for cur := p; ; cur = filepath.Dir(cur) {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{real}, rest...)...)
		}
		if filepath.Dir(cur) == cur {
			return p
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
	}
}

func (m *Manager) CreateDestination(in DestinationInput, actor string) (*BackupDestination, error) {
	if in.Name == nil || in.Path == nil {
		return nil, fmt.Errorf("name and path are required")
	}
	id, err := randomHex(8)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	d := &BackupDestination{ID: "d" + id, Name: *in.Name, Kind: in.Kind, Path: *in.Path,
		Options: maps.Clone(in.Options), Recipients: cleanLines(in.Recipients), Created: now, Updated: now}
	if in.Encrypt != nil {
		d.Encrypt = *in.Encrypt
	}
	if d.Options == nil {
		d.Options = map[string]string{}
	}
	secrets := map[string]string{}
	for k, v := range in.Secrets {
		if v != "" {
			secrets[k] = v
		}
	}
	if in.Passphrase != "" {
		secrets[passphraseSecret] = in.Passphrase
	}
	if err := checkSecretKeys(d.Kind, in.Secrets, in.ClearSecrets); err != nil {
		return nil, err
	}
	if err := m.validateDestination(d, secrets); err != nil {
		return nil, err
	}
	o := m.offsite
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.dests) >= maxDestinations {
		return nil, fmt.Errorf("at most %d destinations", maxDestinations)
	}
	for _, x := range o.dests {
		if strings.EqualFold(x.Name, d.Name) {
			return nil, fmt.Errorf("a destination named %q already exists", d.Name)
		}
	}
	next := append(slices.Clone(o.dests), d)
	nextSecrets := cloneSecrets(o.secrets)
	nextSecrets[destSecretKey(d.ID)] = secrets
	if err := o.commitDestsLocked(next, nextSecrets); err != nil {
		return nil, err
	}
	m.audit(actor, "backup.destination.create", d.ID, fmt.Sprintf("%s (%s)", d.Name, d.Kind))
	return cloneDest(d), nil
}

func checkSecretKeys(kind string, set map[string]string, clear []string) error {
	allowed := destinationSecretKeys(kind)
	for k := range set {
		if !slices.Contains(allowed, k) || k == passphraseSecret {
			return fmt.Errorf("%q is not a secret of this destination type", k)
		}
	}
	for _, k := range clear {
		if !slices.Contains(allowed, k) {
			return fmt.Errorf("%q is not a secret of this destination type", k)
		}
	}
	return nil
}

func cleanLines(in []string) []string {
	var out []string
	for _, l := range in {
		for _, part := range strings.Split(l, "\n") {
			part = strings.TrimSpace(part)
			if part != "" && !strings.HasPrefix(part, "#") {
				out = append(out, part)
			}
		}
	}
	return out
}

func (m *Manager) UpdateDestination(id string, in DestinationInput, actor string) (*BackupDestination, error) {
	o := m.offsite
	o.mu.Lock()
	defer o.mu.Unlock()
	cur := o.destLocked(id)
	if cur == nil {
		return nil, fmt.Errorf("no such destination")
	}
	if in.Kind != "" && in.Kind != cur.Kind {
		return nil, fmt.Errorf("a destination's type cannot change; create a new one")
	}
	if err := checkSecretKeys(cur.Kind, in.Secrets, in.ClearSecrets); err != nil {
		return nil, err
	}
	d := cloneDest(cur)
	if in.Name != nil {
		d.Name = *in.Name
	}
	if in.Path != nil {
		d.Path = *in.Path
	}
	if in.Options != nil {
		// Managed options (a OneDrive drive id found at sign-in) survive an
		// edit that does not mention them.
		spec, _ := backupdest.Spec(d.Kind)
		next := maps.Clone(in.Options)
		for _, f := range spec.Fields {
			if f.Managed && !f.Secret {
				if _, given := next[f.Key]; !given && d.Options[f.Key] != "" {
					next[f.Key] = d.Options[f.Key]
				}
			}
		}
		d.Options = next
	}
	if in.Encrypt != nil {
		d.Encrypt = *in.Encrypt
	}
	if in.Recipients != nil {
		d.Recipients = cleanLines(in.Recipients)
	}
	secrets := maps.Clone(o.secrets[destSecretKey(id)])
	if secrets == nil {
		secrets = map[string]string{}
	}
	for _, k := range in.ClearSecrets {
		delete(secrets, k)
	}
	for k, v := range in.Secrets {
		if v != "" {
			secrets[k] = v
		}
	}
	if in.Passphrase != "" {
		secrets[passphraseSecret] = in.Passphrase
	}
	if err := m.validateDestination(d, secrets); err != nil {
		return nil, err
	}
	for _, x := range o.dests {
		if x.ID != id && strings.EqualFold(x.Name, d.Name) {
			return nil, fmt.Errorf("a destination named %q already exists", d.Name)
		}
	}
	d.Updated = time.Now().Unix()
	next := make([]*BackupDestination, 0, len(o.dests))
	for _, x := range o.dests {
		if x.ID == id {
			next = append(next, d)
		} else {
			next = append(next, x)
		}
	}
	nextSecrets := cloneSecrets(o.secrets)
	nextSecrets[destSecretKey(id)] = secrets
	if err := o.commitDestsLocked(next, nextSecrets); err != nil {
		return nil, err
	}
	m.audit(actor, "backup.destination.update", d.ID, d.Name)
	return cloneDest(d), nil
}

// DeleteDestination removes a destination's settings and credentials. Copies
// already on it are not touched. A destination a schedule still targets is
// refused: silently dropping it would turn that schedule into a local-only
// one without anyone deciding so.
func (m *Manager) DeleteDestination(id, actor string) error {
	o := m.offsite
	o.mu.Lock()
	defer o.mu.Unlock()
	d := o.destLocked(id)
	if d == nil {
		return fmt.Errorf("no such destination")
	}
	for _, s := range o.schedules {
		for _, t := range s.Targets {
			if t.Destination == id {
				return fmt.Errorf("schedule %q still copies to this destination; remove it from the schedule first", s.Name)
			}
		}
	}
	next := make([]*BackupDestination, 0, len(o.dests))
	for _, x := range o.dests {
		if x.ID != id {
			next = append(next, x)
		}
	}
	nextSecrets := cloneSecrets(o.secrets)
	delete(nextSecrets, destSecretKey(id))
	// Destinations first, then secrets: the order commitDestsLocked uses would
	// briefly leave a destination with no credentials on a crash.
	if err := writeJSONPrivate(o.path(destinationsFileName), next); err != nil {
		return err
	}
	o.dests = next
	if err := o.commitSecretsLocked(nextSecrets); err != nil {
		log.Printf("off-site backups: destination %s removed, but its secrets could not be: %v", id, err)
	}
	delete(o.oauth, id)
	_ = os.Remove(filepath.Join(o.stateDir(), "sftp-"+id+".known_hosts"))
	m.audit(actor, "backup.destination.delete", id, d.Name)
	return nil
}

// setDestSecret persists one secret changed by the remote itself (an OAuth
// refresh mid-transfer).
func (o *offsiteStore) setDestSecret(id, key, value string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.destLocked(id) == nil {
		return
	}
	next := cloneSecrets(o.secrets)
	if next[destSecretKey(id)] == nil {
		next[destSecretKey(id)] = map[string]string{}
	}
	if next[destSecretKey(id)][key] == value {
		return
	}
	next[destSecretKey(id)][key] = value
	if err := o.commitSecretsLocked(next); err != nil {
		// Keep the refreshed token in memory for the rest of this process;
		// the stored refresh token usually still works on the next start.
		o.secrets = next
		log.Printf("off-site backups: a refreshed credential for %s could not be saved: %v", id, err)
	}
}

func (o *offsiteStore) recordTest(id string, testErr error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	d := o.destLocked(id)
	if d == nil {
		return
	}
	next := make([]*BackupDestination, 0, len(o.dests))
	for _, x := range o.dests {
		if x.ID == id {
			cp := cloneDest(x)
			cp.LastTest = time.Now().Unix()
			cp.LastTestErr = ""
			if testErr != nil {
				cp.LastTestErr = truncateText(testErr.Error(), 500)
			}
			next = append(next, cp)
		} else {
			next = append(next, x)
		}
	}
	if err := writeJSONPrivate(o.path(destinationsFileName), next); err == nil {
		o.dests = next
	}
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// destinationView is the only shape a destination leaves the panel in: no
// secret values, only which ones are set.
func destinationView(d *BackupDestination, secrets map[string]string) map[string]any {
	var set []string
	for k, v := range secrets {
		if v != "" && k != passphraseSecret {
			set = append(set, k)
		}
	}
	sort.Strings(set)
	spec, _ := backupdest.Spec(d.Kind)
	return map[string]any{
		"id": d.ID, "name": d.Name, "kind": d.Kind, "kind_label": spec.Label, "path": d.Path,
		"options": d.Options, "encrypt": d.Encrypt, "recipients": d.Recipients,
		"passphrase_set": secrets[passphraseSecret] != "", "secrets_set": set,
		"oauth":           spec.OAuth,
		"oauth_connected": secrets["token"] != "",
		"created":         d.Created, "updated": d.Updated, "last_test": d.LastTest, "last_test_err": d.LastTestErr,
	}
}

// ------------------------------------------------------------ schedules

type ScheduleInput struct {
	Name       *string          `json:"name"`
	Enabled    *bool            `json:"enabled"`
	Servers    []string         `json:"servers"`
	Targets    []ScheduleTarget `json:"targets"`
	Recurrence *Recurrence      `json:"recurrence"`
	Note       *string          `json:"note"`
	NotifyKind *string          `json:"notify_kind"`
	NotifyURL  string           `json:"notify_url"`
	ClearURL   bool             `json:"clear_notify_url"`
}

func (m *Manager) validateScheduleLocked(s *BackupSchedule, notifyURL string) error {
	s.Name = strings.TrimSpace(s.Name)
	if s.Name == "" || len(s.Name) > 80 || strings.ContainsAny(s.Name, "\r\n\x00") {
		return fmt.Errorf("a schedule needs a name of at most 80 characters")
	}
	if len(s.Note) > 200 || strings.ContainsAny(s.Note, "\r\n\x00") {
		return fmt.Errorf("the note must be one line of at most 200 characters")
	}
	if len(s.Servers) == 0 || len(s.Servers) > maxScheduleServers {
		return fmt.Errorf("a schedule covers between 1 and %d servers", maxScheduleServers)
	}
	seen := map[string]bool{}
	for _, id := range s.Servers {
		if seen[id] {
			return fmt.Errorf("server %s is listed twice", id)
		}
		seen[id] = true
		if m.Get(id) == nil {
			return fmt.Errorf("no such server %q", id)
		}
	}
	if len(s.Targets) > maxScheduleTargets {
		return fmt.Errorf("at most %d destinations per schedule", maxScheduleTargets)
	}
	seen = map[string]bool{}
	for _, t := range s.Targets {
		if seen[t.Destination] {
			return fmt.Errorf("a destination is listed twice")
		}
		seen[t.Destination] = true
		if m.offsite.destLocked(t.Destination) == nil {
			return fmt.Errorf("no such destination %q", t.Destination)
		}
		if t.Keep < 0 || t.Keep > 1000 {
			return fmt.Errorf("keep must be between 0 (keep every copy) and 1000")
		}
	}
	if err := s.Recurrence.Validate(); err != nil {
		return err
	}
	switch s.NotifyKind {
	case "":
	case "webhook", "discord":
		if notifyURL == "" {
			return fmt.Errorf("a failure notification needs a webhook URL")
		}
		if err := checkWebhookURL(notifyURL); err != nil {
			return err
		}
	default:
		return fmt.Errorf("notification must be webhook or discord")
	}
	return nil
}

func (m *Manager) CreateSchedule(in ScheduleInput, actor string) (*BackupSchedule, error) {
	if in.Name == nil || in.Recurrence == nil {
		return nil, fmt.Errorf("name and recurrence are required")
	}
	id, err := randomHex(8)
	if err != nil {
		return nil, err
	}
	s := &BackupSchedule{ID: "b" + id, Name: *in.Name, Enabled: true, Servers: slices.Clone(in.Servers),
		Targets: slices.Clone(in.Targets), Recurrence: *in.Recurrence, Created: time.Now().Unix()}
	s.Recurrence.Weekdays = slices.Clone(in.Recurrence.Weekdays)
	if in.Enabled != nil {
		s.Enabled = *in.Enabled
	}
	if in.Note != nil {
		s.Note = strings.TrimSpace(*in.Note)
	}
	if in.NotifyKind != nil {
		s.NotifyKind = *in.NotifyKind
	}
	if s.Targets == nil {
		s.Targets = []ScheduleTarget{}
	}
	o := m.offsite
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.schedules) >= maxSchedules {
		return nil, fmt.Errorf("at most %d schedules", maxSchedules)
	}
	if err := m.validateScheduleLocked(s, in.NotifyURL); err != nil {
		return nil, err
	}
	// A new schedule owes nothing for the past: an 03:00 daily created at
	// 10:00 first runs tomorrow, not the moment it is saved.
	s.Claimed, _, _ = s.Recurrence.Latest(time.Now())
	if in.NotifyURL != "" {
		next := cloneSecrets(o.secrets)
		next[scheduleSecretKey(s.ID)] = map[string]string{notifyURLSecret: in.NotifyURL}
		if err := o.commitSecretsLocked(next); err != nil {
			return nil, err
		}
	}
	if err := o.commitSchedulesLocked(append(slices.Clone(o.schedules), s)); err != nil {
		return nil, err
	}
	m.audit(actor, "backup.schedule.create", s.ID, fmt.Sprintf("%s: %s, %d server(s), %d destination(s)",
		s.Name, s.Recurrence.Describe(), len(s.Servers), len(s.Targets)))
	return cloneSchedule(s), nil
}

func (m *Manager) UpdateSchedule(id string, in ScheduleInput, actor string) (*BackupSchedule, error) {
	o := m.offsite
	o.mu.Lock()
	defer o.mu.Unlock()
	cur := o.scheduleLocked(id)
	if cur == nil {
		return nil, fmt.Errorf("no such schedule")
	}
	s := cloneSchedule(cur)
	rebase := false
	if in.Name != nil {
		s.Name = *in.Name
	}
	if in.Enabled != nil {
		// Re-enabling owes nothing for the time it was off.
		rebase = rebase || (*in.Enabled && !s.Enabled)
		s.Enabled = *in.Enabled
		if !s.Enabled && s.Pending != "" {
			s.Pending = ""
			s.RunState = "cancelled"
			s.LastErr = "pending run cancelled because the schedule was disabled"
		}
	}
	if in.Servers != nil {
		s.Servers = slices.Clone(in.Servers)
	}
	if in.Targets != nil {
		s.Targets = slices.Clone(in.Targets)
	}
	if in.Recurrence != nil {
		r := *in.Recurrence
		r.Weekdays = slices.Clone(in.Recurrence.Weekdays)
		// The dialog sends the rule with every save; only a rule that
		// actually changed rebases the calendar. Renaming a schedule must
		// not drop an occurrence waiting for a run slot.
		if err := r.Validate(); err != nil {
			return nil, err
		}
		rebase = rebase || !sameRecurrence(r, s.Recurrence)
		s.Recurrence = r
	}
	if in.Note != nil {
		s.Note = strings.TrimSpace(*in.Note)
	}
	if in.NotifyKind != nil {
		s.NotifyKind = *in.NotifyKind
	}
	notify := o.secrets[scheduleSecretKey(id)][notifyURLSecret]
	if in.ClearURL {
		notify = ""
	}
	if in.NotifyURL != "" {
		notify = in.NotifyURL
	}
	if s.NotifyKind == "" {
		notify = ""
	}
	if err := m.validateScheduleLocked(s, notify); err != nil {
		return nil, err
	}
	if rebase {
		s.Claimed, _, _ = s.Recurrence.Latest(time.Now())
		s.Pending = ""
	}
	if notify != o.secrets[scheduleSecretKey(id)][notifyURLSecret] {
		next := cloneSecrets(o.secrets)
		if notify == "" {
			delete(next, scheduleSecretKey(id))
		} else {
			next[scheduleSecretKey(id)] = map[string]string{notifyURLSecret: notify}
		}
		if err := o.commitSecretsLocked(next); err != nil {
			return nil, err
		}
	}
	next := make([]*BackupSchedule, 0, len(o.schedules))
	for _, x := range o.schedules {
		if x.ID == id {
			next = append(next, s)
		} else {
			next = append(next, x)
		}
	}
	if err := o.commitSchedulesLocked(next); err != nil {
		return nil, err
	}
	m.audit(actor, "backup.schedule.update", s.ID, fmt.Sprintf("%s: %s", s.Name, s.Recurrence.Describe()))
	return cloneSchedule(s), nil
}

// sameRecurrence compares two validated (normalised) rules.
func sameRecurrence(a, b Recurrence) bool {
	return a.Every == b.Every && a.Time == b.Time && a.MonthDay == b.MonthDay &&
		strings.TrimSpace(a.TZ) == strings.TrimSpace(b.TZ) && slices.Equal(a.Weekdays, b.Weekdays)
}

func (m *Manager) DeleteSchedule(id, actor string) error {
	o := m.offsite
	o.mu.Lock()
	defer o.mu.Unlock()
	cur := o.scheduleLocked(id)
	if cur == nil {
		return fmt.Errorf("no such schedule")
	}
	if o.running[id] {
		return fmt.Errorf("this schedule is running; wait for it to finish")
	}
	next := make([]*BackupSchedule, 0, len(o.schedules))
	for _, x := range o.schedules {
		if x.ID != id {
			next = append(next, x)
		}
	}
	if err := o.commitSchedulesLocked(next); err != nil {
		return err
	}
	if _, ok := o.secrets[scheduleSecretKey(id)]; ok {
		ns := cloneSecrets(o.secrets)
		delete(ns, scheduleSecretKey(id))
		if err := o.commitSecretsLocked(ns); err != nil {
			log.Printf("off-site backups: schedule %s removed, but its webhook could not be: %v", id, err)
		}
	}
	m.audit(actor, "backup.schedule.delete", id, cur.Name)
	return nil
}

// dropServer removes a deleted server from every schedule, for the reason
// Scheduler.DropServer exists: server IDs can be reused, and a schedule must
// not start backing up a different server that inherits a dead one's ID.
// Copies already uploaded stay where they are.
func (o *offsiteStore) dropServer(serverID string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	changed := 0
	next := make([]*BackupSchedule, 0, len(o.schedules))
	for _, s := range o.schedules {
		if !slices.Contains(s.Servers, serverID) {
			next = append(next, s)
			continue
		}
		cp := cloneSchedule(s)
		cp.Servers = slices.DeleteFunc(cp.Servers, func(id string) bool { return id == serverID })
		cp.Status = slices.DeleteFunc(cp.Status, func(t TargetStatus) bool { return t.Server == serverID })
		if len(cp.Servers) == 0 {
			cp.Enabled = false
			cp.LastErr = "disabled: every server it covered was deleted"
		}
		next = append(next, cp)
		changed++
	}
	if changed == 0 {
		return 0
	}
	if err := o.commitSchedulesLocked(next); err != nil {
		log.Printf("off-site backups: removed server %s from %d schedule(s) but could not save: %v", serverID, changed, err)
		o.schedules = next
	}
	return changed
}

// scheduleView adds what the UI shows: the next run, whether one is owed,
// and whether a webhook is configured (never its URL).
func (o *offsiteStore) scheduleView(s *BackupSchedule, now time.Time) map[string]any {
	var next int64
	due := false
	if s.Enabled {
		if _, ok := s.Recurrence.Due(now, s.Claimed); ok || s.Pending != "" {
			due = true
		}
		if _, at, ok := s.Recurrence.Next(now, s.Claimed); ok {
			next = at.Unix()
		}
	}
	o.mu.Lock()
	notifySet := o.secrets[scheduleSecretKey(s.ID)][notifyURLSecret] != ""
	running := o.running[s.ID]
	o.mu.Unlock()
	return map[string]any{
		"id": s.ID, "name": s.Name, "enabled": s.Enabled, "servers": s.Servers, "targets": s.Targets,
		"recurrence": s.Recurrence, "describe": s.Recurrence.Describe(), "note": s.Note,
		"notify_kind": s.NotifyKind, "notify_set": notifySet,
		"created": s.Created, "claimed": s.Claimed, "pending": s.Pending, "run_state": s.RunState,
		"running": running, "last_run": s.LastRun, "last_err": s.LastErr, "runs": s.Runs,
		"next_run": next, "due": due, "status": s.Status, "history": s.History,
	}
}
