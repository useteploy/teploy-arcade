/* Off-site backups: destinations, backup schedules, their status, and the
 * per-server "Off-site copies" panel on a server's Backups page.
 *
 * Secrets are write-only: the API says which are set, never what they are.
 * A secret input left empty keeps the stored value; "Clear" removes it.
 */

// ------------------------------------------------------------ pure helpers
// Named in test/offsite.test.js, which extracts and runs these exact sources.

function offsiteRecurrence(every, time, weekdays, monthDay, tz) {
  const r = { every, time: String(time || '').trim() };
  if (every === 'weekly') r.weekdays = [...new Set(weekdays.map(Number))].filter((d) => d >= 0 && d <= 6).sort((a, b) => a - b);
  if (every === 'monthly') r.month_day = Number(monthDay);
  const zone = String(tz || '').trim();
  if (zone) r.tz = zone;
  return r;
}

// offsiteSecretPatch turns the secret inputs into the API shape: only typed
// values are sent, and an untouched input never overwrites a stored secret.
function offsiteSecretPatch(values, clear) {
  const secrets = {};
  for (const [k, v] of Object.entries(values)) if (v !== '') secrets[k] = v;
  return { secrets, clear_secrets: clear.filter((k) => !(k in secrets)) };
}

function offsiteWhen(unix) {
  if (!unix) return '—';
  return new Date(unix * 1000).toLocaleString([], { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });
}

// ------------------------------------------------------------ dialog shell

function offsiteModal(title, banner, body, width = 680) {
  const modal = h(`<div class="scrim">
    <div class="modal" style="width:min(${width}px,100%)">
      <div class="modal-bar"><i class="ico ico-sm ico-download"></i> ${esc(title)}
        <span class="spacer"></span><span class="strip-btn" data-x><i class="ico ico-sm ico-close"></i></span></div>
      <div class="modal-banner"><h2>${esc(title)}</h2><p>${banner}</p></div>
      <div class="modal-body">${body}</div>
      <div class="modal-foot"><div class="spacer"></div>
        <button type="button" class="btn btn-quiet" data-back>Back</button>
        <button type="button" class="btn btn-primary" data-ok data-need="admin">Save</button></div>
    </div></div>`);
  $('#modalHost').appendChild(modal);
  const openedAt = location.hash;
  const ctl = { modal, closed: false, controller: null };
  ctl.close = () => {
    ctl.closed = true;
    ctl.controller?.abort();
    window.removeEventListener('hashchange', ctl.close);
    modal.remove();
  };
  ctl.live = () => !ctl.closed && location.hash === openedAt;
  $('[data-x]', modal).addEventListener('click', ctl.close);
  $('[data-back]', modal).addEventListener('click', ctl.close);
  window.addEventListener('hashchange', ctl.close);
  // One submission at a time; the request dies with the dialog.
  ctl.onSave = (fn) => {
    const ok = $('[data-ok]', modal);
    let busy = false;
    ok.addEventListener('click', async () => {
      if (busy || !ctl.live()) return;
      busy = true; ok.disabled = true;
      const label = ok.textContent; ok.textContent = 'Saving…';
      ctl.controller = new AbortController();
      try { await fn(ctl.controller.signal); }
      catch (e) { if (ctl.live()) toast(e.message, 'err'); }
      finally { busy = false; ctl.controller = null; if (!ctl.closed) { ok.disabled = false; ok.textContent = label; } }
    });
  };
  applyRole(modal);
  return ctl;
}

const offsiteField = (label, control, help = '') => `
  <div class="field" style="margin-bottom:14px">
    <label style="display:block;font-size:13.5px;margin-bottom:7px">${label}</label>
    ${control}
    ${help ? `<div class="help">${help}</div>` : ''}
  </div>`;

// ------------------------------------------------------- destination dialog

function destinationDialog(kinds, dest, onSaved) {
  const editing = !!dest;
  const kindOpts = kinds.kinds.map((k) => `<option value="${esc(k.kind)}" ${dest && dest.kind === k.kind ? 'selected' : ''}>${esc(k.label)}</option>`).join('');
  const ctl = offsiteModal(editing ? 'Edit destination' : 'Add destination',
    'Where off-site copies go. Passwords, keys and tokens are stored on the panel host (0600) and can be replaced but never read back.',
    offsiteField('Name', `<input class="inp" id="dName" value="${esc(dest ? dest.name : '')}" placeholder="Fylun Files">`) +
    offsiteField('Type', `<select class="inp" id="dKind" ${editing ? 'disabled' : ''}>${kindOpts}</select>`) +
    `<div id="dFields"></div>` +
    `<div class="panelbox" style="margin:6px 0 0">
      <label class="cbx ${dest && dest.encrypt ? 'is-on' : 'is-off'}" id="dEnc"><span class="box"><i class="ico ico-check"></i></span> Encrypt copies (age)</label>
      <div class="help" style="margin-left:29px">Encrypted on this panel before upload. Losing every key and the passphrase loses the backups.</div>
      <div id="dEncBox" style="margin-top:10px">
        ${offsiteField('Recipients (one per line)', `<textarea class="inp mono" id="dRecip" rows="3" style="width:100%" placeholder="age1… / age1pq1… / ssh-ed25519 …">${esc((dest && dest.recipients || []).join('\n'))}</textarea>`,
          'Public keys only: X25519 (age1…), post-quantum hybrid (age1pq1…, cannot be mixed with classic keys), ssh-ed25519 or ssh-rsa. Keep the matching private key off this host.')}
        ${offsiteField('Passphrase' + (dest && dest.passphrase_set ? ' <span class="muted">(set)</span>' : ''),
          `<input class="inp" id="dPass" type="password" autocomplete="new-password" placeholder="${dest && dest.passphrase_set ? 'leave empty to keep' : 'at least 12 characters'}">`,
          'Use either recipients or a passphrase; age does not combine them. A passphrase is stored on the panel so scheduled runs can use it.')}
        ${dest && dest.passphrase_set ? `<label class="cbx is-off" id="dPassClear"><span class="box"><i class="ico ico-check"></i></span> Remove the stored passphrase</label>` : ''}
      </div>
    </div>`);
  const m = ctl.modal;
  const clear = new Set();
  const kindSpec = () => kinds.kinds.find((k) => k.kind === $('#dKind', m).value);

  const renderFields = () => {
    const spec = kindSpec();
    const opts = (dest && dest.options) || {};
    const set = new Set((dest && dest.secrets_set) || []);
    clear.clear();
    let html = offsiteField('Path', `<input class="inp mono" id="dPath" value="${esc(dest ? dest.path : '')}">`, esc(spec.path_help));
    for (const f of spec.fields || []) {
      if (f.managed) continue;
      const label = esc(f.label) + (f.required ? '' : ' <span class="muted">(optional)</span>') + (f.secret && set.has(f.key) ? ' <span class="muted">(set)</span>' : '');
      let control;
      const cur = f.secret ? '' : (opts[f.key] ?? '');
      if (f.choices && f.choices.length) {
        const value = cur || f.default || '';
        control = `<select class="inp" data-opt="${esc(f.key)}">${f.choices.map((c) => `<option ${c === value ? 'selected' : ''}>${esc(c)}</option>`).join('')}</select>`;
      } else if (f.multiline) {
        control = `<textarea class="inp mono" rows="4" style="width:100%" data-${f.secret ? 'sec' : 'opt'}="${esc(f.key)}" placeholder="${f.secret && set.has(f.key) ? 'leave empty to keep' : ''}">${esc(cur)}</textarea>`;
      } else {
        control = `<input class="inp ${f.secret ? '' : 'mono'}" ${f.secret ? 'type="password" autocomplete="new-password"' : ''} data-${f.secret ? 'sec' : 'opt'}="${esc(f.key)}"
          value="${esc(cur)}" placeholder="${esc(f.secret && set.has(f.key) ? 'leave empty to keep' : (f.default || ''))}">`;
      }
      const clearBtn = f.secret && set.has(f.key) ? `<button type="button" class="btn btn-ghost btn-sm" data-clear="${esc(f.key)}">Clear</button>` : '';
      html += offsiteField(label, clearBtn ? `<div class="row-flex">${control}${clearBtn}</div>` : control, esc(f.help || ''));
    }
    if (spec.oauth) {
      html += `<div class="help" style="margin:-4px 0 14px">After saving, use <b>Sign in</b> on the destination to connect the account.
        Your own OAuth client ID and secret are recommended: the built-in ones are shared and rate-limited.</div>`;
    }
    $('#dFields', m).innerHTML = html;
    m.querySelectorAll('[data-clear]').forEach((b) => b.addEventListener('click', () => {
      clear.add(b.dataset.clear);
      b.textContent = 'Will clear'; b.disabled = true;
    }));
  };
  renderFields();
  $('#dKind', m).addEventListener('change', renderFields);

  const enc = $('#dEnc', m);
  const syncEnc = () => { $('#dEncBox', m).style.display = enc.classList.contains('is-on') ? '' : 'none'; };
  const toggle = (el) => el.addEventListener('click', (e) => {
    e.preventDefault();
    const on = !el.classList.contains('is-on');
    el.classList.toggle('is-on', on); el.classList.toggle('is-off', !on);
    syncEnc();
  });
  toggle(enc);
  const passClear = $('#dPassClear', m);
  if (passClear) toggle(passClear);
  syncEnc();

  ctl.onSave(async (signal) => {
    const options = {};
    m.querySelectorAll('[data-opt]').forEach((el) => { options[el.dataset.opt] = el.value.trim(); });
    const typed = {};
    m.querySelectorAll('[data-sec]').forEach((el) => { typed[el.dataset.sec] = el.value; });
    const patch = offsiteSecretPatch(typed, [...clear]);
    if (passClear && passClear.classList.contains('is-on')) patch.clear_secrets.push('age_passphrase');
    const body = {
      name: $('#dName', m).value.trim(), path: $('#dPath', m).value.trim(), options,
      encrypt: enc.classList.contains('is-on'),
      recipients: $('#dRecip', m).value.split('\n').map((s) => s.trim()).filter(Boolean),
      passphrase: $('#dPass', m).value,
      ...patch,
    };
    if (editing) {
      await api(`/api/backup/destinations/${encodeURIComponent(dest.id)}`, { method: 'PATCH', body: JSON.stringify(body), signal });
    } else {
      body.kind = $('#dKind', m).value;
      await api('/api/backup/destinations', { method: 'POST', body: JSON.stringify(body), signal });
    }
    if (!ctl.live()) return;
    ctl.close();
    toast(editing ? 'Destination updated' : 'Destination added — run Test to check it');
    onSaved();
  });
  setTimeout(() => { if (ctl.live()) $('#dName', m).focus(); }, 30);
}

// --------------------------------------------------------- OAuth paste-back

async function oauthDialog(dest, onDone) {
  let start;
  try { start = await api(`/api/backup/destinations/${encodeURIComponent(dest.id)}/oauth/start`, { method: 'POST', body: '{}' }); }
  catch (e) { toast(e.message, 'err'); return; }
  const ctl = offsiteModal(`Sign in to ${dest.kind_label}`,
    'The panel never needs a public address for this. Sign in in any browser, then paste the result back here.',
    `<ol style="margin:0 0 14px 18px;padding:0;line-height:1.7">
      <li>Open <a href="${esc(start.auth_url)}" target="_blank" rel="noopener noreferrer">this sign-in link</a> and approve access.</li>
      <li>The browser then lands on <span class="mono">${esc(start.redirect_url)}</span>, which will not load — that is expected.
        Copy the <b>whole address</b> from the address bar.</li>
      <li>Paste it below. (Alternatively, on a machine with rclone, run
        <span class="mono" style="user-select:all">${esc(start.rclone_command)}</span> and paste its output.)</li>
    </ol>
    ${offsiteField('Address or token', `<textarea class="inp mono" id="oPaste" rows="4" style="width:100%" spellcheck="false"></textarea>`,
      `This sign-in expires at ${esc(new Date(start.expires).toLocaleTimeString())}.`)}`);
  ctl.onSave(async (signal) => {
    await api(`/api/backup/destinations/${encodeURIComponent(dest.id)}/oauth/finish`,
      { method: 'POST', body: JSON.stringify({ pasted: $('#oPaste', ctl.modal).value.trim() }), signal });
    if (!ctl.live()) return;
    ctl.close();
    toast('Signed in');
    onDone();
  });
}

// ---------------------------------------------------------- schedule dialog

function scheduleDialog(overview, sched, onSaved) {
  const editing = !!sched;
  const rec = sched ? sched.recurrence : { every: 'daily', time: '04:00', weekdays: [0], month_day: 1, tz: '' };
  const days = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
  const servers = Object.entries(overview.servers).sort((a, b) => a[1].localeCompare(b[1]));
  const chosen = new Set(sched ? sched.servers : []);
  const targets = new Map((sched ? sched.targets : []).map((t) => [t.destination, t.keep]));
  const zones = typeof Intl.supportedValuesOf === 'function' ? Intl.supportedValuesOf('timeZone') : [];
  const ctl = offsiteModal(editing ? 'Edit backup schedule' : 'New backup schedule',
    'Takes a normal backup of each server (with the save-pause cycle), then copies it to each destination.',
    offsiteField('Name', `<input class="inp" id="sName" value="${esc(sched ? sched.name : '')}" placeholder="Nightly off-site">`) +
    offsiteField('Repeats', `<div class="row-flex">
        <select class="inp" id="sEvery" style="width:130px">
          ${['daily', 'weekly', 'monthly'].map((e) => `<option ${rec.every === e ? 'selected' : ''}>${e}</option>`).join('')}</select>
        <span id="sDays">${days.map((d, i) => `<label class="cbx ${(rec.weekdays || []).includes(i) ? 'is-on' : 'is-off'}" data-day="${i}" style="display:inline-flex;margin-right:6px"><span class="box"><i class="ico ico-check"></i></span> ${d}</label>`).join('')}</span>
        <span id="sMonth">day <input class="inp mono" id="sMonthDay" value="${esc(rec.month_day || 1)}" style="width:60px"></span>
      </div>`, 'A monthly day past the end of a short month runs on its last day.') +
    offsiteField('At', `<div class="row-flex">
        <input class="inp mono" id="sTime" value="${esc(rec.time)}" style="width:110px">
        <input class="inp mono" id="sTz" list="sTzList" value="${esc(rec.tz || '')}" placeholder="${esc(overview.host_zone)} (host)" style="width:240px">
        <datalist id="sTzList">${zones.map((z) => `<option value="${esc(z)}">`).join('')}</datalist>
      </div>`, 'Wall-clock time in that zone. Daylight-saving changes never run a schedule twice or skip it.') +
    offsiteField('Servers', `<div id="sServers">${servers.map(([id, name]) => `<label class="cbx ${chosen.has(id) ? 'is-on' : 'is-off'}" data-srv="${esc(id)}" style="display:inline-flex;margin:0 16px 6px 0"><span class="box"><i class="ico ico-check"></i></span> ${esc(name)}</label>`).join('') || '<span class="muted">No servers.</span>'}</div>`) +
    offsiteField('Destinations and retention', `<div id="sTargets">${overview.destinations.map((d) => `
        <div class="row-flex" style="margin-bottom:4px">
          <label class="cbx ${targets.has(d.id) ? 'is-on' : 'is-off'}" data-dst="${esc(d.id)}" style="width:260px"><span class="box"><i class="ico ico-check"></i></span> ${esc(d.name)} <span class="muted">${esc(d.kind_label)}</span></label>
          keep <input class="inp mono" data-keep="${esc(d.id)}" value="${esc(targets.get(d.id) ?? 7)}" style="width:60px">
        </div>`).join('') || '<span class="muted">No destinations yet: this schedule will only take local backups.</span>'}</div>`,
      'Keep is per server, per destination (0 keeps every copy). Older copies are deleted only after the new one is uploaded and verified. Local backups follow each server\'s own "Keep last".') +
    offsiteField('Note', `<input class="inp" id="sNote" value="${esc(sched ? sched.note : '')}" placeholder="scheduled: ${esc(sched ? sched.name : 'name')}">`) +
    offsiteField('On failure, notify', `<div class="row-flex">
        <select class="inp" id="sNotify" style="width:130px">
          ${[['', 'nobody'], ['discord', 'Discord'], ['webhook', 'webhook']].map(([v, l]) => `<option value="${v}" ${(sched ? sched.notify_kind : '') === v ? 'selected' : ''}>${l}</option>`).join('')}</select>
        <input class="inp mono" id="sHook" type="password" autocomplete="off" style="flex:1" placeholder="${sched && sched.notify_set ? 'URL set — leave empty to keep' : 'https://…'}">
      </div>`, 'The webhook URL is stored as a secret. HTTPS to a public address only, unless the operator allows private webhooks.'), 760);
  const m = ctl.modal;
  const sync = () => {
    const every = $('#sEvery', m).value;
    $('#sDays', m).style.display = every === 'weekly' ? '' : 'none';
    $('#sMonth', m).style.display = every === 'monthly' ? '' : 'none';
  };
  $('#sEvery', m).addEventListener('change', sync);
  sync();
  m.querySelectorAll('.cbx').forEach((el) => el.addEventListener('click', (e) => {
    e.preventDefault();
    const on = !el.classList.contains('is-on');
    el.classList.toggle('is-on', on); el.classList.toggle('is-off', !on);
  }));
  const on = (sel) => [...m.querySelectorAll(sel)].filter((el) => el.classList.contains('is-on'));

  ctl.onSave(async (signal) => {
    const body = {
      name: $('#sName', m).value.trim(),
      recurrence: offsiteRecurrence($('#sEvery', m).value, $('#sTime', m).value,
        on('[data-day]').map((el) => el.dataset.day), $('#sMonthDay', m).value, $('#sTz', m).value),
      servers: on('[data-srv]').map((el) => el.dataset.srv),
      targets: on('[data-dst]').map((el) => ({ destination: el.dataset.dst, keep: parseInt($(`[data-keep="${el.dataset.dst}"]`, m).value, 10) || 0 })),
      note: $('#sNote', m).value.trim(),
      notify_kind: $('#sNotify', m).value,
    };
    const hook = $('#sHook', m).value.trim();
    if (hook) body.notify_url = hook;
    if (!body.notify_kind && sched && sched.notify_set) body.clear_notify_url = true;
    if (editing) {
      await api(`/api/backup/schedules/${encodeURIComponent(sched.id)}`, { method: 'PATCH', body: JSON.stringify(body), signal });
    } else {
      body.enabled = true;
      await api('/api/backup/schedules', { method: 'POST', body: JSON.stringify(body), signal });
    }
    if (!ctl.live()) return;
    ctl.close();
    toast(editing ? 'Schedule updated' : 'Schedule created');
    onSaved();
  });
  setTimeout(() => { if (ctl.live()) $('#sName', m).focus(); }, 30);
}

// ---------------------------------------------------------------- the page

function offsiteStatusRows(statuses, serverNames, destNames) {
  if (!statuses || !statuses.length) return `<div class="row muted" style="font-size:11.5px">No runs yet.</div>`;
  return statuses.map((t) => {
    const ok = t.last_success && (!t.last_failure || t.last_success >= t.last_failure);
    return `<div class="row" style="font-size:11.5px">
      <span style="width:16px;color:var(${ok ? '--online' : '--offline'})">${ok ? '●' : '▲'}</span>
      <span style="width:170px">${esc(serverNames[t.server] || t.server)}</span>
      <span style="width:150px" class="muted">${t.destination ? esc(destNames[t.destination] || t.destination) : 'local archive'}</span>
      <span style="width:130px">ok ${esc(offsiteWhen(t.last_success))}</span>
      <span class="num muted" style="width:80px">${t.last_size ? humanBytes(t.last_size) : ''}</span>
      <span style="flex:1;min-width:0;color:var(--offline);overflow:hidden;text-overflow:ellipsis;white-space:nowrap" title="${esc(t.last_error || '')}">
        ${t.last_failure && !ok ? `failed ${esc(offsiteWhen(t.last_failure))}: ${esc(t.last_error)}` : ''}</span>
    </div>`;
  }).join('');
}

async function viewOffsite() {
  const isAdmin = myRoleRank() >= 3;
  const root = h(`<div class="viewhost"><div class="content">
    <div class="settings-head">
      <div>
        <h2 class="sect-title">Off-site backups</h2>
        <p class="sect-sub">Scheduled backups of one or more servers, copied to other machines or cloud storage.</p>
      </div>
      <div class="spacer"></div>
      <button type="button" class="btn btn-sm" id="newDest" data-need="admin"><i class="ico ico-sm ico-plus"></i> Add destination</button>
      <button type="button" class="btn btn-primary btn-sm" id="newSched" data-need="admin"><i class="ico ico-sm ico-clock"></i> New schedule</button>
    </div>
    <div style="padding:0 22px 26px">
      <h3 class="sect-title" style="font-size:14px;margin:0 0 8px">Schedules</h3>
      <div class="panelbox" style="margin:0 0 18px"><div id="ofSched"><div class="row"><span class="spin"></span></div></div></div>
      <h3 class="sect-title" style="font-size:14px;margin:0 0 8px">Destinations</h3>
      <div class="panelbox" style="margin:0"><div id="ofDest"></div></div>
    </div>
  </div></div>`);

  let overview = null, kinds = null, dests = [];
  // The last failed Test per destination, shown until it passes or the key
  // is pinned.
  const testResults = new Map();
  const showTestResult = (out, d, url, r) => {
    out.innerHTML = '';
    if (!r) return;
    out.appendChild(h(`<div class="row" style="color:var(--offline);font-size:11.5px">${esc(r.error)}</div>`));
    if (!r.host_key) return;
    const pin = h(`<div class="row" style="font-size:11.5px">
      <span>Server presents <b>${esc(r.host_key.type)}</b> key <span class="mono">${esc(r.host_key.fingerprint)}</span>.
      Compare it with the server's own fingerprint (<span class="mono">ssh-keygen -lf /etc/ssh/ssh_host_*_key.pub</span>) before trusting it.</span>
      <button type="button" class="btn btn-sm" data-need="admin">Trust this key</button></div>`);
    pin.querySelector('button').addEventListener('click', async () => {
      try {
        await api(url, { method: 'PATCH', body: JSON.stringify({ options: { ...d.options, known_hosts: r.host_key.known_hosts } }) });
        testResults.delete(d.id);
        toast('Host key pinned — run Test again');
        load();
      } catch (e) { toast(e.message, 'err'); }
    });
    out.appendChild(pin);
    applyRole(out);
  };
  const load = async () => {
    try {
      overview = await api('/api/backup/overview');
      if (isAdmin) {
        [kinds, dests] = await Promise.all([
          kinds ? Promise.resolve(kinds) : api('/api/backup/kinds'),
          api('/api/backup/destinations').then((d) => d.destinations),
        ]);
      } else {
        dests = overview.destinations;
      }
    } catch (e) {
      $('#ofSched', root).innerHTML = `<div class="row" style="color:var(--offline)">${esc(e.message)}</div>`;
      return;
    }
    renderSchedules();
    renderDestinations();
    applyRole(root);
  };
  const destNames = () => Object.fromEntries(overview.destinations.map((d) => [d.id, d.name]));

  const renderSchedules = () => {
    const box = $('#ofSched', root);
    if (!overview.schedules.length) {
      box.innerHTML = `<div class="row muted">No schedules. A nightly copy of every server to a second machine is the usual first one.</div>`;
      return;
    }
    const names = destNames();
    box.innerHTML = overview.schedules.map((s) => `
      <div class="row" data-sid="${esc(s.id)}">
        <span class="tgl ${s.enabled ? 'is-on' : ''}" data-toggle data-need="admin" title="${s.enabled ? 'Enabled' : 'Disabled'}"></span>
        <span style="flex:1;min-width:0">
          <div><b>${esc(s.name)}</b> <span class="muted" style="font-size:11.5px">${esc(s.describe)}</span></div>
          <div class="muted" style="font-size:11.5px">${s.servers.length} server${s.servers.length === 1 ? '' : 's'} →
            ${s.targets.length ? s.targets.map((t) => `${esc(names[t.destination] || t.destination)} (keep ${t.keep || 'all'})`).join(', ') : 'local only'}
            ${s.notify_kind ? ` · notifies ${esc(s.notify_kind)}` : ''}</div>
        </span>
        <span class="muted" style="font-size:11.5px;width:150px;text-align:right">
          ${s.running ? '<span class="spin"></span> running' : s.enabled && s.next_run ? 'next ' + esc(offsiteWhen(s.next_run)) : '—'}</span>
        <span class="muted" style="font-size:11.5px;width:60px;text-align:right">${s.runs} run${s.runs === 1 ? '' : 's'}</span>
        <button type="button" class="btn btn-quiet btn-sm" data-run ${s.running ? 'disabled' : ''}>Run now</button>
        <button type="button" class="btn btn-ghost btn-sm btn-icon" data-edit data-need="admin" title="Edit"><i class="ico ico-sm ico-sliders"></i></button>
        <button type="button" class="btn btn-ghost btn-sm btn-icon" data-del title="Delete"><i class="ico ico-sm ico-trash"></i></button>
      </div>
      ${s.last_err ? `<div class="row" style="padding-top:0;border-top:0;color:var(--offline);font-size:11.5px"><span>last run: ${esc(s.last_err)}</span></div>` : ''}
      <details style="padding:0 14px 8px"><summary class="muted" style="font-size:11.5px;cursor:pointer">Status per server and destination</summary>
        ${offsiteStatusRows(s.status, overview.servers, names)}</details>`).join('');
    box.querySelectorAll('.row[data-sid]').forEach((row) => {
      const s = overview.schedules.find((x) => x.id === row.dataset.sid);
      const url = `/api/backup/schedules/${encodeURIComponent(s.id)}`;
      row.querySelector('[data-toggle]').addEventListener('click', async () => {
        try { await api(url, { method: 'PATCH', body: JSON.stringify({ enabled: !s.enabled }) }); load(); }
        catch (e) { toast(e.message, 'err'); }
      });
      row.querySelector('[data-run]').addEventListener('click', async (ev) => {
        ev.currentTarget.disabled = true;
        try { await api(url + '/run', { method: 'POST', body: '{}' }); toast('Schedule started'); }
        catch (e) { toast(e.message, 'err'); }
        load();
      });
      row.querySelector('[data-edit]').addEventListener('click', () => scheduleDialog(overview, s, load));
      row.querySelector('[data-del]').addEventListener('click', async () => {
        if (!confirm(`Delete schedule "${s.name}"?\n\nCopies already on destinations are left where they are.`)) return;
        try { await api(url, { method: 'DELETE' }); load(); } catch (e) { toast(e.message, 'err'); }
      });
    });
  };

  const renderDestinations = () => {
    const box = $('#ofDest', root);
    if (!dests.length) {
      box.innerHTML = `<div class="row muted">No destinations. SFTP to another machine, a WebDAV share (such as Fylun Files), S3-compatible storage, Google Drive, OneDrive, Dropbox or a mounted disk.</div>`;
      return;
    }
    box.innerHTML = dests.map((d) => `
      <div class="row" data-did="${esc(d.id)}">
        <i class="ico ico-sm ico-box" style="color:var(--t-2)"></i>
        <span style="flex:1;min-width:0">
          <div><b>${esc(d.name)}</b> <span class="muted" style="font-size:11.5px">${esc(d.kind_label)}${d.encrypt ? ' · encrypted' : ''}</span></div>
          ${d.path !== undefined ? `<div class="mono muted" style="font-size:11px">${esc(d.path)}</div>` : ''}
          ${d.oauth && !d.oauth_connected ? `<div style="font-size:11.5px;color:var(--offline)">Not signed in yet.</div>` : ''}
        </span>
        <span style="font-size:11.5px;width:220px;text-align:right;${d.last_test_err ? 'color:var(--offline)' : ''}" class="${d.last_test_err ? '' : 'muted'}" title="${esc(d.last_test_err || '')}">
          ${d.last_test ? (d.last_test_err ? 'test failed ' : 'tested ok ') + esc(offsiteWhen(d.last_test)) : 'never tested'}</span>
        ${d.oauth ? `<button type="button" class="btn btn-quiet btn-sm" data-oauth data-need="admin">${d.oauth_connected ? 'Re-sign in' : 'Sign in'}</button>` : ''}
        <button type="button" class="btn btn-quiet btn-sm" data-test data-need="admin">Test</button>
        <button type="button" class="btn btn-ghost btn-sm btn-icon" data-edit data-need="admin" title="Edit"><i class="ico ico-sm ico-sliders"></i></button>
        <button type="button" class="btn btn-ghost btn-sm btn-icon" data-del title="Delete"><i class="ico ico-sm ico-trash"></i></button>
      </div>
      <div data-out="${esc(d.id)}"></div>`).join('');
    if (!isAdmin) return;
    box.querySelectorAll('.row[data-did]').forEach((row) => {
      const d = dests.find((x) => x.id === row.dataset.did);
      const url = `/api/backup/destinations/${encodeURIComponent(d.id)}`;
      const out = box.querySelector(`[data-out="${CSS.escape(d.id)}"]`);
      showTestResult(out, d, url, testResults.get(d.id));
      row.querySelector('[data-test]').addEventListener('click', async (ev) => {
        const b = ev.currentTarget;
        b.disabled = true; b.textContent = 'Testing…';
        try {
          const r = await api(url + '/test', { method: 'POST', body: '{}' });
          // Kept across the reload below: it re-renders every row, and the
          // failure (with the SFTP key to pin) must still be there after it.
          if (r.ok) { testResults.delete(d.id); toast('Connection works: a probe file was written, read back and removed'); }
          else testResults.set(d.id, r);
        } catch (e) { toast(e.message, 'err'); }
        load();
      });
      row.querySelector('[data-edit]').addEventListener('click', () => destinationDialog(kinds, d, load));
      row.querySelector('[data-oauth]')?.addEventListener('click', () => oauthDialog(d, load));
      row.querySelector('[data-del]').addEventListener('click', async () => {
        if (!confirm(`Remove destination "${d.name}"?\n\nCopies already on it are not deleted.`)) return;
        try { await api(url, { method: 'DELETE' }); load(); } catch (e) { toast(e.message, 'err'); }
      });
    });
  };

  $('#newDest', root).addEventListener('click', () => { if (kinds) destinationDialog(kinds, null, load); });
  $('#newSched', root).addEventListener('click', () => { if (overview) scheduleDialog(overview, null, load); });

  // A running schedule finishes on its own; follow it while this view is up.
  const timer = setInterval(() => {
    if (overview && overview.schedules.some((s) => s.running)) load();
  }, 4000);
  root.addEventListener('gss:teardown', () => clearInterval(timer), { once: true });
  await load();
  return root;
}

// ------------------------------------------- per-server panel on Backups page

function mountOffsitePanel(root, serverId) {
  const box = h(`<div class="panelbox" style="margin:14px 0 0">
    <h3>Off-site copies</h3>
    <div id="osBody"><div class="row"><span class="spin"></span></div></div>
  </div>`);
  root.querySelector('.content > div:last-child').appendChild(box);
  const body = $('#osBody', box);
  const restores = new Map();

  const browse = async (destId, destName, host) => {
    host.innerHTML = `<div class="row"><span class="spin"></span></div>`;
    try {
      const d = await api(`/api/servers/${serverId}/offsite/${encodeURIComponent(destId)}/backups`);
      if (!d.backups.length) { host.innerHTML = `<div class="row muted" style="font-size:11.5px">No copies of this server on ${esc(destName)}.</div>`; return; }
      host.innerHTML = d.backups.map((b, i) => `
        <div class="row" style="font-size:11.5px" data-i="${i}">
          <span class="mono">${esc(b.backup_id)}</span>
          <span class="muted">${esc(b.schedule_name || b.schedule)}${b.encrypted ? ' · encrypted' : ''}</span>
          <span class="spacer"></span>
          <span class="num muted">${humanBytes(b.size)}</span>
          <button type="button" class="btn btn-quiet btn-sm" data-restore>Restore</button>
        </div>`).join('');
      host.querySelectorAll('.row[data-i]').forEach((row) => {
        const b = d.backups[Number(row.dataset.i)];
        row.querySelector('[data-restore]').addEventListener('click', () => {
          const key = destId + '\0' + b.object;
          if (restores.has(key)) { restores.get(key).retry(); return; }
          if (!confirm(`Restore ${b.backup_id} from ${destName}?\n\nIt is downloaded first, then the current world is replaced. The server must be stopped.`)) return;
          const req = { object: b.object };
          if (b.encrypted) {
            const secret = prompt('Private key (AGE-SECRET-KEY-…) or passphrase to decrypt it.\nLeave empty to use the passphrase stored with the destination.');
            if (secret === null) return;
            if (/^\s*(AGE-SECRET-KEY-|-----BEGIN)/.test(secret)) req.identity = secret.trim(); else if (secret) req.passphrase = secret;
          }
          restores.set(key, startAsyncAction(root, row.querySelector('[data-restore]'), {
            serverId, url: `/api/servers/${serverId}/offsite/${encodeURIComponent(destId)}/restore`, body: req, label: 'Restoring…',
            onFinish(job) { restores.delete(key); if (job.state === 'done') toast('Restored from ' + destName); },
          }));
        });
      });
      applyRole(host);
    } catch (e) {
      host.innerHTML = `<div class="row" style="color:var(--offline);font-size:11.5px">${esc(e.message)}</div>`;
    }
  };

  (async () => {
    try {
      const d = await api(`/api/servers/${serverId}/offsite`);
      if (!d.schedules.length) {
        body.innerHTML = `<div class="row muted">No backup schedule covers this server. Set one up under <a href="#/offsite">Off-site backups</a>.</div>`;
        return;
      }
      const names = Object.fromEntries(Object.entries(d.destinations).map(([id, x]) => [id, x.name]));
      // Only destinations a schedule covering this server copies to.
      const used = [...new Set(d.schedules.flatMap((s) => s.targets.map((t) => t.destination)))].filter((id) => d.destinations[id]);
      const server = serverById(serverId);
      body.innerHTML = d.schedules.map((s) => `
        <div class="row"><b>${esc(s.name)}</b><span class="muted" style="font-size:11.5px">${esc(s.describe)}</span>
          <span class="spacer"></span><span class="muted" style="font-size:11.5px">${s.enabled && s.next_run ? 'next ' + esc(offsiteWhen(s.next_run)) : s.enabled ? '' : 'disabled'}</span></div>
        ${offsiteStatusRows(s.status, { [serverId]: server ? server.name : serverId }, names)}`).join('') +
        used.map((id) => [id, d.destinations[id]]).map(([id, x]) => `
          <div class="row"><span class="muted" style="font-size:11.5px">${esc(x.name)}</span><span class="spacer"></span>
            <button type="button" class="btn btn-quiet btn-sm" data-browse="${esc(id)}" data-need="operator">Browse copies</button></div>
          <div data-list="${esc(id)}"></div>`).join('');
      body.querySelectorAll('[data-browse]').forEach((b) => b.addEventListener('click', () =>
        browse(b.dataset.browse, names[b.dataset.browse], body.querySelector(`[data-list="${CSS.escape(b.dataset.browse)}"]`))));
      applyRole(body);
    } catch (e) {
      body.innerHTML = `<div class="row" style="color:var(--offline)">${esc(e.message)}</div>`;
    }
  })();
}

Object.assign(window.extraViews, { viewOffsite, mountOffsitePanel });
