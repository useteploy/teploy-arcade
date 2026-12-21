# Deploying Teploy Arcade

The recommended deployment runs **natively as a systemd unit on a Docker host**. Container deployment is also supported when host bind paths are mapped correctly.

That is a deliberate choice, not a shortcut. The panel creates each game server
as a container on the host's Docker daemon. If the panel is itself a container,
it is a *sibling* of the servers it manages, and every bind mount it asks for is
resolved by the daemon on the host rather than inside the panel's filesystem —
so the panel's idea of `/var/teploy-arcade/servers/abc` and the daemon's have to
be made to agree, by hand, forever. Run it natively and they simply agree.

It also means the panel needs no Docker socket mount, because it *is* on the
Docker host.

## Install

On a host with Docker installed, either download a release and check it
before unpacking (see "Verifying a release" in README.md):

```sh
tag=vX.Y.Z
for f in teploy-arcade_linux_amd64.tar.gz checksums.txt manifest.json manifest.ed25519.sig manifest.mldsa65.sig; do
    curl -fsSLO "https://github.com/useteploy/teploy-arcade/releases/download/$tag/$f"
done
go run github.com/useteploy/teploy-arcade/cmd/teploy-arcade-verify@latest --tag "$tag" \
    --manifest manifest.json --ed25519-sig manifest.ed25519.sig --mldsa65-sig manifest.mldsa65.sig \
    --checksums checksums.txt --archive teploy-arcade_linux_amd64.tar.gz --allow-expired \
  && tar -xzf teploy-arcade_linux_amd64.tar.gz teploy-arcade
```

or build it yourself:

```sh
# 1. Build for the target (static, no cgo)
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X main.version=$(git describe --tags --always 2>/dev/null || echo dev)" \
    -o teploy-arcade ./cmd/teploy-arcade

# 2. Ship it
scp teploy-arcade root@HOST:/usr/local/bin/teploy-arcade
ssh root@HOST 'chmod +x /usr/local/bin/teploy-arcade && install -d -m 0700 /var/teploy-arcade'
```

Then the unit, at `/etc/systemd/system/teploy-arcade.service`:

```ini
[Unit]
Description=Teploy Arcade game server panel
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service

[Service]
Type=simple
ExecStart=/usr/local/bin/teploy-arcade -host 127.0.0.1 -port 3457 -data /var/teploy-arcade -public-origin https://panel.example.com -game-host games.example.com
Restart=always
RestartSec=3
User=root

[Install]
WantedBy=multi-user.target
```

```sh
systemctl daemon-reload && systemctl enable --now teploy-arcade
curl -fsS http://127.0.0.1:3457/api/health
```

## The first admin

**Provision it with the deploy** and there is no first-run flow at all:

```sh
TEPLOY_ARCADE_ADMIN_USER=admin \
TEPLOY_ARCADE_ADMIN_PASSWORD='...' \
  teploy-arcade -host 0.0.0.0 -port 3457 -data /var/teploy-arcade
```

or in the systemd unit:

```ini
Environment=TEPLOY_ARCADE_ADMIN_USER=admin
Environment=TEPLOY_ARCADE_ADMIN_PASSWORD=...
```

The account is created on first boot, `auth` is enforced immediately, and no
setup token is ever printed. This is the same role `TEPLOY_DASH_PASSWORD` plays
for teploy-dash, and it is the path most deployments should take. There are
matching `-admin-user` / `-admin-password` flags, but prefer the env vars: a
password on a command line is readable by any process on the host via `ps`.

These credentials **bootstrap** a panel; they do not override one. On a panel
that already has accounts they are ignored, so leaving them in a unit file does
not reset anyone's password on the next restart.

### If you did not provision one

The panel starts unclaimed and opens first-run setup, gated by a token so a
reachable panel cannot be claimed by whoever finds it first — admin here means
creating containers as root on the host. The token is written to the log, never
to an HTTP response:

```sh
journalctl -u teploy-arcade | grep "Bootstrap token"
```

Paste it into the setup form with the username and password you want. Valid
**30 minutes**; restart the panel for a fresh one.

## TLS, game addresses and session policy

Terminate TLS at a trusted reverse proxy (for example Caddy) and proxy the panel to `127.0.0.1:3457`. Preserve WebSocket upgrades and SSE streaming. Set `-public-origin https://panel.example.com` (or `TEPLOY_ARCADE_PUBLIC_ORIGIN`) to the exact HTTPS origin reached by browsers. This explicitly sets secure session cookies for proxy deployments. Serve the browser only through that origin. Direct TLS requests also set secure cookies.

If the panel is reached by more than one name or address (a public origin names exactly one), or by an address alone, set `-trusted-proxies` (or `TEPLOY_ARCADE_TRUSTED_PROXIES`) to the proxy's address, as IPs or CIDRs: `-trusted-proxies 127.0.0.1` for Caddy on the same host, or the proxy container's subnet when the panel runs in Docker. From those peers only, `X-Forwarded-Proto: https` makes the session cookie `Secure`; from anyone else the header is the caller's claim and is ignored, so a plaintext client cannot ask for a cookie the browser would then withhold. A malformed entry refuses to start. Prefer `-public-origin`: it is what the cross-origin protection checks against as well. Set it only once browsers reach the panel through that HTTPS origin: it makes the cookie `Secure` on every request, so a browser still using a plain `http://` address silently loses its sign-in.

Every response carries `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer` and a Content-Security-Policy (`script-src 'self'` plus a hash of the one inline script; styles may be inline; images only from the panel, `data:` and the opt-in head service; connections only to the panel). If you add a proxy that rewrites the HTML, the inline-script hash no longer matches and the theme preference stops applying before first paint.

Set `-game-host games.example.com` (or `TEPLOY_ARCADE_GAME_HOST`) to the player-facing DNS name or IP, without a scheme or port. Raw IPv6 literals are supported and displayed with brackets. This is independent of the panel URL and bind address. If unset, the UI shows the configured port and asks for a game host instead of inventing a reachable endpoint from a wildcard listener. Loopback game hosts are usable only by local players.

Sessions are bounded to 32 per account and 4096 globally. Admission refuses another login at the cap rather than evicting existing live sessions. Sign out unused sessions; expiry reclaims slots. On session expiry/revocation the browser closes its streams and dialogs and returns to sign-in.

## Firewall

The panel publishes only its own port. Each game server publishes its own port
directly on the host, so open the ranges you intend to use:

```sh
ufw allow 443/tcp             # TLS reverse proxy; panel stays on loopback
ufw allow 25565:25600/tcp     # Minecraft Java
ufw allow 19132:19140/udp     # Bedrock
ufw allow 28015:28020/udp     # Rust game/query UDP; open configured RCON TCP separately
```

## Running it in a container instead

Supported by the Dockerfile, but you must mount the socket and give the data
directory the *same path inside and out*:

```sh
docker run -d --name teploy-arcade \
  -p 127.0.0.1:3457:3457 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /var/teploy-arcade:/var/teploy-arcade \
  ghcr.io/useteploy/teploy-arcade:latest \
  -host 0.0.0.0 -port 3457 -data /var/teploy-arcade \
  -public-origin https://panel.example.com -game-host games.example.com
```

The image is published by the release workflow once a `v*` release has been
co-signed and promoted, built from that release's verified linux/amd64 binary. Building it yourself is one
command if you are ahead of a release:

```sh
docker build -t teploy-arcade --build-arg VERSION=dev .
```

If the paths cannot match, pass `-data-host` with the host-side path so the
panel can translate. Without one of those two, every game server bind-mounts an
empty directory and boots a blank world.

Mounting the socket gives the panel effective root on the host — the same trust
model as Pterodactyl's Wings and Dokploy. Do not expose it without auth.

## Why not `teploy up`

teploy cannot express a host bind mount: `volumes:` maps a *name* to a container
path and binds it under `/deployments/<app>/volumes/<name>`, with keys validated
against `^[a-z0-9][a-z0-9-]*[a-z0-9]$`. There is no way to mount
`/var/run/docker.sock`, and no raw-docker-options escape hatch. See the comments
in `teploy.yml` — the file is kept as the target shape, and validates, but is
not the deploy path today. This is a teploy gap, not an Arcade one, and it
affects anything that talks to the Docker socket.

## Migrating from Crafty Controller

Arcade's importer reads a server directory directly and detects its software,
version, jar, port, MOTD and world.

1. Stop the server in Crafty (or pick one already stopped).
2. Copy its directory to the Arcade host. Crafty names directories by UUID; the
   friendly names are in its SQLite DB at
   `crafty-4/app/config/db/crafty.sqlite`, table `servers`.
3. `POST /api/import/scan` with the path to see what Arcade makes of it.
4. `POST /api/import` with `mode: "copy"`.

Use **copy**, not **adopt**, while Crafty still has the server registered.
Adopting in place gives two panels one server, and they will fight over its
port, its process and its world. Arcade detects `crafty_managed.txt` and says so.

Imported servers run the jar they arrived with (`TYPE=CUSTOM`), not one matched
by version — a modpack pins an exact loader build and its mods are compiled
against it. The JRE is chosen from the Minecraft version, so a 1.12.2 pack gets
Java 8 rather than failing inside the game's log on a modern JVM.

A Forge modpack ships the vanilla `minecraft_server.<ver>.jar` alongside its
loader jar; that is the server Forge runs on, not a second server, and the
importer treats it that way. When the loader jar carries no version of its own
(plain `forge.jar` is common), the version is read from that vanilla jar —
which is what makes the JRE selectable.

## Restarting the panel

Safe. Containers are started detached, so they outlive the panel process; on
boot the panel re-attaches to anything still running and says so on the console.

This was not always true. Containers used to run attached with `-i`, which made
the panel's pipe the container's stdin, and a Minecraft console treats stdin EOF
as "shut down" — so every panel restart stopped every server cleanly, with exit
code 0 and nothing to explain it. Console commands go over RCON as a result,
which the panel forces on per container (`ENABLE_RCON=true` with a generated
password, on an unpublished port reached only via `docker exec`).

## Changing a server's memory or CPU

```sh
curl -X PATCH http://HOST:3457/api/servers/<id> \
  -H 'Content-Type: application/json' \
  -d '{"memory_mb": 6144, "cpu": 3}'
```

Admin only, and bounded by the same limits as create and import. `0` (or an
omitted field) leaves that one alone. These reach the container as `--memory`
and `--cpus` on the next `docker run`, so a running server keeps its current
limits until it restarts — the response returns `pending_restart` saying so
rather than reporting a number the container is not actually held to.


## Trusted plugin mirrors

Plugin downloads use public HTTPS destinations and a pinned resolved public IP for each request. Redirect targets are checked too. If your deployment deliberately trusts a private mirror, set `TEPLOY_ARCADE_ALLOW_PRIVATE_PLUGIN_HOSTS=1`. If it also requires unencrypted HTTP, set `TEPLOY_ARCADE_ALLOW_HTTP_PLUGINS=1`. These are operator-wide trust exceptions; leave both unset for public installations. Supply an expected SHA-256 when available, and install only plugins you trust to execute inside the game runtime.

## Off-site backups

The **Off-site backups** page holds backup schedules and destinations.

- A *schedule* covers one or more servers and runs daily, weekly on chosen days
  or monthly on a day of the month, at a wall-clock time in an IANA zone (host
  local by default). Daylight-saving changes neither double nor skip a run: a
  time inside a spring-forward gap runs when the clock reaches it (02:30 runs
  at 03:00), and a repeated fall-back hour runs once. A panel that was down
  catches up once, not once per missed day. Each run takes a normal backup of
  every server (with the save-pause cycle; local "Keep last" still applies)
  and then copies it to each of the schedule's destinations.
- A *destination* is a mounted folder outside the data directory, SFTP, WebDAV
  (Fylun Files, Nextcloud, ...), S3-compatible storage, Google Drive, OneDrive
  or Dropbox. **Test** writes, reads back and deletes a small probe file.
  Copies go to `<server-id>/<schedule-id>/` under the destination path. On
  a local or mounted folder, folders the panel creates are 0700 and copies
  0600, like the local archives (mount options decide on filesystems
  without Unix modes, such as CIFS).
- **Retention** is per schedule, per destination, per server: the newest N
  copies are kept. Older copies are deleted only after the new one has been
  fully uploaded and verified (size and, where the backend has one, hash);
  files this panel did not write are never touched.
- **SFTP** requires a pinned host key. The first Test shows the key the server
  presents; compare its fingerprint with the server's own
  (`ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`) before pressing
  *Trust this key*.
- **Google Drive, OneDrive, Dropbox** sign in without a public redirect: the
  sign-in link ends on an address that does not load; paste that address (or
  the output of `rclone authorize`) back into the panel. Register your own
  OAuth client ID and secret for these providers; the built-in ones are
  rclone's shared, rate-limited clients. Refreshed tokens are saved
  automatically. Drive defaults to the `drive.file` scope (only files this
  panel created).
- **Encryption** (optional, [age](https://age-encryption.org)): public-key
  recipients (`age1...`, post-quantum `age1pq1...`, `ssh-ed25519`, `ssh-rsa`)
  or a passphrase, not both. With recipients, keep the private key off the
  panel host; you paste it only to restore. A passphrase is stored on the
  panel so scheduled runs can use it.
- **Failure notification:** a generic JSON webhook or a Discord webhook per
  schedule. Webhooks must be HTTPS to a public address unless
  `TEPLOY_ARCADE_ALLOW_PRIVATE_WEBHOOKS=1`.
- **Restore** (admin): a server's Backups page lists its copies on each
  destination. Restoring downloads (and decrypts) into a private temporary
  file and then runs the same restore transaction as a local backup, so the
  server must be stopped and a failed restore rolls back.
- **Credentials** live in `backup-secrets.json` (0600) in the data directory.
  They are write-only through the API and UI and never logged. They are not
  encrypted at rest: the panel has no key store, and a key kept beside them
  would not protect them. Protect the data directory (and its own backups)
  accordingly; prefer scoped, revocable credentials (an S3 key limited to one
  bucket, an app password, a Drive `drive.file` token).
- **MCP:** tokens can be issued `backup.read` (list schedules and
  destinations, no secrets) and `backup.run` (run a schedule now). A token
  sees a schedule only if every server it covers is in the token's scope.
  There is no delete, restore or credential access over MCP.

## Upgrading from v0.31.0

Take a copy of the data directory, stop the panel, replace the binary (or
image), start it. Nothing needs migrating by hand and no data is dropped.
In order:

1. Build the candidate with Go 1.27.5 (`make build`, or the image, whose
   build stage is pinned to it) from the exact revision you tested, and run
   the gates in "Candidate acceptance" below on it.
2. Stop the panel. Game containers keep running; nothing needs stopping.
3. Copy the whole data directory (`cp -a /var/teploy-arcade
   /var/teploy-arcade.v0.31.0`), including `users.json`, `mcp-tokens.json`,
   `tasks.json`, `servers/` and `backups/`. This copy is the rollback.
4. Replace the binary and start the panel. Check the log for
   `stored token(s) predate the token-hash upgrade` and for any
   `WARNING: ... was unreadable` line (a state file moved aside; stop and
   restore from step 3 if one appears), then
   `curl -fsS http://127.0.0.1:3457/api/health`.
5. Sign in; confirm every server, its backups and its scheduled tasks are
   listed and that a stopped server starts.
6. Reissue MCP tokens in Settings (see below), choosing servers and actions;
   add `backup.read` / `backup.run` only where wanted.
7. Off-site backups (optional, nothing is created until used): add a
   destination, run **Test** (for SFTP, compare and pin the key), create a
   schedule, press **Run now** once and check its status, then **Browse
   copies** on a server's Backups page. Restore only into a stopped,
   disposable server the first time. If a `!backup` task covers the same
   server, disable it once the schedule works (two backups of one server
   at once make the second fail).
8. Rollback: stop the panel, restore the copy from step 3, start v0.31.0.
   It ignores the off-site files; copies already uploaded stay where they
   are.

What changes on disk and in behaviour:

- `servers.json`, `users.json`, `audit.json`, `tasks.json`, `templates/`,
  `servers/` and `backups/<server>/*.tar.gz` (+ `.note`) load as they are;
  existing tasks keep their behaviour (host-local clock, daily or once).
  A data directory written by the v0.31.0 binary is checked in as a test
  fixture (`internal/arcade/testdata/upgrade-v0.31.0`) and loaded, listed and
  restored from by the test suite.
- Off-site backups add `backup-destinations.json`, `backup-secrets.json`,
  `backup-schedules.json` and a `backup-dest/` state folder, created only when
  first used. Rolling back to v0.31.0 ignores them.
- Changes inherited from `main` since v0.31.0 (not specific to off-site
  backups) that an operator will notice:
  - **MCP tokens issued by v0.31.0 stop authenticating.** They predate
    token-hash and scope upgrades; the panel logs
    `stored token(s) predate the token-hash upgrade` at boot. Revoke and
    reissue them in Settings, choosing their servers and actions.
  - The legacy `audit.json` is copied into the rotated `audit-log/` store on
    first start; the original file is left in place.
  - `servers.json` is re-saved in the current format as servers change state;
    every v0.31.0 field is still read.
  - Read the rest of this file's sections on session policy, plugin mirrors
    and async operations for behaviour that changed since v0.31.0.
- Existing scheduled `!backup` tasks keep working. To move one to an off-site
  schedule, create the schedule first, then disable the task.

## Candidate acceptance and deployment gates

Build and test the exact revision before copying the binary. Run `make build`, `make vet`, `make test`, `make race`, the frontend syntax check, and the pinned govulncheck command in README.md. CI also builds and scans its exact candidate image and checks the embedded frontend/CLI/setup gate. A release workflow publishes only after the reusable verification workflow passes, and stable tags alone move `latest`.

Before promotion, use isolated disposable game fixtures to check create/start/stop/restart, daemon interruption and panel re-adoption, backup/restore, and storage/permission/cancellation failure paths. Verify keyboard-only navigation, skip link without route change, modal Escape/focus return, role-disabled controls, session revocation and player-head opt-in in a real browser. Do not use existing game worlds for destructive tests. Preserve any recovery staging reported after a restore failure.

Deployment-specific checks remain necessary: confirm the proxy serves HTML on document requests and forwards SSE/WebSocket traffic, cookies are Secure through HTTPS, anonymous operations are refused, and game ports/protocols are reachable from the intended player network. Verify the release's signatures (README.md, "Verifying a release") and confirm the container digest before installing. Publishing a tag or deploying to a real host is a separate promotion step; local validation does not create those artifacts.

Release tags are immutable version identities. The publisher refuses a version that already has a GitHub release and checks remote tag identity. A tag produces only a draft signed by the CI key; the release is published after the offline ML-DSA-65 co-signature verifies, and the image is built from the verified binary, scanned and pushed only after that. Retry a failed new release before it creates a release; after publication begins, use a fresh version for a correction. Never move a previously published tag to a different commit. A historical release with mixed provenance needs a fresh coherent release rather than silent asset replacement.

The supported Docker endpoint is a local Unix socket. Remote Docker daemons are refused for launch/adoption because Arcade cannot verify that remote bind paths and capacity describe its local filesystem. Host filesystem/capacity metrics describe the panel host (`panel_host` scope). For Geyser, use an enabled regular plugin jar and one bounded scalar `bedrock.port` mapping; turn `clone-remote-port` off and remove malformed or duplicate YAML port mappings before admission.

## Async operation migration

Backup creation, plugin install and restore clients can request `Prefer: respond-async` together with a unique `Idempotency-Key` (1–128 characters). The browser uses this contract. The agent returns 202 with an operation ID and Location `/api/servers/{id}/operations/{job}`. Poll that resource until `done` or `failed`; a failed status read retries the same operation ID rather than posting the action again. Reusing a key with changed request content is refused. Legacy clients without Prefer retain synchronous behavior.

Job metadata is durable under the private data directory's `jobs/`, capped at 1000 records and 64 KiB per record. Verified terminal metadata expires after one hour; active jobs are never evicted for admission. A panel restart marks interrupted jobs failed instead of replaying potentially destructive work, and preserves partial world/source bytes. Corrupt or oversized registry records stop recovery with an actionable error and remain intact for inspection. Archive reviewed metadata to resolve a registry-capacity error; never delete a world to free a metadata slot. If a submission response is lost before the browser receives an ID, the UI reports uncertainty and refuses blind resubmission. Inspect panel state before starting another action.

Host telemetry carries a measurement scope, source, sample time and CPU staleness. Missing or stale usage is shown as unknown. Host-visible `/proc` memory usage is labeled separately from a panel cgroup/process limit and is not drawn as a percentage of that unrelated limit. Docker creation and resource forms use measured Docker-daemon CPU/memory capacity, which can differ from the panel process quota. When daemon capacity is unknown, the UI labels it unknown instead of falling back to the panel quota. Configured resource commitment remains separate from measured usage.
