package arcade

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Manager owns every server, the console hub, and persistence.
type Manager struct {
	ctx            context.Context
	cancel         context.CancelFunc
	operationMu    sync.Mutex
	workerMu       sync.Mutex
	workers        sync.WaitGroup
	closing        bool
	publicOrigin   string
	publicGameHost string

	mu      sync.RWMutex
	servers map[string]*Server
	order   []string

	// saveMu serialises the whole persistence transaction - snapshot through
	// atomic rename. The s.mu acquisition order follows m.order, which
	// Reorder can change between two concurrent saves' snapshots, so without
	// this two saves could lock the same servers in opposite orders and
	// deadlock; it also stops an older snapshot from winning the final rename.
	saveMu  sync.Mutex
	orderMu sync.Mutex

	hub     *Hub
	dataDir string

	metrics *Metrics
	backups *backupState
	auth    *Auth
	mcp     *mcpTokens
	sched   *Scheduler
	offsite *offsiteStore

	// Ports claimed by an import that has not registered its server yet. A
	// copy import runs for minutes on a background goroutine, so without a
	// reservation every concurrent import passes the same portOwner check and
	// they all land on one port. Every member of a claimed binding set is
	// reserved (spans and extras), not just the base.
	//
	// Reservations are owned by a unique lease ID, never by a display name:
	// the name is only a label for error messages. Two operations with the
	// same display name used to release each other's ports, and dropping a
	// reservation by base port leaked every span/extra member until restart.
	reservedPorts map[int]string        // port -> lease ID
	reservedByWho map[string]*portLease // lease ID -> lease

	sim    Runner
	docker Runner

	// lifecycle serialises the check-then-act pairs in Start and Delete. Each
	// reads a server's state and only then commits to it, and with no lock
	// across the pair both can pass their own check: the server is removed
	// while its runner is starting, and the orphaned goroutine goes on driving
	// a server nobody owns - publishing into a room that was just dropped and
	// saving state for an entry that no longer exists.
	//
	// One mutex for the whole process, not one per server. That is only
	// tolerable because it is never held across anything that can block: a
	// state read, a status flip and the small state save behind it. It used to
	// cover Start's docker preflight - `docker info`, `docker images`, and a
	// `docker pull` that runs for minutes on a first start - so a single
	// unresponsive daemon stalled starting, stopping and deleting every other
	// server on the host. Keep slow work out of claimStart.
	lifecycle sync.Mutex

	// SSE subscribers for panel-wide events (status changes, metrics).
	subMu sync.Mutex
	subs  map[chan []byte]struct{}

	// Host CPU is a rate, so it needs the previous reading to mean anything.
	// Directory sizes are walked on a slow ticker rather than per request: a
	// world is gigabytes, and the dashboard asks for every server at once.
	usageMu   sync.RWMutex
	lastCPU   cpuSample
	hostCPU   float64
	hostCPUAt time.Time
	dirSizes  map[string]int64
	dirWalked time.Time
}

func NewManager(dataDir string, hub *Hub) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{ctx: ctx, cancel: cancel,
		servers: map[string]*Server{},
		hub:     hub,
		dataDir: dataDir,
		subs:    map[chan []byte]struct{}{},
		metrics: NewMetrics(),
		backups: &backupState{locked: map[string]bool{}},
		auth:    NewAuth(dataDir),
		mcp:     newMCPTokens(dataDir),
	}
	m.reservedPorts = map[int]string{}
	m.reservedByWho = map[string]*portLease{}
	m.dirSizes = map[string]int64{}
	m.sched = newScheduler(dataDir, m)
	m.offsite = newOffsiteStore(dataDir)
	m.sim = &simRunner{mgr: m}
	m.docker = &dockerRunner{mgr: m}
	return m
}

func (m *Manager) runnerFor(s *Server) Runner {
	if s.Runtime == RuntimeDocker {
		return m.docker
	}
	return m.sim
}

// ------------------------------------------------------------- persistence

func (m *Manager) storePath() string { return filepath.Join(m.dataDir, "servers.json") }

func (m *Manager) Load() error {
	// 0o700 to match the data dir the binary creates: users.json,
	// mcp-tokens.json and audit.json live directly in here, and a
	// world-readable directory leaks the rest of the tree regardless of their
	// own 0o600.
	if err := os.MkdirAll(m.dataDir, 0o700); err != nil {
		return err
	}
	if err := m.loadImportJobs(); err != nil {
		return err
	}
	b, err := os.ReadFile(m.storePath())
	if os.IsNotExist(err) {
		intents, ierr := m.deletionIntents()
		if ierr != nil {
			return ierr
		}
		if len(intents) > 0 {
			return fmt.Errorf("servers.json is missing while durable deletion intents exist; restore server metadata before recovery")
		}
		m.seed()
		return m.Save()
	}
	if err != nil {
		return err
	}
	intents, err := m.deletionIntents()
	if err != nil {
		return err
	}
	var list []*Server
	if err := json.Unmarshal(b, &list); err != nil {
		// Authoritative corruption cannot silently create a replacement registry.
		return fmt.Errorf("servers.json is corrupt; repair it or restore a valid copy before starting: %w", err)
	}
	// `[null]` decodes successfully into a slice holding a nil pointer, and
	// records without an ID cannot be addressed, locked or persisted
	// meaningfully - both used to panic or corrupt the map. Dropped loudly.
	valid := list[:0]
	for i, s := range list {
		if s == nil {
			log.Printf("servers.json: dropped a null record at index %d", i)
			continue
		}
		if _, deleted := intents[s.ID]; deleted {
			continue
		}
		if s.ID == "" {
			log.Printf("servers.json: dropped a record with no id (name %q)", s.Name)
			continue
		}
		valid = append(valid, s)
	}
	list = valid
	// What the file says was running is the only record of intent that
	// survives a reboot, and Load is about to overwrite it. Captured here so
	// resume() can put back what the host took down. See resume().
	wasUp := map[string]bool{}

	m.mu.Lock()
	seen := make(map[string]bool, len(list))
	for _, s := range list {
		if seen[s.ID] {
			log.Printf("servers.json: dropped a duplicate record for %s", s.ID)
			continue
		}
		seen[s.ID] = true
		// Nothing is running after a panel restart; don't claim otherwise.
		if s.Status == StatusRunning || s.Status == StatusStarting || s.Status == StatusStopping {
			wasUp[s.ID] = s.Status != StatusStopping
			if s.DesiredRunning != nil {
				wasUp[s.ID] = *s.DesiredRunning
			}
			s.Status = StatusStopped
		}
		if s.DesiredRunning != nil && *s.DesiredRunning {
			wasUp[s.ID] = true
		}
		if s.Props == nil {
			s.Props = map[string]string{}
		}
		m.servers[s.ID] = s
		m.order = append(m.order, s.ID)
	}
	m.mu.Unlock()

	for id, intent := range intents {
		if err := m.completeDeletion(intent); err != nil {
			log.Printf("deletion %s remains pending: %v", id, err)
		} else if err := m.Save(); err == nil {
			_ = os.Remove(m.deletionPath(id))
		}
	}
	m.backfillVersions()
	m.recoverInterruptedRestores()
	m.recoverAfterBoot(wasUp)
	return nil
}

// recoverInterruptedRestores finishes or discards restore transactions that
// were interrupted by process death.
//
// What recovery may safely delete is decided from the transaction's own
// structure, not from "the staging tree is non-empty". Evacuation moves live
// entries into old/ one at a time, so a crash mid-evacuation leaves SOME
// originals still live. The old recovery treated any non-empty old/ as proof
// that everything live was installed by the restore, deleted every live
// entry, and restored old/ - destroying the originals evacuation never
// reached.
//
// The invariant that makes the safe rule work: an entry only ever enters old/
// by being renamed OUT of the live directory, so a live entry whose name also
// appears in old/ must have been placed there by the install phase (it is a
// replacement, and the original is held); a live entry whose name is NOT in
// old/ is either an original evacuation never reached or a brand-new archive
// entry - and deleting either of those can destroy data, so recovery leaves
// them alone. Worst case that leaves a stray new file beside the restored
// originals; untidy, never destructive.
//
// When putting the held entries back fails, the staging tree is KEPT: it is
// the only remaining copy of whatever did not make it out.
func (m *Manager) recoverInterruptedRestores() {
	for _, s := range m.List() {
		dir := m.serverDir(s)
		root, err := os.OpenRoot(dir)
		if err != nil {
			continue
		}
		defer root.Close()
		ents, err := readDirectoryIn(root, ".")
		if err != nil {
			continue
		}
		for _, e := range ents {
			if !e.IsDir() || !strings.HasPrefix(e.Name(), ".arcade-restore-") {
				continue
			}
			staging := filepath.Join(dir, e.Name())
			if err := m.requireStoppedContainer(s); err != nil {
				m.markRecovery(s, err.Error())
				continue
			}
			if _, cerr := root.Lstat(filepath.Join(e.Name(), ".committed")); cerr == nil {
				s.mu.Lock()
				s.RecoveryRequired = ""
				s.mu.Unlock()
				if err := m.Save(); err != nil {
					m.markRecovery(s, "committed restore recovery could not persist its cleared interlock")
					continue
				}
				if err := root.RemoveAll(e.Name()); err != nil {
					m.markRecovery(s, "committed restore cleanup incomplete")
				}
				continue
			}
			heldEnts, err := readDirectoryIn(root, filepath.Join(e.Name(), "old"))
			if err != nil {
				// R18 (audit pass 7): a read error is not evidence that nothing
				// moved. An I/O or permission failure on old/ used to take the
				// same branch as an empty holding directory and RemoveAll'd the
				// staging tree - which, when old/ was unreadable but full, is the
				// only remaining copy of the previous world. Retained and said so;
				// the operator resolves it by hand with everything still there.
				m.markRecovery(s, "held restore originals could not be read")
				log.Printf("%s: could not read the held originals in %s (%v); the interrupted restore is RETAINED - resolve it by hand before starting this server",
					s.Name, e.Name(), err)
				continue
			}
			// New-format transactions record when evacuation was complete and
			// every candidate name, including files absent from the original world.
			journal, hasJournal, jerr := readRestoreJournalIn(root, e.Name())
			if jerr != nil {
				m.markRecovery(s, "restore journal is corrupt or unreadable")
				continue
			}
			if hasJournal && (journal.Phase == "installing" || journal.Phase == "rolling_back") {
				if journal.Phase == "installing" {
					journal.Phase = "rolling_back"
					if err := writeRestoreJournalIn(root, e.Name(), journal); err != nil {
						m.markRecovery(s, "rollback phase could not be persisted")
						continue
					}
				}
				originalNames := map[string]bool{}
				for _, name := range journal.Original {
					originalNames[name] = true
				}
				heldNames := map[string]bool{}
				for _, entry := range heldEnts {
					heldNames[entry.Name()] = true
				}
				failed := false
				for _, name := range journal.New {
					if filepath.Base(name) != name || name == "." || name == ".." {
						failed = true
						break
					}
					// An original already returned by a prior partial rollback is never
					// removed again. Extra installed names and held replacements are safe.
					if originalNames[name] && !heldNames[name] {
						continue
					}
					if err := root.RemoveAll(name); err != nil {
						failed = true
						break
					}
				}
				if failed {
					m.markRecovery(s, "installed entries could not be removed during rollback")
					continue
				}
			}
			if len(heldEnts) == 0 && !hasJournal {
				log.Printf("%s: discarded an interrupted restore's staging directory %s (nothing had moved)", s.Name, e.Name())
				_ = root.RemoveAll(e.Name())
				continue
			}
			heldNames := make(map[string]bool, len(heldEnts))
			for _, he := range heldEnts {
				heldNames[he.Name()] = true
			}
			// Remove ONLY the live entries whose originals are held: those are
			// replacements the interrupted install put there, and they block
			// the originals' return. Everything else live is left untouched.
			if liveEnts, lerr := readDirectoryIn(root, "."); lerr == nil {
				for _, le := range liveEnts {
					if le.Name() == e.Name() || !heldNames[le.Name()] {
						continue
					}
					_ = root.RemoveAll(le.Name())
				}
			}
			if rerr := restoreHeldIn(root, filepath.Join(e.Name(), "old")); rerr != nil {
				m.markRecovery(s, "restore rollback incomplete")
				log.Printf("%s: an interrupted restore could not be rolled back fully; the previous world is RETAINED at %s (%v). Resolve it by hand before starting this server.",
					s.Name, staging, rerr)
				continue
			}
			if hasJournal {
				s.mu.Lock()
				s.Port = journal.OldPort
				s.Props = journal.OldProps
				s.MaxPlayers = journal.OldMaxPlayers
				if s.MaxPlayers == 0 {
					s.MaxPlayers = atoi(journal.OldProps["max-players"])
				}
				s.mu.Unlock()
			}
			s.mu.Lock()
			s.RecoveryRequired = ""
			s.mu.Unlock()
			if err := m.Save(); err != nil {
				m.markRecovery(s, "restore metadata rollback could not be persisted")
				continue
			}
			log.Printf("%s: recovered an interrupted restore - the previous world was put back from %s",
				s.Name, e.Name())
			_ = root.RemoveAll(e.Name())
		}
	}
}

// backfillVersions fills in a version for servers recorded as "unknown".
//
// Detection reads version.json out of the jar, which is where Paper, Purpur,
// Spigot and vanilla record the exact Minecraft version - `paper.jar` carries
// nothing in its name, and that is the normal case for a server that updates in
// place. But detection runs at import time and only at import time, so every
// server imported before that reader existed kept the "unknown" it was written
// with, forever, while the answer sat inside a jar on disk the whole time. The
// deployed fleet was four Paper servers reading "paper unknown" in their own
// header for exactly this reason.
//
// Only ever fills a blank. A version already recorded is the operator's or the
// importer's, and is not second-guessed by a jar that may since have been
// replaced. Nothing recomputes the image from this - Image is fixed when the
// server is created - so a backfill cannot move a running server onto a
// different JRE.
func (m *Manager) backfillVersions() {
	filled := 0
	for _, s := range m.List() {
		s.mu.Lock()
		unknown := s.Version == "" || strings.EqualFold(s.Version, "unknown")
		jar := s.LaunchJar
		s.mu.Unlock()
		if !unknown || jar == "" {
			continue
		}
		path := filepath.Join(m.serverDir(s), jar)
		v := versionFromJar(path)
		if v == "" {
			// A proxy is not a Minecraft build and ships no version.json, so
			// its own manifest is the honest source for what it is running.
			v = jarImplVersion(path)
		}
		if v == "" {
			continue
		}
		s.mu.Lock()
		s.Version = v
		s.mu.Unlock()
		log.Printf("%s: version was unknown, read %s from %s", s.Name, v, jar)
		filled++
	}
	if filled > 0 {
		_ = m.Save()
	}
}

// How long to keep waiting for the Docker daemon at startup, and how often to
// ask. The panel's unit is ordered After=docker.service, which is satisfied
// when that unit *starts*, not when the socket answers - so on a cold boot the
// panel can come up first and find nothing.
var (
	bootRecoveryWindow = 2 * time.Minute
	bootRecoveryPoll   = 3 * time.Second
)

// recoverAfterBoot re-adopts what is still running and restarts what the host
// took down, waiting for the daemon if it has to.
//
// Both halves fail closed when Docker is not answering: reconcile returns
// early and resume's Start refuses with "docker is not reachable". Run once at
// startup with no retry, that turns the exact scenario resume was built for -
// a host reboot - into the failure it was built to prevent, because after a
// reboot is precisely when the daemon is least likely to be up yet. It would
// have looked identical to the original bug: every server stopped, nothing
// explaining why.
func (m *Manager) recoverAfterBoot(wasUp map[string]bool) {
	// A healthy boot behaves exactly as before: synchronous, no goroutine.
	if dockerReachable() {
		m.reconcile()
		m.resume(wasUp)
		return
	}

	// Nothing to wait for. Notably this is every test and every simulator-only
	// run, so neither pays for a polling goroutine.
	docked := false
	for _, s := range m.List() {
		if s.Runtime == RuntimeDocker {
			docked = true
			break
		}
	}
	if !docked {
		return
	}

	m.own(func() {
		defer recoverPanic("boot recovery")
		deadline := time.Now().Add(bootRecoveryWindow)
		for time.Now().Before(deadline) {
			if waitContext(m.ctx, bootRecoveryPoll) != nil {
				return
			}
			if !dockerReachable() {
				continue
			}
			log.Printf("docker answered; re-adopting and resuming servers")
			m.reconcile()
			m.resume(wasUp)
			return
		}
		// Loudly: this is the state where the panel shows a fleet of stopped
		// servers and the operator has no idea one of them ever tried.
		log.Printf("docker did not answer within %s of startup; %d server(s) that were running "+
			"before the panel stopped were NOT restored, and no container was re-adopted",
			bootRecoveryWindow, len(wasUp))
	})
}

// resume restarts servers that were running when the panel last saw them and
// whose containers are gone.
//
// Containers run with --rm and no restart policy, so a host reboot takes every
// server down and reconcile() finds nothing to re-adopt: the panel came back
// up with eight servers all stopped and no indication anything was wrong. On
// the deployed host that is exactly what happened - the box had been up 23
// hours and the containers 19, because someone had to notice and press Start.
//
// Deliberately restoring the previous state rather than a per-server autostart
// flag. A flag has to answer "is this a boot or an upgrade?", and gets it wrong
// in one direction or the other: it either resurrects a server you stopped on
// purpose an hour ago, or leaves one down after a reboot because nobody set it.
// The last saved status already carries the answer. A server that crash-loops
// saves itself as stopped and so is not tried again on the next boot.
func (m *Manager) resume(wasUp map[string]bool) {
	if len(wasUp) == 0 {
		return
	}
	type bootIntent struct {
		server     *Server
		generation uint64
	}
	var pending []bootIntent
	for _, s := range m.List() {
		// Docker only. Simulator servers are a development fixture; bringing
		// five of them back on every `go run` is noise, not recovery.
		if !wasUp[s.ID] || s.Runtime != RuntimeDocker || s.State() != StatusStopped {
			continue
		}
		s.mu.Lock()
		generation := s.IntentGeneration
		desired := s.DesiredRunning
		wanted := desired == nil || *desired
		s.mu.Unlock()
		if !wanted {
			continue
		}
		if desired == nil || generation == 0 {
			var err error
			generation, err = m.persistIntent(s, true)
			if err != nil {
				continue
			}
		}
		pending = append(pending, bootIntent{s, generation})
	}
	if len(pending) == 0 {
		return
	}

	// Off the boot path, and staggered: these are JVMs, and starting five at
	// once on a 4-vCPU host means all five take the hit of each other's world
	// load. The panel answers requests while they come up.
	m.own(func() {
		for i, intent := range pending {
			s := intent.server
			if i > 0 {
				if waitContext(m.ctx, resumeStagger) != nil {
					return
				}
			}
			log.Printf("resuming %s, which was running before the panel stopped", s.Name)
			m.panelLine(s, "info", "Resuming - this server was running before the panel restarted.")
			if err := m.startExpected(s.ID, intent.generation); err != nil {
				log.Printf("could not resume %s: %v", s.Name, err)
				m.panelLine(s, "error", "Could not resume automatically: "+err.Error())
				continue
			}
			m.audit("panel", "server.resume", s.ID, s.Name)
		}
	})
}

// Long enough that two Minecraft worlds are not loading at the same instant,
// short enough that a network of eight is back inside a couple of minutes.
var resumeStagger = 15 * time.Second

// reconcile re-adopts containers that outlived the panel. Load() optimistically
// marks everything stopped, which is right for the in-process simulator and
// wrong for Docker: those containers keep running across a panel restart.
func (m *Manager) reconcile() {
	dr, ok := m.docker.(*dockerRunner)
	if !ok || !dockerReachable() {
		return
	}
	for _, s := range m.List() {
		if s.Runtime != RuntimeDocker || !containerRunning(s.ID) {
			continue
		}
		if err := m.recoverContainerIdentity(s); err != nil {
			m.markRecovery(s, "live container ownership or bindings require recovery")
			log.Printf("cannot adopt %s: %v", s.ID, err)
			continue
		}
		emit := func(l Line) { m.emit(s, l) }
		if err := dr.Adopt(s, emit); err != nil {
			log.Printf("could not re-attach to %s: %v", s.Name, err)
			continue
		}
		log.Printf("re-attached to %s, which was still running", s.Name)
	}
}

func (m *Manager) Save() error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	return m.saveHeld()
}
func (m *Manager) saveHeld() error {

	m.mu.RLock()
	list := make([]*Server, 0, len(m.order))
	for _, id := range m.order {
		if s, ok := m.servers[id]; ok {
			list = append(list, s)
		}
	}
	m.mu.RUnlock()

	// json.Marshal reads Status, StartedAt, Props and PendingRestart directly.
	// Runner goroutines write those, so the marshal has to happen with every
	// server held - otherwise persistence races state changes.
	for _, s := range list {
		s.mu.Lock()
	}
	b, err := json.MarshalIndent(list, "", "  ")
	for _, s := range list {
		s.mu.Unlock()
	}
	if err != nil {
		return err
	}
	return writeFileAtomic(m.storePath(), b, 0o644)
}

// seed gives a first run something to look at rather than an empty panel.
func (m *Manager) seed() {
	specs := []struct {
		name, tpl, ver string
		port           int
	}{
		{"My Purpur Server", "purpur", "1.20.4", 25565},
		{"Survie PSEU1", "paper", "1.20.4", 25566},
		{"Clone Wars", "forge", "1.20.1", 25567},
		{"Bungee Testing Server", "velocity", "3.3.0", 25577},
		{"Creative Flats", "vanilla", "1.20.4", 25571},
	}
	for _, sp := range specs {
		t := templateBySlug(sp.tpl)
		s := m.newServer(sp.name, t, sp.ver, sp.port, RuntimeSim)
		m.mu.Lock()
		m.servers[s.ID] = s
		m.order = append(m.order, s.ID)
		m.mu.Unlock()
		// seedServerFiles now reports a genuinely failed write instead of a
		// stat race, and a demo server with no eula.txt looks fine in the panel
		// until the operator tries to start it. Say so at boot.
		if err := m.seedServerFiles(s); err != nil {
			log.Printf("could not seed files for %q: %v", sp.name, err)
		}
	}
}

// ------------------------------------------------------------------ CRUD

// newID preserves the deployed numeric shape with cryptographic identity.
// Registration exclusively claims its managed directory before any writes.
func (m *Manager) newID() string {
	for {
		id := "s" + randomDigits(24)
		if !m.idTaken(id) {
			return id
		}
	}
}

// idTaken checks both places an ID can already be in use. The map is the
// panel's own view; the directory catches an ID whose server was removed from
// the panel while its files were left behind, which `teploy-arcade` does on
// purpose for a delete that keeps data.
func (m *Manager) idTaken(id string) bool {
	m.mu.RLock()
	_, ok := m.servers[id]
	m.mu.RUnlock()
	if ok {
		return true
	}
	if _, err := os.Stat(filepath.Join(m.dataDir, "servers", id)); err == nil {
		return true
	}
	if _, err := os.Stat(m.backupDir(id)); err == nil {
		return true
	}
	return false
}

// Entropy failure fails closed instead of generating predictable identities.
func randomDigits(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("cryptographic entropy unavailable for server identity")
	}
	out := make([]byte, n)
	for i, v := range b {
		out[i] = '0' + v%10
	}
	return string(out)
}

func (m *Manager) newServer(name string, t *Template, version string, port int, runtime string) *Server {
	if version == "" && len(t.Versions) > 0 {
		version = t.Versions[0]
	}
	s := &Server{
		ID:       m.newID(),
		Name:     name,
		Template: t.Slug,
		Mark:     t.Mark,
		Game:     t.Game,
		Version:  version,
		Runtime:  runtime,
		// Tagged by version, not left at :latest - see java.go. An old modpack
		// on a Java 21 image fails inside the game's log, where the panel
		// cannot explain it.
		Image:      imageForVersion(t.Image, version),
		Port:       port,
		Protocols:  slices.Clone(t.Protocols),
		PortSpan:   t.PortSpan,
		ExtraPorts: slices.Clone(t.ExtraPorts),
		ReadyLog:   t.ReadyLog,
		DataPath:   t.DataPath,
		Env:        maps.Clone(t.Env),
		Args:       slices.Clone(t.Args),
		Console:    t.Console,
		MemoryMB:   t.MemoryMB,
		CPU:        t.CPU,
		DiskGB:     t.DiskGB,
		MaxPlayers: t.MaxPlayers,
		Status:     StatusStopped,
		CreatedAt:  time.Now(),
	}
	s.Props = defaultProps(t, name, port, t.MaxPlayers)
	return s
}

// Bounds for the three resource fields a client can set. 0 means "use the
// template's value" for all three, so it is always accepted.
const (
	// Below 512 MB the JVM cannot start at all, and jvmHeapMB's floor would
	// hand the container an -Xmx larger than its own memory limit - the kernel
	// then kills the server mid-chunk-generation with nothing in the log that
	// points back at the number someone typed here.
	minServerMemMB = 512
	maxServerMemMB = 1 << 20 // 1 TB, well past any real host
	minServerCPU   = 0.1     // docker refuses --cpus below 0.01; 0.1 is the floor a game server is usable at
	maxServerCPU   = 256.0

	// The floor for images that launch a JVM (itzg's Minecraft and proxy
	// images). See checkJavaMemory.
	minJavaServerMemMB = 1024
)

func checkServerLimits(port, memMB int, cpu float64) error {
	if port != 0 && (port < 1 || port > 65535) {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	if memMB != 0 && (memMB < minServerMemMB || memMB > maxServerMemMB) {
		return fmt.Errorf("memory must be between %d and %d MB", minServerMemMB, maxServerMemMB)
	}
	// Rejected rather than clamped, and negatives rejected rather than ignored:
	// silently substituting a different limit than the one asked for is how an
	// operator ends up debugging a server that is not running with the
	// resources the panel says it has.
	if cpu != 0 && (cpu < minServerCPU || cpu > maxServerCPU) {
		return fmt.Errorf("cpu must be between %g and %g cores", minServerCPU, maxServerCPU)
	}
	return nil
}

// checkFitsHost refuses a limit the machine cannot honour.
//
// checkServerLimits above bounds a server against absolutes - 512 MB to 1 TB,
// 0.1 to 256 cores - which are the same numbers on a Raspberry Pi and a 512 GB
// server, so on any real host they permit a number that cannot work. Disk has
// been refused against the real machine since checkDiskSpace; memory and CPU
// were checked against nothing at all. The create wizard drew a warning bar
// when the total went over, and the Settings page did not even do that, so
// giving one server more memory than the box has was a valid request that
// succeeded, reported success, and was resolved by the OOM killer at the next
// restart.
//
// This refuses only what is impossible for a single server. Overcommitment
// across servers stays allowed and stays a warning: limits are caps rather than
// reservations, and a host deliberately running five 4 GB caps on 13 GB is an
// operations decision the panel has no business overruling. See hostCapacity
// for the sum it reports and the wizard's bar.
func checkFitsHost(memMB int, cpu float64) error {
	if memMB > 0 && hostMemMB > 0 && memMB > hostMemMB {
		return fmt.Errorf("this asks for %d MB and the host has %d MB in total", memMB, hostMemMB)
	}
	if cpu > 0 && hostCPUs > 0 && cpu > hostCPUs {
		return fmt.Errorf("this asks for %g cores and the host has %g", cpu, hostCPUs)
	}
	return nil
}

func (m *Manager) Create(name, tplSlug, version string, port, memMB int, cpu float64, runtime string) (*Server, error) {
	t := templateBySlug(tplSlug)
	if t == nil {
		return nil, fmt.Errorf("unknown template %q", tplSlug)
	}
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}
	// Ranges are checked here rather than in the HTTP handler because this is
	// the boundary every caller crosses. A handler-only check is one new call
	// site away from being no check at all, and these values do not stop at the
	// panel: they become `-p`, `--memory` and `--cpus` on a docker command line
	// and `server-port` in server.properties.
	if err := checkServerLimits(port, memMB, cpu); err != nil {
		return nil, err
	}
	if err := checkFitsRuntime(runtime, memMB, cpu); err != nil {
		return nil, err
	}
	// An unknown runtime is refused rather than silently simulated: a typo in
	// "docker" used to report the successful creation of a simulated server,
	// which the operator only met when the real thing never appeared.
	if runtime == "" {
		runtime = RuntimeSim
	}
	if runtime != RuntimeSim && runtime != RuntimeDocker {
		return nil, fmt.Errorf("unknown runtime %q (use %q or %q)", runtime, RuntimeSim, RuntimeDocker)
	}
	// Claimed, not merely checked - and when the caller left the port to the
	// panel, the search walks the template's FULL geometry (span and fixed
	// extras), because a free base with an occupied extra is not a free
	// binding set. The old suggestion compared single numbers and handed
	// Create a base it would immediately refuse.
	lease := ""
	if port == 0 {
		hint := t.PortHint
		if hint == 0 {
			hint = 25565
		}
		for base := hint; base <= 65535; base++ {
			cand, cerr := candidateBindings(base, t.Protocols, t.PortSpan, t.ExtraPorts)
			if cerr != nil {
				continue // the span runs off the top of the range
			}
			l, holder, ok := m.claimPortBindings(cand, name)
			if !ok {
				if holder == "" && l == "" {
					return nil, fmt.Errorf("could not allocate a port reservation")
				}
				continue
			}
			port, lease = base, l
			break
		}
		if port == 0 {
			return nil, fmt.Errorf("no free port found for %s (needs %d consecutive and its fixed extras)", t.Name, maxInt(1, t.PortSpan))
		}
	} else {
		cand, err := candidateBindings(port, t.Protocols, t.PortSpan, t.ExtraPorts)
		if err != nil {
			return nil, err
		}
		l, holder, ok := m.claimPortBindings(cand, name)
		if !ok {
			if holder == "" {
				return nil, fmt.Errorf("could not allocate a port reservation")
			}
			return nil, fmt.Errorf("port %d is already used by %q", port, holder)
		}
		lease = l
	}
	claimHeld := true
	defer func() {
		if claimHeld {
			m.releaseReservation(lease)
		}
	}()
	// The same seam Start probes through, rather than a second direct call:
	// one question, one answer, and it is what makes the create path testable.
	if runtime == RuntimeDocker && !dockerReachable() {
		return nil, fmt.Errorf("docker is not reachable on this host")
	}
	if err := m.checkDiskSpace(t.DiskGB); err != nil {
		return nil, err
	}

	s := m.newServer(name, t, version, port, runtime)
	// A template's CPU figure is the panel's own suggestion, not the operator's
	// request, and every template ships one sized for a normal host. On a small
	// one - a 2-core VPS, which is a completely ordinary place to self-host this
	// - most of them exceed it, and docker refuses a --cpus above the core count
	// outright: "Range of CPUs is from 0.01 to 2.00, as there are only 2 CPUs
	// available". So the default would have produced a server that could not
	// start, on the machines least able to diagnose it.
	//
	// Capped rather than refused, and only when it came from the template.
	// checkServerLimits refuses rather than clamps on purpose - silently
	// substituting a limit an operator did not ask for is how they end up
	// debugging a server running on numbers the panel never showed them - but
	// that rule is about *their* number. Overruling our own suggestion to fit
	// their machine is not the same act, and a lower CPU quota costs speed
	// rather than correctness, which is why memory is still refused instead.
	if s.Runtime != RuntimeDocker && cpu == 0 && hostCPUs > 0 && s.CPU > hostCPUs {
		log.Printf("%s: template %s suggests %g cores and this host has %g; using %g",
			name, t.Slug, s.CPU, hostCPUs, hostCPUs)
		s.CPU = hostCPUs
	}
	if memMB > 0 {
		s.MemoryMB = memMB
	}
	if cpu > 0 {
		s.CPU = cpu
	}
	// The EFFECTIVE configuration is validated, not the caller's raw values:
	// memMB=0 means "use the template's default", and a default larger than
	// the host used to pass because only the supplied values were checked.
	if err := checkServerLimits(s.Port, s.MemoryMB, s.CPU); err != nil {
		return nil, err
	}
	if err := checkFitsRuntime(s.Runtime, s.MemoryMB, s.CPU); err != nil {
		return nil, err
	}
	// R46: the effective memory must also leave a JVM its native reserve on
	// the images that launch one - checked on the effective value, which
	// includes the template's default.
	if err := checkFitsDaemon(s.Runtime, s.MemoryMB, s.CPU); err != nil {
		return nil, err
	}
	if err := checkJavaMemory(s.Image, s.MemoryMB); err != nil {
		return nil, err
	}
	s.Props["max-players"] = itoa(s.MaxPlayers)
	s.Props["server-port"] = itoa(port)
	s.Props["motd"] = name

	dir := filepath.Join(m.dataDir, "servers", s.ID)
	if err := os.MkdirAll(filepath.Dir(dir), 0755); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0755); err != nil {
		return nil, fmt.Errorf("could not exclusively claim new server directory: %w", err)
	}

	// Seeded before registration, not after: the old order inserted the server
	// into the manager first, so a failed seed returned an error while leaving
	// a ghost in the list holding its port. The server is invisible to every
	// other goroutine until it is both seeded and persisted, which also makes
	// the unlocked Props writes above safe - nothing else can reach the map.
	if err := m.seedServerFiles(s); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}

	// Seeded by a process running as root, into a directory root just made, so
	// every file belongs to root - and the container runs as uid 1000 with no
	// --user flag, so it cannot write one of them. Handed over before anything
	// can start.
	if s.Runtime == RuntimeDocker {
		chownTree(dir, containerRunUID, containerRunGID)
	}

	// Provisional registration through persistence, inside the lifecycle
	// mutex: Start and Delete commit their transitions under the same lock,
	// so neither can observe - let alone claim - a server whose Save has not
	// committed. Rollback can then never yank a tree out from under a
	// process the panel just started.
	m.lifecycle.Lock()
	m.saveMu.Lock()
	m.mu.Lock()
	m.servers[s.ID] = s
	m.order = append(m.order, s.ID)
	// The whole lease, inside the same critical section as the registration:
	// the server now owns the binding set, and there must be no window where
	// neither the lease nor the server holds it.
	m.releaseReservationLocked(lease)
	m.mu.Unlock()
	claimHeld = false

	// Persistence failures are not acknowledged: a server returned with "ok"
	// that vanishes at the next restart is a lie the operator only meets as an
	// outage. Rolled back the same way the clone path rolls its registration
	// back, so the two paths stay consistent.
	if err := m.saveHeld(); err != nil {
		m.mu.Lock()
		delete(m.servers, s.ID)
		for i, id := range m.order {
			if id == s.ID {
				m.order = append(m.order[:i], m.order[i+1:]...)
				break
			}
		}
		m.mu.Unlock()
		m.saveMu.Unlock()
		m.lifecycle.Unlock()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("could not persist the new server: %w", err)
	}
	m.saveMu.Unlock()
	m.lifecycle.Unlock()

	m.broadcastEvent("server.created", s.ID)
	return s, nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// SetResources changes a server's memory and CPU allotment.
//
// These only reach the container as `--memory` and `--cpus` on the next
// `docker run`, so a running server keeps its current limits until it restarts
// - and says so, rather than letting the panel report a number the container is
// not actually held to.
//
// 0 means "leave this one alone", matching Create and StartImport.
func (m *Manager) SetResources(s *Server, memMB int, cpu float64) ([]string, error) {
	// Same bounds as every other way a server's resources get set. A limit that
	// only holds at creation is not a limit.
	if err := checkServerLimits(0, memMB, cpu); err != nil {
		return nil, err
	}
	if err := checkFitsDaemon(s.Runtime, memMB, cpu); err != nil {
		return nil, err
	}
	if err := checkFitsRuntime(s.Runtime, memMB, cpu); err != nil {
		return nil, err
	}
	if memMB == 0 && cpu == 0 {
		return nil, fmt.Errorf("nothing to change: pass memory_mb, cpu, or both")
	}
	// R46: the proposed memory must leave a JVM its native reserve on images
	// that launch one. Checked on the incoming value before anything moves.
	s.mu.Lock()
	image := s.Image
	effectiveMem := s.MemoryMB
	if memMB > 0 {
		effectiveMem = memMB
	}
	s.mu.Unlock()
	if err := checkJavaMemory(image, effectiveMem); err != nil {
		return nil, err
	}

	s.fsMu.RLock()
	defer s.fsMu.RUnlock()

	s.editMu.Lock()
	defer s.editMu.Unlock()
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	if err := m.requireRegistered(s); err != nil {
		return nil, err
	}
	s.mu.Lock()
	oldMem, oldCPU, oldPending := s.MemoryMB, s.CPU, slices.Clone(s.PendingRestart)
	changed := []string{}
	if memMB > 0 && memMB != s.MemoryMB {
		s.MemoryMB = memMB
		changed = append(changed, "Memory")
	}
	if cpu > 0 && cpu != s.CPU {
		s.CPU = cpu
		changed = append(changed, "CPU")
	}
	// Starting counts too: docker run has already returned with the OLD
	// limits by the time the status flips, and "applied" would be a lie.
	running := s.Status == StatusRunning || s.Status == StatusStarting
	if len(changed) > 0 && running {
		// Merged rather than replaced: a settings change may already be waiting
		// on the same restart, and dropping it would tell the operator their
		// edit had taken effect.
		for _, c := range changed {
			if !contains(s.PendingRestart, c) {
				s.PendingRestart = append(s.PendingRestart, c)
			}
		}
		sort.Strings(s.PendingRestart)
	}
	pending := append([]string(nil), s.PendingRestart...)
	s.mu.Unlock()

	if err := m.saveHeld(); err != nil {
		s.mu.Lock()
		s.MemoryMB, s.CPU, s.PendingRestart = oldMem, oldCPU, oldPending
		s.mu.Unlock()
		return nil, err
	}
	m.broadcastEvent("server.updated", s.ID)
	if !running {
		return nil, nil
	}
	return pending, nil
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// Reorder sets the order servers are listed and tabbed in.
//
// Order was creation order with no way to change it, which stops being a
// detail once someone runs more servers than fit on screen: the tab strip is
// the primary way you move between them, and you cannot put the one you watch
// all day first.
//
// Ids not mentioned keep their relative order and follow the ones that were,
// so a client holding a stale list cannot silently drop a server that was
// created while the operator was dragging. Unknown ids are ignored rather than
// rejected - a server deleted mid-drag should not fail the whole reorder.
func (m *Manager) Reorder(ids []string) error {
	m.orderMu.Lock()
	defer m.orderMu.Unlock()
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	previous := slices.Clone(m.order)
	seen := make(map[string]bool, len(ids))
	next := make([]string, 0, len(m.order))
	for _, id := range ids {
		if _, ok := m.servers[id]; !ok || seen[id] {
			continue
		}
		seen[id] = true
		next = append(next, id)
	}
	for _, id := range m.order {
		if !seen[id] {
			next = append(next, id)
		}
	}
	m.order = next
	m.mu.Unlock()

	if err := m.saveHeld(); err != nil {
		m.mu.Lock()
		for _, id := range m.order {
			if !slices.Contains(previous, id) {
				previous = append(previous, id)
			}
		}
		m.order = previous
		m.mu.Unlock()
		return err
	}
	m.broadcastEvent("servers.reordered", "")
	return nil
}

func (m *Manager) Delete(id string) error { return m.DeleteIntent(id, true, true) }

func (m *Manager) DeleteIntent(id string, deleteData, deleteBackups bool) error {
	// fsMu first, then lifecycle: a stopped server deleted while a backup or
	// restore owns the exclusive filesystem gate would have its tree (or an
	// adopted server's operator-owned tree) removed or swapped underneath
	// that transaction.
	s := m.Get(id)
	if s == nil {
		return fmt.Errorf("no such server")
	}
	s.fsMu.Lock()
	defer s.fsMu.Unlock()

	// Held from the state check through the map mutation, so a Start cannot
	// slip between them and leave a runner attached to a deleted server.
	m.lifecycle.Lock()
	if st := s.State(); st == StatusRunning || st == StatusStarting {
		m.lifecycle.Unlock()
		return fmt.Errorf("stop the server before deleting it")
	}
	if err := m.beginDeletion(s, deleteData, deleteBackups); err != nil {
		m.lifecycle.Unlock()
		return err
	}
	m.mu.Lock()
	delete(m.servers, id)
	for i, x := range m.order {
		if x == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	m.mu.Unlock()

	// A server may still be stopping when it is deleted, and once the map entry
	// is gone nothing else will ever cancel its runner: the simulator would keep
	// ticking and republishing, which recreates the room DropRoom is about to
	// remove and leaks both for the life of the process.
	s.mu.Lock()
	proc := s.proc
	s.proc = nil
	s.mu.Unlock()
	m.lifecycle.Unlock()
	if proc != nil {
		proc.stop()
	}

	m.metrics.drop(id)
	m.hub.DropRoom(id)
	// Everything else that referred to this server is dropped here; its
	// schedule was the one thing that stayed behind, firing on a timer at a
	// server that no longer exists.
	if n := m.sched.DropServer(id); n > 0 {
		log.Printf("%s: removed %d scheduled task(s) along with the server", id, n)
	}
	if n := m.offsite.dropServer(id); n > 0 {
		log.Printf("%s: removed from %d backup schedule(s) along with the server", id, n)
	}
	// Cleanup failures are reported, not discarded: "deleted" used to be
	// returned while the world directory, the backups, or the persisted entry
	// survived - and an entry whose files are gone but whose servers.json row
	// remains resurrects at the next restart pointing at nothing. The server
	// is already detached at this point, so the error says what still needs
	// attention rather than undoing the detach.
	//
	// The direct path (not serverDir's resolved one) is deliberate for an
	// adopted server: RemoveAll on the panel's own symlink unlinks the entry,
	// never the operator's tree behind it.
	var cleanupErrs []error
	if err := m.completeDeletion(deletionIntent{id, s.Runtime, deleteData, deleteBackups}); err != nil {
		cleanupErrs = append(cleanupErrs, err)
	}
	if err := m.Save(); err != nil {
		cleanupErrs = append(cleanupErrs, fmt.Errorf("the server list could not be persisted: %w", err))
	}
	if len(cleanupErrs) == 0 {
		_ = os.Remove(m.deletionPath(id))
	}
	m.broadcastEvent("server.deleted", id)
	if len(cleanupErrs) > 0 {
		return fmt.Errorf("the server was removed from the panel, but cleanup is incomplete: %w", errors.Join(cleanupErrs...))
	}
	return nil
}

// requireRegistered re-validates that this *Server is still the manager's live
// entry for its ID. File, plugin and backup operations can wait minutes on the
// server's filesystem gate while Delete removes the server; without this
// check the waiter wakes up and its next ensureServerDir call RECREATES the
// directory of a deleted server, publishing a ghost.
func (m *Manager) requireRegistered(s *Server) error {
	m.mu.RLock()
	same := m.servers[s.ID] == s
	m.mu.RUnlock()
	if !same {
		return fmt.Errorf("this server no longer exists")
	}
	s.mu.Lock()
	recovery := s.RecoveryRequired
	s.mu.Unlock()
	if recovery != "" {
		return fmt.Errorf("server recovery is required: %s", recovery)
	}
	return nil
}

func (m *Manager) Get(id string) *Server {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.servers[id]
}

func (m *Manager) List() []*Server {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Server, 0, len(m.order))
	for _, id := range m.order {
		if s, ok := m.servers[id]; ok {
			out = append(out, s)
		}
	}
	return out
}

// claimPort reserves a port for an in-flight import, atomically with the check
// that nothing else holds it. Returns what holds it when the claim fails.
// portBinding is one published port: a number and its protocol. Templates
// declare spans (Valheim wants three consecutive UDP ports) and fixed extras
// (Geyser's 19132/udp); the old ledger compared only base ports, so two
// servers could be assigned overlapping spans/extras that only Docker
// caught, at start time, with an error naming nothing actionable.
type portBinding struct {
	port  int
	proto string
}

func parseBindingNumber(spec string) (int, string) {
	p, proto, _ := strings.Cut(spec, "/")
	if proto == "" {
		proto = "tcp"
	}
	return atoi(p), strings.ToLower(proto)
}

// serverBindings is every host port a server's container will publish.
// s.mu must NOT be held by the caller of the locked variants below; this
// standalone copy takes it itself.
func serverBindings(s *Server) []portBinding {
	s.mu.Lock()
	defer s.mu.Unlock()
	return serverBindingsLocked(s)
}

func serverBindingsLocked(s *Server) []portBinding {
	build := func(base int) []portBinding {
		protos := s.Protocols
		if len(protos) == 0 {
			protos = []string{"tcp"}
		}
		var out []portBinding
		span := s.PortSpan
		if span < 1 {
			span = 1
		}
		for i := 0; i < span; i++ {
			if base+i > 65535 {
				break
			}
			for _, pr := range protos {
				out = append(out, portBinding{base + i, pr})
			}
		}
		for _, extra := range s.ExtraPorts {
			n, pr := parseBindingNumber(extra)
			if n > 0 {
				out = append(out, portBinding{n, pr})
			}
		}
		return out
	}
	var out []portBinding
	// While a container is live, the port it was CREATED with stays bound
	// until the restart that applies s.Port actually recreates it - the
	// ledger holds both sides of the transition.
	if s.BindPort > 0 && s.BindPort != s.Port {
		out = append(out, build(s.BindPort)...)
	}
	out = append(out, build(s.Port)...)
	out = append(out, s.DynamicBindings...)
	return out
}

func bindingConflict(a, b []portBinding) bool {
	for _, x := range a {
		for _, y := range b {
			if x.port == y.port && x.proto == y.proto {
				return true
			}
		}
	}
	return false
}

// reservedBindings expands the numeric reservation map: a reservation holds
// exactly the base port (imports/clones have not read a template's span
// yet, so the conservative check compares the base number on any protocol).
func reservedConflicts(reserved map[int]string, b []portBinding) string {
	for _, x := range b {
		if holder, ok := reserved[x.port]; ok {
			return holder
		}
	}
	return ""
}

// candidateBindings expands a would-be server's full publishing set from
// its template geometry. Candidates must be expanded exactly like existing
// servers: a Palworld at 8212 with fixed 27015/udp used to pass admission
// while another server already held 27015/udp, and Docker caught it at start
// with an error naming nothing actionable. Every member must be in range.
func candidateBindings(base int, protos []string, span int, extras []string) ([]portBinding, error) {
	if len(protos) == 0 {
		protos = []string{"tcp"}
	}
	if span < 1 {
		span = 1
	}
	var out []portBinding
	for i := 0; i < span; i++ {
		p := base + i
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("port %d (base %d + span offset %d) is out of range", p, base, i)
		}
		for _, pr := range protos {
			out = append(out, portBinding{p, pr})
		}
	}
	for _, extra := range extras {
		n, pr := parseBindingNumber(extra)
		if n < 1 || n > 65535 {
			return nil, fmt.Errorf("extra port %q is out of range", extra)
		}
		out = append(out, portBinding{n, pr})
	}
	return out, nil
}

func (m *Manager) claimPortBindings(cand []portBinding, label string) (lease, holder string, ok bool) {
	lease, err := randomHex(8)
	if err != nil {
		return "", "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.order {
		s, ok := m.servers[id]
		if !ok {
			continue
		}
		// serverBindings takes s.mu itself; the manager -> server lock order
		// is the documented one (changeServerPort and Save already use it).
		// The old call read s.Protocols/PortSpan/ExtraPorts/BindPort with only
		// the manager mutex held - a data race against every settings edit.
		if bindingConflict(serverBindings(s), cand) {
			return "", s.Name, false
		}
	}
	for _, b := range cand {
		if existing, taken := m.reservedPorts[b.port]; taken {
			return "", m.reservedByWho[existing].label + " (import in progress)", false
		}
	}
	m.reservedByWho[lease] = &portLease{label: label, ports: portsOf(cand)}
	for _, b := range cand {
		m.reservedPorts[b.port] = lease
	}
	return lease, "", true
}

// portLease is one operation's reservation: every port it claimed, and the
// human-readable label shown when someone else collides with it.
type portLease struct {
	label string
	ports []int
}

// dynamicBindings probes the server tree for runtime-derived ports (the
// Geyser Bedrock UDP port today) at launch time, so claimStart can admit
// them into the ledger from pure state afterwards. Runs OUTSIDE the manager
// lock - it reads disk.
func dynamicBindings(dataDir, serverID string) []portBinding {
	var out []portBinding
	if port, ok := geyserPort(filepath.Join(dataDir, "servers", serverID)); ok {
		out = append(out, portBinding{port, "udp"})
	}
	return out
}

func portsOf(cand []portBinding) []int {
	out := make([]int, 0, len(cand))
	for _, b := range cand {
		out = append(out, b.port)
	}
	return out
}

func (m *Manager) claimPort(port int, label string) (string, string, bool) {
	cand, err := candidateBindings(port, nil, 1, nil)
	if err != nil {
		return "", err.Error(), false
	}
	return m.claimPortBindings(cand, label)
}

// releaseReservation drops a lease's whole claim: every span and extra member,
// never only the base port. Idempotent, so the deferred cleanup after a
// registration that already consumed the lease is a no-op.
func (m *Manager) releaseReservation(lease string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releaseReservationLocked(lease)
}

// releaseReservationLocked is releaseReservation for callers already holding
// m.mu - the registration paths, which must drop the reservation in the same
// critical section that adds the server, so there is no window where neither
// the lease nor the server owns the port.
func (m *Manager) releaseReservationLocked(lease string) {
	l, ok := m.reservedByWho[lease]
	if !ok {
		return
	}
	for _, p := range l.ports {
		// Never release a port a newer lease has since claimed.
		if m.reservedPorts[p] == lease {
			delete(m.reservedPorts, p)
		}
	}
	delete(m.reservedByWho, lease)
}

// releasePort releases the lease that currently owns this port. Kept for the
// paths that wake up knowing only a port number; new code should hold the
// lease ID returned by claimPortBindings.
func (m *Manager) releasePort(port int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease := m.reservedPorts[port]
	if lease == "" {
		return
	}
	m.releaseReservationLocked(lease)
}

func (m *Manager) portOwner(port int) *Server {
	for _, s := range m.List() {
		if s.Port == port {
			return s
		}
	}
	return nil
}

func (m *Manager) NextFreePort(hint int) int {
	if hint == 0 {
		hint = 25565
	}
	if hint < 1 {
		hint = 1
	}
	var occupied []portBinding
	for _, s := range m.List() {
		occupied = append(occupied, serverBindings(s)...)
	}
	// Reservations count as used. A copy import runs for minutes before its
	// server is registered, and suggesting the port it is already holding sends
	// the operator straight into the collision the reservation exists to stop.
	m.mu.RLock()
	reserved := make(map[int]string, len(m.reservedPorts))
	for p, who := range m.reservedPorts {
		reserved[p] = who
	}
	m.mu.RUnlock()
	// Capped at 65535 and exhausted honestly: the old loop stopped after 400
	// candidates and then returned the ORIGINAL hint - recommending a port it
	// had just watched be occupied. Zero means "no suggestion"; callers that
	// need a port treat it as a refusal.
	for p := hint; p <= 65535; p++ {
		if bindingConflict(occupied, []portBinding{{p, "tcp"}, {p, "udp"}}) {
			continue
		}
		if _, taken := reserved[p]; taken {
			continue
		}
		return p
	}
	return 0
}

// ------------------------------------------------------------- lifecycle

// dockerReachable and dockerImageLocal are the docker preflight Start runs.
// Vars rather than direct calls so a test can stand in for a daemon that never
// answers - which is the condition the lock scoping below exists to survive.
var (
	dockerReachable  = dockerAvailable
	dockerImageLocal = imagePresent
)

func (m *Manager) Start(id string) error { return m.startExpected(id, 0) }
func (m *Manager) startExpected(id string, expected uint64) error {
	done, err := m.beginWork()
	if err != nil {
		return err
	}
	defer done()
	if err := m.ctx.Err(); err != nil {
		return err
	}
	s := m.Get(id)
	if s == nil {
		return fmt.Errorf("no such server")
	}

	if expected == 0 {
		generation, err := m.persistIntent(s, true)
		if err != nil {
			return err
		}
		expected = generation
	}
	// The preflight runs before the lifecycle lock is taken, deliberately: it
	// shells out to the docker daemon up to three times and reads no panel
	// state at all. See the note on Manager.lifecycle for what holding the lock
	// across it did to every other server on the host.
	if s.Runtime == RuntimeDocker {
		if !dockerReachable() {
			return fmt.Errorf("docker is not reachable")
		}
		if !dockerImageLocal(s.Image) {
			m.pullImage(s)
		}
	}

	// The filesystem gate makes Start a transaction against backup/restore:
	// a backup that observed this server stopped would otherwise archive a
	// tree the container is writing into, and a restore could swap files
	// under a game that just launched. Lock order is fsMu -> lifecycle
	// (claimStart), the order Delete and the backup paths use too.
	s.fsMu.Lock()
	defer s.fsMu.Unlock()

	if err := m.requireRegistered(s); err != nil {
		return err
	}
	if expected != 0 {
		s.mu.Lock()
		stale := s.IntentGeneration != expected
		s.mu.Unlock()
		if stale {
			return fmt.Errorf("lifecycle intent was superseded")
		}
	}
	if err := m.claimStart(s, expected); err != nil {
		return err
	}

	m.panelLine(s, "info", fmt.Sprintf("Starting %s (%s runtime) on port %d.", s.Name, s.Runtime, s.Port))

	emit := func(l Line) { m.emit(s, l) }
	if err := m.runnerFor(s).Start(s, emit); err != nil {
		m.fail(s, 1, err.Error())
		return err
	}
	return nil
}

// claimStart takes a server from "may start" to "starting" as one step, and is
// the whole of what the lifecycle lock protects. The flip to StatusStarting is
// the commit: Delete refuses a starting server and so does a second Start, so
// everything Start does afterwards is safe with the lock already released.
func (m *Manager) claimStart(s *Server, expected ...uint64) error {
	port, hasGeyser, err := detectGeyser(m.serverDir(s))
	if err != nil {
		return err
	}
	var dynamic []portBinding
	if hasGeyser {
		dynamic = []portBinding{{port, "udp"}}
	}
	m.lifecycle.Lock()
	defer m.lifecycle.Unlock()
	m.saveMu.Lock()
	defer m.saveMu.Unlock()

	// Looked up again under the lock. The preflight above can take minutes, and
	// Delete may have committed while it ran.
	if m.Get(s.ID) == nil {
		return fmt.Errorf("no such server")
	}
	switch s.State() {
	case StatusRunning, StatusStarting:
		return fmt.Errorf("already running")
	case StatusStopping:
		return fmt.Errorf("still stopping")
	}

	if m.circuitOpen(s) {
		return fmt.Errorf("this server failed %d times in a row; clear the failure count before starting it again",
			maxRestarts)
	}
	// Runtime-derived bindings (Geyser's Bedrock UDP port and anything else
	// the launch path discovers in the server tree) join the ledger here,
	// from pure state, so the conflict check below sees them without any IO
	// under the manager lock.
	s.mu.Lock()
	s.BindPort = s.Port
	s.Readiness = "pending"
	s.DynamicBindings = dynamic
	s.launchBindingsResolved = true
	s.mu.Unlock()

	// The port is checked at create time, but server.properties can be edited
	// by hand. Catching it here beats letting Docker fail the bind. Compared
	// at full binding-set level: spans and fixed extras collide here exactly
	// like they do at admission.
	mine := serverBindings(s)
	for _, other := range m.List() {
		if other.ID == s.ID {
			continue
		}
		if !bindingConflict(serverBindings(other), mine) {
			continue
		}
		if st := other.State(); st == StatusRunning || st == StatusStarting {
			return fmt.Errorf("port %d is already in use by %q (spans and fixed ports included)", s.Port, other.Name)
		}
	}

	s.mu.Lock()
	if len(expected) > 0 && expected[0] != 0 && s.IntentGeneration != expected[0] {
		s.mu.Unlock()
		return fmt.Errorf("lifecycle intent was superseded")
	}
	oldPending, oldStarted, oldStatus := s.PendingRestart, s.StartedAt, s.Status
	oldDesired, oldGeneration := s.DesiredRunning, s.IntentGeneration
	s.PendingRestart = nil
	desired := true
	s.DesiredRunning = &desired
	if len(expected) == 0 {
		s.IntentGeneration++
	}
	s.StartedAt = time.Now()
	s.Status = StatusStarting
	s.mu.Unlock()
	if err := m.saveHeld(); err != nil {
		s.mu.Lock()
		s.PendingRestart = oldPending
		s.StartedAt = oldStarted
		s.Status = oldStatus
		s.DesiredRunning = oldDesired
		s.IntentGeneration = oldGeneration
		s.BindPort = 0
		s.DynamicBindings = nil
		s.launchBindingsResolved = false
		s.mu.Unlock()
		return fmt.Errorf("could not persist start claim: %w", err)
	}
	m.broadcastEvent("server.status", s.ID)
	m.hub.PublishRaw(s.ID, map[string]any{"t": "status", "server": s.Snapshot()})
	return nil
}

func (m *Manager) Stop(id string) error { return m.stopIntent(id, true) }
func (m *Manager) stopIntent(id string, updateIntent bool) error {
	done, err := m.beginWork()
	if err != nil {
		return err
	}
	transferred := false
	defer func() {
		if !transferred {
			done()
		}
	}()
	s := m.Get(id)
	if s == nil {
		return fmt.Errorf("no such server")
	}
	if updateIntent {
		if _, err := m.persistIntent(s, false); err != nil {
			return err
		}
	}
	if st := s.State(); st == StatusStopped || st == StatusFailed {
		return fmt.Errorf("not running")
	}
	// A stop is a filesystem transaction: the game's shutdown save writes
	// the tree, which must not land inside a backup or clone's exclusive
	// window (the save-on resume would reintroduce writes mid-archive). The
	// gate is held for the whole stop and released by the worker.
	s.fsMu.Lock()
	// Re-checked under the gate: a queued second Stop waited here while the
	// first finished, and would otherwise flip the already-stopped server
	// back to stopping and fail against a gone container.
	if st := s.State(); st == StatusStopped || st == StatusFailed {
		s.fsMu.Unlock()
		return nil
	}
	m.setStatus(s, StatusStopping, 0, "")
	m.panelLine(s, "info", "Stopping the server gracefully.")

	transferred = true
	go func() {
		defer done()
		defer recoverPanic("stop worker for " + s.ID)
		defer s.fsMu.Unlock()
		if err := m.runnerFor(s).Stop(s); err != nil {
			// The runner only cancels its watchers on success, so a container
			// that refused to stop is still supervised. Saying "stopping"
			// forever for a live server is a lie; report what is true.
			// R35: an UNKNOWN docker state is not evidence of anything - the
			// watchers stay attached and resolve the truth when the daemon
			// answers again, so the state is left for supervision rather than
			// guessed into "failed" (which would clear the live bindings of a
			// container that may still be up).
			m.panelLine(s, "error", "Stop failed: "+err.Error())
			switch {
			case s.Runtime != RuntimeDocker:
				m.setStatus(s, StatusFailed, 1, err.Error())
			default:
				switch containerState(s.ID) {
				case ContainerRunning:
					m.setStatus(s, StatusRunning, 0, "")
				case ContainerMissing, ContainerStopped:
					m.setStatus(s, StatusFailed, 1, err.Error())
				default:
					m.panelLine(s, "warn", "Docker could not be asked whether the container is still up; supervision will resolve the state when the daemon answers.")
				}
			}
			return
		}
		if s.Runtime == RuntimeSim {
			time.Sleep(700 * time.Millisecond)
			m.stopped(s)
		}
	}()
	return nil
}

func (m *Manager) Kill(id string) error {
	done, err := m.beginWork()
	if err != nil {
		return err
	}
	transferred := false
	defer func() {
		if !transferred {
			done()
		}
	}()
	s := m.Get(id)
	if s == nil {
		return fmt.Errorf("no such server")
	}
	if _, err := m.persistIntent(s, false); err != nil {
		return err
	}
	m.panelLine(s, "warn", "Kill requested - the process is being terminated without a clean shutdown. Unsaved chunks are lost.")
	transferred = true
	go func() {
		defer done()
		defer recoverPanic("kill worker for " + s.ID)
		if err := m.runnerFor(s).Kill(s); err != nil {
			m.panelLine(s, "error", "Kill failed: "+err.Error())
			// R35: same rule as Stop - only a POSITIVE daemon answer moves the
			// state; unknown leaves it to the still-attached watchers.
			switch {
			case s.Runtime != RuntimeDocker:
				m.fail(s, 137, "killed")
			default:
				switch containerState(s.ID) {
				case ContainerRunning:
					m.setStatus(s, StatusRunning, 0, "")
				case ContainerMissing, ContainerStopped:
					m.fail(s, 137, "killed")
				default:
					m.panelLine(s, "warn", "Docker could not be asked whether the container is still up; supervision will resolve the state when the daemon answers.")
				}
			}
			return
		}
		if s.Runtime == RuntimeSim {
			time.Sleep(200 * time.Millisecond)
			m.fail(s, 137, "killed")
		}
	}()
	return nil
}

// restartStopWait bounds how long a restart waits for the stop to land. A
// graceful `docker stop -t 45` can take the better part of a minute under load,
// so the bound is generous - but it has to exist, or a server that never
// finishes stopping leaves this poller running for the life of the process. A
// var rather than a const so the give-up path is reachable in a test.
var restartStopWait = 3 * time.Minute

func (m *Manager) Restart(id string) error {
	s := m.Get(id)
	if s == nil {
		return fmt.Errorf("no such server")
	}
	if st := s.State(); st == StatusStopped || st == StatusFailed {
		return m.Start(id)
	}
	generation, err := m.persistIntent(s, true)
	if err != nil {
		return err
	}
	m.panelLine(s, "info", "Restart requested.")
	if !m.own(func() {
		defer recoverPanic("restart worker for " + s.ID)
		if err := m.stopIntent(id, false); err != nil {
			return
		}
		// Start refuses a server that is still stopping, so waiting a fixed
		// time and then starting anyway turns a slow stop into a silent
		// stop-only: the operator's restart is accepted, logged nowhere they
		// can see, and never happens. Wait for the stop to actually land, and
		// say so on the console if it never does.
		deadline := time.Now().Add(restartStopWait)
		for {
			cur := m.Get(id)
			if cur == nil {
				return // deleted while it was stopping
			}
			if st := cur.State(); st == StatusStopped || st == StatusFailed {
				break
			}
			if time.Now().After(deadline) {
				m.panelLine(s, "error", "Restart abandoned: the server never finished stopping.")
				log.Printf("restart %s: never reached a stopped state", id)
				return
			}
			if waitContext(m.ctx, 500*time.Millisecond) != nil {
				return
			}
		}
		if waitContext(m.ctx, 400*time.Millisecond) != nil {
			return
		}
		if err := m.startExpected(id, generation); err != nil {
			m.panelLine(s, "error", "Restart failed: "+err.Error())
			log.Printf("restart %s: %v", id, err)
		}
	}) {
		return context.Canceled
	}
	return nil
}

func (m *Manager) Send(id, cmd, mode, actor string) error {
	if err := m.ctx.Err(); err != nil {
		return err
	}
	s := m.Get(id)
	if s == nil {
		return fmt.Errorf("no such server")
	}
	if s.State() != StatusRunning {
		return fmt.Errorf("server is not running")
	}
	// R28 (audit pass 7): external console input is another way to mutate the
	// world, and the backup filesystem gate only coordinated panel file
	// writes - a `save-on` or `stop` typed into the console (or sent by the
	// scheduler or an MCP token) could land mid-archive and break the
	// quiesce the archive depends on. Refused busy rather than queued: the
	// snapshot adapter's own save commands go to the runner directly and
	// never pass through here, so they are unaffected.
	if !s.fsMu.TryRLock() {
		return fmt.Errorf("console commands are temporarily blocked: a backup, restore or lifecycle operation owns this server's window; try again when it finishes")
	}
	defer s.fsMu.RUnlock()
	if mode != "say" && (consoleVerb(cmd) == "stop" || consoleVerb(cmd) == "end") {
		if _, err := m.persistIntent(s, false); err != nil {
			return err
		}
	}
	line := cmd
	if mode == "say" {
		line = "say " + cmd
	}
	// Echo the command into the stream attributed to whoever ran it. This is
	// also what the audit log wants, so the actor travels with the command.
	m.emit(s, Line{Level: "info", Source: "command", Text: fmt.Sprintf("%s > %s", actor, cmd)})

	// A docker server answers over RCON, and that answer was being thrown away:
	// the runner captured it and used it only to build an error message. So
	// `list` on a real server echoed the command and printed nothing, while the
	// same command against the simulator printed its reply - a difference an
	// operator reads as a broken server, not as a missing feature.
	//
	// Only commands a person or a task ran. Internal quiescing calls
	// (save-off/save-all around a backup) go direct to the runner and stay
	// quiet, which is why this lives here rather than inside Send.
	if dr, ok := m.runnerFor(s).(*dockerRunner); ok {
		out, err := dr.query(s, line)
		if err != nil {
			return err
		}
		for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if strings.TrimSpace(l) == "" {
				continue
			}
			m.emit(s, Line{Level: classify(l), Source: "server", Text: l})
		}
		return nil
	}
	return m.runnerFor(s).Send(s, line)
}

// ---------------------------------------------------------- state changes

func (m *Manager) setStatus(s *Server, status string, code int, reason string) {
	s.mu.Lock()
	changed := s.Status != status
	s.Status = status
	if status == StatusRunning && s.StartedAt.IsZero() {
		s.StartedAt = time.Now()
	}
	if status == StatusFailed {
		s.ExitCode = code
		s.ExitReason = reason
	}
	s.mu.Unlock()

	if changed {
		_ = m.Save()
		m.broadcastEvent("server.status", s.ID)
		m.hub.PublishRaw(s.ID, map[string]any{"t": "status", "server": s.Snapshot()})
	}
}

func (m *Manager) stopped(s *Server) {
	s.mu.Lock()
	s.players = nil
	s.cpuPct = 0
	s.memMB = 0
	proc := s.proc
	s.proc = nil
	// The container is gone: its created-with port and dynamic bindings no
	// longer occupy anything.
	s.BindPort = 0
	s.DynamicBindings = nil
	s.mu.Unlock()
	// Dropping the handle is not the same as cancelling the runner: the
	// simulator's goroutine only ends when its context does, and until then it
	// keeps rewriting cpu/memory and emitting console lines for a server the
	// panel is showing as stopped.
	if proc != nil {
		proc.stop()
	}
	m.panelLine(s, "info", "Server stopped.")
	m.setStatus(s, StatusStopped, 0, "")
	m.pushPlayers(s)
}

// maxRestarts is how many failures inside failWindow open the breaker. A
// server that dies instantly and is restarted forever pins a core and floods
// the console; PLAN.md §8 calls for a breaker and this is it.
const (
	maxRestarts = 5
	failWindow  = 10 * time.Minute
)

// circuitOpen reports whether a server has failed too often, too fast.
func (m *Manager) circuitOpen(s *Server) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Restarts >= maxRestarts && time.Since(s.FirstFailure) < failWindow
}

// ClearFailures closes the breaker. Without a way back a crash-looping server
// would be permanently unstartable, which is worse than the loop.
func (m *Manager) ClearFailures(s *Server, actor string) {
	s.mu.Lock()
	s.Restarts = 0
	s.FirstFailure = time.Time{}
	s.mu.Unlock()
	_ = m.Save()
	m.audit(actor, "server.clear_failures", s.ID, "")
	m.broadcastEvent("server.updated", s.ID)
}

func (m *Manager) fail(s *Server, code int, reason string) {
	s.mu.Lock()
	s.players = nil
	s.cpuPct = 0
	s.memMB = 0
	proc := s.proc
	s.proc = nil
	s.BindPort = 0
	s.DynamicBindings = nil
	s.Restarts++
	if s.FirstFailure.IsZero() || time.Since(s.FirstFailure) > failWindow {
		s.FirstFailure = time.Now()
		s.Restarts = 1
	}
	tripped := s.Restarts >= maxRestarts
	s.mu.Unlock()

	// Same reason as stopped, and more visible here: the `crash` command reaches
	// this path with the simulator still running, so a "failed" server would go
	// on reporting live CPU, memory and console output.
	if proc != nil {
		proc.stop()
	}

	m.panelLine(s, "error", fmt.Sprintf("Server exited %d (%s).", code, reason))
	if tripped {
		m.panelLine(s, "error", fmt.Sprintf(
			"Stopped trying: %d failures in under %s. Fix the cause, then clear the failure count to start it again.",
			maxRestarts, failWindow))
		m.audit("system", "server.circuit_open", s.ID, reason)
	}
	m.setStatus(s, StatusFailed, code, reason)
	m.pushPlayers(s)
}

// processExited is the docker path's terminal handler.
func (m *Manager) processExited(s *Server, err error) {
	if s.State() == StatusStopping {
		m.stopped(s)
		return
	}
	// Exiting while still starting is a failed start even on exit 0: the game
	// can refuse a bad world, print the reason and quit cleanly.
	if err == nil && s.State() == StatusStarting {
		m.fail(s, 0, "exited during startup - see the console for the reason")
		return
	}
	code, reason := 0, "exited"
	if err != nil {
		code, reason = 1, err.Error()
		if ee, ok := err.(interface{ ExitCode() int }); ok {
			code = ee.ExitCode()
		}
		if code == 137 && containerOOMKilled(s.ID) {
			// Only the daemon's own flag distinguishes an OOM kill from any
			// other SIGKILL.
			reason = "OOM"
		}
		m.fail(s, code, reason)
		return
	}
	m.stopped(s)
}

func (m *Manager) trackPlayer(s *Server, name string, joined bool) {
	s.mu.Lock()
	if joined {
		found := false
		for _, p := range s.players {
			if p.Name == name {
				found = true
			}
		}
		if !found {
			p := Player{Name: name, Source: "log", JoinedAt: time.Now().Unix()}
			if s.Runtime == RuntimeSim {
				p.UUID = fakeUUID(name)
				p.PingMS = 30
				p.Source = "simulation"
			}
			s.players = append(s.players, p)
		}
	} else {
		for i, p := range s.players {
			if p.Name == name {
				s.players = append(s.players[:i], s.players[i+1:]...)
				break
			}
		}
	}
	s.mu.Unlock()
	m.pushPlayers(s)
}

func (m *Manager) pushPlayers(s *Server) {
	s.mu.Lock()
	players := make([]Player, len(s.players))
	copy(players, s.players)
	max := s.MaxPlayers
	s.mu.Unlock()
	m.hub.PublishRaw(s.ID, map[string]any{
		"t": "players", "players": players, "max": max,
	})
}

// emit sends a game line into the room.
func (m *Manager) emit(s *Server, l Line) {
	if l.Source == "ready" {
		l.Source = "server"
		l.Level = "ok"
	}
	m.hub.Publish(s.ID, l)
}

// panelLine injects a line the panel itself authored. Tagged so agent output is
// never confused with ours.
func (m *Manager) panelLine(s *Server, level, text string) {
	m.hub.Publish(s.ID, Line{Level: level, Source: "panel", Text: text})
}

// ---------------------------------------------------------------- events

// maxSubscribers bounds the SSE fan-out. Every subscriber costs a goroutine, a
// socket, a ticker and a 64-slot buffer held for as long as the client keeps
// the stream open, and nothing counted them: anyone who could reach /api/events
// could open them until the process ran out of memory or file descriptors.
//
// The ceiling is set where no real panel can reach it. A browser opens one
// stream per tab and will not hold more than about six connections to one host,
// so this is roughly ten operators' worth of tabs.
const maxSubscribers = 64

func (m *Manager) Subscribe() (chan []byte, error) {
	m.subMu.Lock()
	defer m.subMu.Unlock()
	if len(m.subs) >= maxSubscribers {
		return nil, fmt.Errorf("this panel already has %d event streams open; close a tab and try again", maxSubscribers)
	}
	ch := make(chan []byte, 64)
	m.subs[ch] = struct{}{}
	return ch, nil
}

func (m *Manager) Unsubscribe(ch chan []byte) {
	m.subMu.Lock()
	if _, ok := m.subs[ch]; ok {
		delete(m.subs, ch)
		close(ch)
	}
	m.subMu.Unlock()
}

func (m *Manager) broadcastEvent(kind, id string) {
	payload := mustJSON(map[string]any{"event": kind, "id": id, "servers": m.listSnapshot()})
	m.subMu.Lock()
	for ch := range m.subs {
		select {
		case ch <- payload:
		default: // a stalled SSE reader sheds updates rather than blocking state changes
		}
	}
	m.subMu.Unlock()
}

func (m *Manager) listSnapshot() []map[string]any {
	list := m.List()
	out := make([]map[string]any, 0, len(list))
	for _, s := range list {
		snap := s.Snapshot()
		// A real trace on the card, not a decorative squiggle. Thinned to 24
		// points because that is all a 200px sparkline can show.
		snap["spark"] = m.metrics.Series(s.ID, 15*time.Minute, 24)
		// What the server costs on disk - worlds and backups are the reason a
		// game host runs out of space, and it is per-server information the
		// operator cannot get anywhere else in the panel.
		snap["disk_mb"] = m.dirSizeMB(s.ID)
		out = append(out, snap)
	}
	return out
}

// metricsLoop pushes resource samples to the panel on a fixed cadence.
func (m *Manager) metricsLoop() {
	defer recoverPanic("metrics loop")
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-t.C:
		}
		m.sampleHostCPU()
		m.refreshDirSizes()
		if len(m.List()) == 0 {
			continue
		}
		m.broadcastEvent("metrics", "")
		for _, s := range m.List() {
			if s.State() == StatusRunning {
				m.hub.PublishRaw(s.ID, map[string]any{"t": "status", "server": s.Snapshot()})
			}
		}
	}
}

// Host reports the machine's allocation ledger. Allocated, not used: the
// overcommit check is about the sum of limits.
// sampleHostCPU turns two cumulative readings into a percentage. The first
// tick after start has nothing to compare against and reports nothing rather
// than a number derived from boot-time totals.
func (m *Manager) sampleHostCPU() {
	cur, ok := readCPUSample()
	if !ok {
		return
	}
	m.usageMu.Lock()
	prev := m.lastCPU
	m.lastCPU = cur
	if usage, ok := cpuUsagePercent(prev, cur); ok {
		m.hostCPU = usage
		m.hostCPUAt = time.Now()
	}
	m.usageMu.Unlock()
}

// checkDiskSpace refuses a create the disk cannot physically hold.
//
// Disk gets different treatment from memory and CPU on purpose. Those are caps
// on a shared, reclaimable resource, which is why the dashboard reports usage
// rather than commitment - 22 vCPU allocated on a 4 vCPU box is normal and
// reporting it as a crisis was a bug. Disk is not reclaimable: a world that
// grows into its allowance keeps it, and running out is not slowness, it is
// every server on the host writing into a full filesystem at once.
//
// But the refusal is on free space, not on commitment. Commitment is the sum
// of template defaults, which is a number nobody chose: the deployed host has
// 87 GB committed against 99 GB while using 25 GB, so a commitment rule would
// refuse a 15 GB Forge server with 74 GB genuinely free. Refuse what cannot
// work; warn about what is merely promised - the host payload already carries
// that sum as disk.allocated_gb, and the create wizard warns from it.
//
// Nothing enforces the per-server figure at the filesystem layer. That wants
// XFS project quotas, and this host is ext4 inside an LXC, where they do not
// exist - so the panel promises only what it can keep: it will not hand out
// space the disk does not have, and it shows what each server uses against
// what it was given.
func (m *Manager) checkDiskSpace(wantGB int) error {
	if wantGB <= 0 || hostDiskGB <= 0 {
		return nil
	}
	free := hostDiskGB - diskUsedGB(m.dataDir)
	if wantGB > free {
		return fmt.Errorf(
			"this asks for %d GB and the host has %d GB free of %d GB; "+
				"delete a backup or an unused server first",
			wantGB, free, hostDiskGB)
	}
	return nil
}

// dirSizeMB is the on-disk size of a server's directory, refreshed on a slow
// ticker. Walking a multi-gigabyte world on every dashboard render would make
// the panel the most expensive thing on the host.
func (m *Manager) dirSizeMB(id string) int64 {
	m.usageMu.RLock()
	v := m.dirSizes[id]
	m.usageMu.RUnlock()
	return v
}

const dirSizeInterval = 2 * time.Minute

// refreshDirSizes walks every server directory. Called from the metrics loop,
// rate-limited by dirWalked.
func (m *Manager) refreshDirSizes() {
	m.usageMu.RLock()
	fresh := time.Since(m.dirWalked) < dirSizeInterval
	m.usageMu.RUnlock()
	if fresh {
		return
	}
	m.usageMu.Lock()
	m.dirWalked = time.Now()
	m.usageMu.Unlock()

	sizes := map[string]int64{}
	for _, s := range m.List() {
		var total int64
		root := m.serverDir(s)
		_ = filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
			if m.ctx.Err() != nil {
				return filepath.SkipAll
			}
			if err != nil {
				return nil // an unreadable corner should not abandon the total
			}
			if !info.IsDir() {
				total += info.Size()
			}
			return nil
		})
		sizes[s.ID] = total / (1 << 20)
	}
	m.usageMu.Lock()
	m.dirSizes = sizes
	m.usageMu.Unlock()
}

func (m *Manager) Host() map[string]any {
	var allocCPU float64
	var allocMem, disk int
	running := 0
	for _, s := range m.List() {
		// Limits are written under s.mu (SetResources, restore, reloadProps);
		// summing them bare raced those writes.
		s.mu.Lock()
		allocCPU += s.CPU
		allocMem += s.MemoryMB
		disk += s.DiskGB
		st := s.Status
		s.mu.Unlock()
		if st == StatusRunning {
			running++
		}
	}
	// Usage and commitment are different questions and were being conflated.
	// Summing every server's limit answers "if everything ran at once", which
	// on a host deliberately overcommitted (limits are caps, not reservations)
	// reads as a crisis - 22 vCPU allocated on a 4 vCPU box, next to "5 of 8
	// running". What an operator actually watches is what is in use now.
	m.usageMu.RLock()
	cpuPct := m.hostCPU
	cpuAt := m.hostCPUAt
	m.usageMu.RUnlock()

	var players, usedMem int
	for _, s := range m.List() {
		if s.State() != StatusRunning {
			continue
		}
		snap := s.Snapshot()
		if mem, ok := snap["memory"].(map[string]any); ok {
			if u, ok := mem["used_mb"].(int); ok {
				usedMem += u
			}
		}
		if p, ok := snap["players"].(map[string]any); ok {
			if o, ok := p["online"].(int); ok {
				players += o
			}
		}
	}

	memoryUsage := memoryUsageView()
	return map[string]any{
		"cpu": map[string]any{
			"allocated_vcpu": allocCPU, "total_vcpu": hostCPUs,
			"used_percent": nullableCPU(cpuPct, cpuAt),
			"sampled_at":   cpuAt, "scope": "panel_host", "source": "platform_cpu_counters", "stale": cpuAt.IsZero() || time.Since(cpuAt) > 30*time.Second,
		},
		"memory": map[string]any{
			"allocated_mb": allocMem, "total_mb": hostMemMB,
			"used_mb": memoryUsage["used_mb"], "servers_mb": usedMem,
			"usage": memoryUsage, "capacity_scope": "panel_process_limit",
		},
		"disk": map[string]any{
			"allocated_gb": disk, "total_gb": hostDiskGB,
			"used_gb": diskUsedGB(m.dataDir),
		},
		"players": players,
		"servers": len(m.List()), "running": running,
		"docker":           dockerAvailable(),
		"public_game_host": m.publicGameHost,
		"capacity_scope":   "panel_host",
		"docker_capacity":  daemonCapacityView(),
		"agent":            map[string]any{"version": agentVersion, "healthy": !storageUncertain.Load(), "storage_uncertain": storageUncertain.Load()},
		"audit":            m.auth.AuditHealth(),
	}
}

// SettingsView returns the schema joined to current values, grouped for the UI.
func (m *Manager) SettingsView(s *Server) []map[string]any {
	groups := []string{"Gameplay", "World", "Network"}
	byGroup := map[string][]map[string]any{}

	// Copied under the lock, like Snapshot does: ApplySettings and reloadProps
	// write this map, and a bare read is a fatal concurrent map access.
	s.mu.Lock()
	props := make(map[string]string, len(s.Props))
	for k, v := range s.Props {
		props[k] = v
	}
	s.mu.Unlock()

	for _, meta := range propSchema {
		v, ok := props[meta.Key]
		if !ok {
			continue
		}
		byGroup[meta.Group] = append(byGroup[meta.Group], map[string]any{
			"key": meta.Key, "label": meta.Label, "help": meta.Help,
			"type": meta.Type, "options": meta.Options, "unit": meta.Unit,
			"applies": meta.Applies, "owner": meta.Owner, "value": v,
		})
	}

	out := make([]map[string]any, 0, len(groups))
	for _, g := range groups {
		if len(byGroup[g]) > 0 {
			out = append(out, map[string]any{"group": g, "keys": byGroup[g]})
		}
	}
	return out
}

// changeServerPort moves a server to a new port as one atomic manager-level
// operation: the old check ran portOwner outside every lock and knew nothing
// about reservedPorts, so two concurrent settings edits could both observe a
// free port and both commit it, and a port an import was already holding could
// be handed to an existing server underneath it.
//
// Lock order is m.mu -> s.mu, the same order claimStart and Save already use;
// nothing acquires m.mu while holding an s.mu, so this cannot deadlock.
func (m *Manager) changeServerPort(s *Server, port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("port %d is out of range", port)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// The candidate is THIS server's full geometry (span + extras) with the
	// new base - a port move relocates the whole binding set.
	protos, span, extras := func() ([]string, int, []string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.Protocols, s.PortSpan, s.ExtraPorts
	}()
	candidate, err := candidateBindings(port, protos, span, extras)
	if err != nil {
		return err
	}
	for _, id := range m.order {
		other, ok := m.servers[id]
		if !ok || other.ID == s.ID {
			continue
		}
		if bindingConflict(serverBindings(other), candidate) {
			other.mu.Lock()
			name := other.Name
			other.mu.Unlock()
			return fmt.Errorf("port %d is already used by %q", port, name)
		}
	}
	for _, b := range candidate {
		if holder, ok := m.reservedPorts[b.port]; ok {
			return fmt.Errorf("port %d is reserved by %q (an import or create in progress)", b.port, holder)
		}
	}

	s.mu.Lock()
	s.Port = port
	s.Props["server-port"] = itoa(port)
	s.mu.Unlock()
	return nil
}

// ApplySettings writes changes and reports which need a restart.
func (m *Manager) ApplySettings(s *Server, changes map[string]string) ([]string, error) {
	s.fsMu.RLock()
	defer s.fsMu.RUnlock()
	s.editMu.Lock()
	defer s.editMu.Unlock()
	return m.applySettingsHeld(s, changes)
}
func (m *Manager) applySettingsHeld(s *Server, changes map[string]string) ([]string, error) {
	var needRestart []string

	// Validate before taking the lock: a rejected change must not have
	// half-applied.
	newPort := 0
	for k, v := range changes {
		meta := propMetaFor(k)
		if meta == nil {
			return nil, fmt.Errorf("unknown setting %q", k)
		}
		if k == "server-port" {
			p := atoi(v)
			if p < 1 || p > 65535 {
				return nil, fmt.Errorf("port %s is out of range", v)
			}
			newPort = p
		}
	}

	// The whole settings mutation is a filesystem read section: without it,
	// a settings change could interleave with Start's fsMu window and hand
	// the container a memory/CPU/port configuration that no longer matches
	// what was just persisted. The port move happens INSIDE it - outside,
	// Start could read the old port for -p and the new one for SERVER_PORT.

	// Serialized against the other cooperating configuration writers (file
	// edits, plugin publication) for the same reason WriteFile takes it.

	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	if err := m.requireRegistered(s); err != nil {
		return nil, err
	}
	// R24 (audit pass 7): the pre-edit values are captured BEFORE the port
	// moves. changeServerPort writes the new port into s.Props, so the
	// restart comparison below used to see the port as already-unchanged and
	// a live port edit never raised its restart flag. The prior pending list
	// is captured for the same reason: it was REPLACED by this edit's keys,
	// so an unrelated or no-op edit silently cleared a real "memory change
	// waiting on restart" warning.
	s.mu.Lock()
	oldProps := make(map[string]string, len(s.Props))
	for k, v := range s.Props {
		oldProps[k] = v
	}
	oldPort, oldMax := s.Port, s.MaxPlayers
	priorPending := append([]string(nil), s.PendingRestart...)
	s.mu.Unlock()

	releaseOld := func() {}
	if newPort > 0 && newPort != oldPort {
		lease, err := randomHex(16)
		if err != nil {
			return nil, err
		}
		oldBindings := serverBindings(s)
		m.mu.Lock()
		m.reservedByWho[lease] = &portLease{label: s.Name, ports: portsOf(oldBindings)}
		for _, b := range oldBindings {
			m.reservedPorts[b.port] = lease
		}
		m.mu.Unlock()
		releaseOld = func() { m.releaseReservation(lease) }
	}
	defer releaseOld()
	rollback := func(cause error) ([]string, error) {
		s.mu.Lock()
		s.Port, s.MaxPlayers, s.Props, s.PendingRestart = oldPort, oldMax, oldProps, priorPending
		s.mu.Unlock()
		if err := m.writePropsHeld(s); err != nil {
			m.markRecoveryHeld(s, "settings rollback could not restore properties")
			return nil, errors.Join(cause, err)
		}
		if err := m.saveHeld(); err != nil {
			m.markRecoveryHeld(s, "settings rollback could not persist model")
			return nil, errors.Join(cause, err)
		}
		return nil, cause
	}

	// The port moves first and atomically. If it is taken, the whole request
	// is refused before any other setting has been applied.
	if newPort > 0 {
		if err := m.changeServerPort(s, newPort); err != nil {
			return nil, err
		}
	}

	// Everything that touches s.Props happens under the lock. reloadProps
	// writes the same map from the file-manager path, and Go aborts the whole
	// process on a concurrent map read/write - it is not a recoverable panic.
	// Read under the gate and AFTER any wait: `starting` counts too - the
	// container already exists with the old inputs, and a stale snapshot
	// taken before waiting reported "applied" for a change that cannot be.
	running := func() bool {
		st := s.State()
		return st == StatusRunning || st == StatusStarting
	}()

	// The port itself only needs a restart when the container is live on the
	// old one; a stopped server's next start uses the new port anyway.
	if newPort > 0 && running && oldProps["server-port"] != itoa(newPort) {
		if meta := propMetaFor("server-port"); meta != nil {
			needRestart = append(needRestart, meta.Label)
		}
	}

	s.mu.Lock()
	for k, v := range changes {
		if oldProps[k] != v && propMetaFor(k).Applies == "next_restart" && running {
			needRestart = append(needRestart, propMetaFor(k).Label)
		}
		s.Props[k] = v
	}
	if newMax := atoi(changes["max-players"]); newMax > 0 {
		s.MaxPlayers = newMax
	}
	// Merged with what was already pending, never replaced: the list is
	// "everything waiting on a restart", and an unrelated edit arriving
	// between two changes must not clear the first one's warning.
	for _, prior := range priorPending {
		if !contains(needRestart, prior) {
			needRestart = append(needRestart, prior)
		}
	}
	sort.Strings(needRestart)
	s.PendingRestart = needRestart
	s.mu.Unlock()

	if err := m.writePropsHeld(s); err != nil {
		return rollback(err)
	}
	if err := m.saveHeld(); err != nil {
		return rollback(err)
	}
	m.broadcastEvent("server.updated", s.ID)

	if len(changes) > 0 && running {
		m.panelLine(s, "info", fmt.Sprintf("%d setting(s) saved from the panel.", len(changes)))
	}
	return needRestart, nil
}

// audit records a mutating action. Append-only, capped, persisted.
func (m *Manager) audit(actor, action, target, detail string) {
	if m.auth == nil {
		return
	}
	m.auth.Append(AuditEntry{
		TS: time.Now().Unix(), Actor: actor, Action: action,
		Target: target, Detail: detail,
	})
}

func runCmd(name string, args ...string) error {
	return execCommand(name, args...)
}

// pullImage fetches an image the host does not have, reporting progress into
// the server's own console.
//
// It used to background a `docker pull` and immediately run `docker run`, which
// pulls the same image itself when it is missing. Two pulls of the same image
// at once, neither of them visible: the console said "Pulling it now - this can
// take several minutes" and then printed nothing at all until the game booted.
// On a small image that is a few seconds; on CS2, which downloads its game
// through SteamCMD, it is long enough that the only honest reading of the panel
// is that it has hung. The first thing a new operator does is create a server,
// so this silence is the product's first impression.
//
// Synchronous and streamed. It is not slower - `docker run` was already waiting
// for exactly this - it is the same wait with the progress shown. Failures are
// logged rather than returned: docker run makes its own attempt, and its error
// is the one worth surfacing because it knows whether the container started.
func (m *Manager) pullImage(s *Server) {
	m.panelLine(s, "warn", fmt.Sprintf(
		"Image %s is not on this host yet. Downloading it now - a large game image can take a while, "+
			"and progress appears below.", s.Image))

	ctx, cancel := context.WithTimeout(m.ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "pull", s.Image)
	out, err := cmd.StdoutPipe()
	if err != nil {
		log.Printf("pull %s: %v", s.Image, err)
		return
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		log.Printf("pull %s: %v", s.Image, err)
		return
	}

	// Docker reports each layer on its own line, rewriting them as they
	// progress. Only the milestones are forwarded: the per-layer percentage
	// churn would be hundreds of lines a second into a 500-line ring buffer,
	// which would push the operator's actual server log out of it.
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 8*1024), 256*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "",
			strings.Contains(line, "Downloading"),
			strings.Contains(line, "Extracting"),
			strings.Contains(line, "Waiting"),
			strings.Contains(line, "Verifying"):
			continue
		}
		m.panelLine(s, "info", "docker pull: "+line)
	}
	if err := cmd.Wait(); err != nil {
		log.Printf("pull %s: %v", s.Image, err)
		m.panelLine(s, "warn", "The image download did not complete cleanly; starting anyway, "+
			"which will retry it.")
		return
	}
	m.panelLine(s, "info", "Image downloaded. Starting the server.")
}

func nullableCPU(value float64, at time.Time) any {
	if at.IsZero() || time.Since(at) > 30*time.Second {
		return nil
	}
	return round1(value)
}
func checkFitsRuntime(runtime string, mem int, cpu float64) error {
	if runtime == RuntimeDocker {
		return checkFitsDaemon(runtime, mem, cpu)
	}
	return checkFitsHost(mem, cpu)
}
