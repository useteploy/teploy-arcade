package arcade

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/useteploy/teploy-arcade/internal/backupdest"
)

// Off-site backup routes. Roles follow the existing split: viewers see
// status, operators may run a schedule now and browse what a destination
// holds, admins configure destinations and schedules (they hold credentials
// and decide what gets deleted) and restore.
func (a *API) RoutesOffsite(mux *http.ServeMux) {
	auth := a.mgr.auth
	mux.HandleFunc("GET /api/backup/overview", auth.require(RoleViewer, a.offsiteOverview))
	mux.HandleFunc("GET /api/backup/kinds", auth.require(RoleAdmin, a.offsiteKinds))
	mux.HandleFunc("GET /api/backup/destinations", auth.require(RoleAdmin, a.listDestinations))
	mux.HandleFunc("POST /api/backup/destinations", auth.require(RoleAdmin, a.createDestination))
	mux.HandleFunc("PATCH /api/backup/destinations/{did}", auth.require(RoleAdmin, a.updateDestination))
	mux.HandleFunc("DELETE /api/backup/destinations/{did}", auth.require(RoleAdmin, a.deleteDestination))
	mux.HandleFunc("POST /api/backup/destinations/{did}/test", auth.require(RoleAdmin, a.testDestination))
	mux.HandleFunc("POST /api/backup/destinations/{did}/oauth/start", auth.require(RoleAdmin, a.oauthStart))
	mux.HandleFunc("POST /api/backup/destinations/{did}/oauth/finish", auth.require(RoleAdmin, a.oauthFinish))

	mux.HandleFunc("GET /api/backup/schedules", auth.require(RoleViewer, a.listSchedules))
	mux.HandleFunc("POST /api/backup/schedules", auth.require(RoleAdmin, a.createSchedule))
	mux.HandleFunc("PATCH /api/backup/schedules/{sid}", auth.require(RoleAdmin, a.updateSchedule))
	mux.HandleFunc("DELETE /api/backup/schedules/{sid}", auth.require(RoleAdmin, a.deleteSchedule))
	mux.HandleFunc("POST /api/backup/schedules/{sid}/run", auth.require(RoleOperator, a.runSchedule))

	mux.HandleFunc("GET /api/servers/{id}/offsite", auth.require(RoleViewer, a.serverOffsite))
	mux.HandleFunc("GET /api/servers/{id}/offsite/{did}/backups", auth.require(RoleOperator, a.listRemoteBackups))
	mux.HandleFunc("POST /api/servers/{id}/offsite/{did}/restore", auth.require(RoleAdmin, a.restoreRemoteBackup))
}

func (a *API) offsiteKinds(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"kinds": backupdest.Kinds(), "s3_providers": backupdest.S3Providers})
}

// destinationSummary is the viewer-safe shape: no options, paths or secrets.
func destinationSummary(d *BackupDestination) map[string]any {
	spec, _ := backupdest.Spec(d.Kind)
	return map[string]any{"id": d.ID, "name": d.Name, "kind": d.Kind, "kind_label": spec.Label,
		"encrypt": d.Encrypt, "last_test": d.LastTest, "last_test_err": d.LastTestErr}
}

func (a *API) offsiteOverview(w http.ResponseWriter, r *http.Request) {
	o := a.mgr.offsite
	dests := []map[string]any{}
	for _, d := range o.listDestinations() {
		dests = append(dests, destinationSummary(d))
	}
	now := time.Now()
	schedules := []map[string]any{}
	for _, s := range o.listSchedules() {
		schedules = append(schedules, o.scheduleView(s, now))
	}
	servers := map[string]string{}
	for _, s := range a.mgr.List() {
		servers[s.ID] = s.Name
	}
	writeJSON(w, 200, map[string]any{"destinations": dests, "schedules": schedules, "servers": servers,
		"host_zone": time.Local.String()})
}

func (a *API) listDestinations(w http.ResponseWriter, r *http.Request) {
	out := []map[string]any{}
	for _, d := range a.mgr.offsite.listDestinations() {
		_, secrets, _ := a.mgr.offsite.destination(d.ID)
		out = append(out, destinationView(d, secrets))
	}
	writeJSON(w, 200, map[string]any{"destinations": out})
}

func (a *API) createDestination(w http.ResponseWriter, r *http.Request) {
	var in DestinationInput
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	d, err := a.mgr.CreateDestination(in, actorOf(r))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	_, secrets, _ := a.mgr.offsite.destination(d.ID)
	writeJSON(w, 201, destinationView(d, secrets))
}

func (a *API) updateDestination(w http.ResponseWriter, r *http.Request) {
	var in DestinationInput
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	d, err := a.mgr.UpdateDestination(r.PathValue("did"), in, actorOf(r))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	_, secrets, _ := a.mgr.offsite.destination(d.ID)
	writeJSON(w, 200, destinationView(d, secrets))
}

func (a *API) deleteDestination(w http.ResponseWriter, r *http.Request) {
	if err := a.mgr.DeleteDestination(r.PathValue("did"), actorOf(r)); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *API) testDestination(w http.ResponseWriter, r *http.Request) {
	// A probe against a slow remote can outlast the absolute write deadline.
	clearStreamDeadlines(w)
	out, err := a.mgr.TestDestination(r.Context(), r.PathValue("did"), actorOf(r))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	writeJSON(w, 200, out)
}

func (a *API) oauthStart(w http.ResponseWriter, r *http.Request) {
	start, err := a.mgr.BeginDestinationOAuth(r.PathValue("did"))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, start)
}

func (a *API) oauthFinish(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Pasted string `json:"pasted"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := a.mgr.FinishDestinationOAuth(r.Context(), r.PathValue("did"), body.Pasted, actorOf(r)); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *API) listSchedules(w http.ResponseWriter, r *http.Request) {
	o := a.mgr.offsite
	now := time.Now()
	out := []map[string]any{}
	for _, s := range o.listSchedules() {
		out = append(out, o.scheduleView(s, now))
	}
	writeJSON(w, 200, map[string]any{"schedules": out})
}

func (a *API) createSchedule(w http.ResponseWriter, r *http.Request) {
	var in ScheduleInput
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	s, err := a.mgr.CreateSchedule(in, actorOf(r))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 201, a.mgr.offsite.scheduleView(s, time.Now()))
}

func (a *API) updateSchedule(w http.ResponseWriter, r *http.Request) {
	var in ScheduleInput
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	s, err := a.mgr.UpdateSchedule(r.PathValue("sid"), in, actorOf(r))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, a.mgr.offsite.scheduleView(s, time.Now()))
}

func (a *API) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	if err := a.mgr.DeleteSchedule(r.PathValue("sid"), actorOf(r)); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// runSchedule starts the run and answers at once: a run is minutes to hours
// of archiving and uploading. Progress shows on the schedule's status.
func (a *API) runSchedule(w http.ResponseWriter, r *http.Request) {
	if err := a.mgr.RunScheduleNow(r.PathValue("sid"), actorOf(r)); err != nil {
		code := 400
		if errors.Is(err, errScheduleRunning) {
			code = 409
		}
		writeErr(w, code, err)
		return
	}
	writeJSON(w, 202, map[string]bool{"started": true})
}

// serverOffsite is one server's view: each schedule covering it, with that
// schedule's per-destination status for this server only.
func (a *API) serverOffsite(w http.ResponseWriter, r *http.Request) {
	s := a.server(w, r)
	if s == nil {
		return
	}
	o := a.mgr.offsite
	now := time.Now()
	dests := map[string]map[string]any{}
	for _, d := range o.listDestinations() {
		dests[d.ID] = destinationSummary(d)
	}
	out := []map[string]any{}
	for _, sc := range o.listSchedules() {
		covered := false
		for _, id := range sc.Servers {
			covered = covered || id == s.ID
		}
		if !covered {
			continue
		}
		var status []TargetStatus
		for _, t := range sc.Status {
			if t.Server == s.ID {
				status = append(status, t)
			}
		}
		view := o.scheduleView(sc, now)
		view["status"] = status
		delete(view, "history")
		out = append(out, view)
	}
	writeJSON(w, 200, map[string]any{"schedules": out, "destinations": dests})
}

func (a *API) listRemoteBackups(w http.ResponseWriter, r *http.Request) {
	s := a.server(w, r)
	if s == nil {
		return
	}
	list, err := a.mgr.ListRemoteBackups(r.Context(), s, r.PathValue("did"))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"backups": list})
}

func (a *API) restoreRemoteBackup(w http.ResponseWriter, r *http.Request) {
	s := a.server(w, r)
	if s == nil {
		return
	}
	var body struct {
		Object     string `json:"object"`
		Identity   string `json:"identity"`
		Passphrase string `json:"passphrase"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	clearStreamDeadlines(w)
	destID, actor := r.PathValue("did"), actorOf(r)
	// Decryption material is used for this request and never stored, and is
	// deliberately left out of the operation's request fingerprint.
	work := func(context.Context) error {
		return a.mgr.RestoreFromDestination(s, destID, body.Object, body.Identity, body.Passphrase, actor)
	}
	if wantsAsync(r) {
		job, err := a.mgr.startOperation(s, "restore", actor, r.Header.Get("Idempotency-Key"), "offsite\x00"+destID+"\x00"+body.Object, work)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		w.Header().Set("Location", "/api/servers/"+s.ID+"/operations/"+job.ID)
		writeJSON(w, 202, publicOperation(job))
		return
	}
	if err := work(r.Context()); err != nil {
		writeErr(w, 400, fmt.Errorf("%w", err))
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
