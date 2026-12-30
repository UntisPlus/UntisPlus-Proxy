# Hosting and building untis-proxy

> Before promoting the current dev beta, review [production readiness](docs/PRODUCTION-READINESS.md).
> A healthy `/status` endpoint is not a security or release approval.

Everything about **running**, **deploying** and **building** the proxy. For what
the proxy does and how to use it, see [`README.md`](README.md).

---

## Table of contents

- [Running it locally](#running-it-locally)
- [The database path trap](#the-database-path-trap)
- [Docker Compose on a NAS](#docker-compose-on-a-nas)
- [Exposing it publicly (Cloudflare Tunnel)](#exposing-it-publicly-cloudflare-tunnel)
- [Building and pushing the image](#building-and-pushing-the-image)
- [GitHub Actions (CI/CD)](#github-actions-cicd)
- [The release gate](#the-release-gate)
- [Backups](#backups)
- [Reading the log](#reading-the-log)
- [Health and monitoring](#health-and-monitoring)
- [Ops troubleshooting](#ops-troubleshooting)

---

## Running it locally

Copy the template and set your school first — it is the one value with no
default, because every row in the database is keyed by it:

```sh
cp .env.example .env
$EDITOR .env          # set UNTIS_SCHOOL
```

Then:

```sh
./scripts/run.sh          # build, stop any old process, start detached, wait for health
curl http://127.0.0.1:8509/status
```

`run.sh` sources `.env`, so the values you set there apply to the local run the
same way the compose files apply them to a container. It starts the server
**detached** (`setsid`, so it survives the terminal), appends to
`bin/untis-server.log`, and passes `-db data/untis.db` explicitly. It prints the
pid, the database it used and the health code.

To run it in the foreground instead (Ctrl-C stops it):

```sh
set -a; . ./.env; set +a
go build -o bin/untis-server ./cmd/server
./bin/untis-server -db data/untis.db
```

Any `UNTIS_*` variable in `.env` is picked up by both paths — the server binary
reads them as flag defaults, so `-public-base`, `-ntfy-base`, `-env` and the
rest do not need to be repeated as flags. An explicit flag still wins over the
environment.

Override the database path with `UNTIS_DB=/some/other.db ./scripts/run.sh`.

The server needs a populated database (users + secrets) — see
[Provisioning new students](README.md#provisioning-new-students).

### Restrict dashboard access by IP

Use the running container's database to set the allowlist. Changes to the
stored policy apply to new requests immediately, including requests from
already signed-in admins.

```sh
docker compose exec untis-proxy untisctl admin-ips set 192.0.2.10 198.51.100.0/24 203.0.113.10-203.0.113.19
docker compose exec untis-proxy untisctl admin-ips show
docker compose exec untis-proxy untisctl admin-ips set all
```

Individual IPv4 and IPv6 addresses, CIDR blocks, and inclusive address
ranges are supported. `all` allows every address through the network check.
Dashboard sign-in and administrator permissions still apply. The allowlist
protects `/admin`, its login and API routes, and the `/api/admin/` endpoints.
It does not restrict regular app routes.

To manage the policy in Docker, set `UNTIS_ADMIN_ALLOWED_IPS` in your
Compose environment and recreate the container. A nonempty environment
value overrides the database. Leave it empty to use `untisctl`. A native
process can also use `-admin-allowed-ips`, which takes precedence over the
environment.

```dotenv
UNTIS_ADMIN_ALLOWED_IPS=192.0.2.10,198.51.100.0/24,2001:db8:20::/64
UNTIS_TRUSTED_PROXIES=10.10.0.5
```

Behind a reverse proxy, list only proxy addresses that overwrite
`X-Forwarded-For` or append the real connecting address to its right.
A trusted connection without a valid client address in that chain is
refused under a restricted policy. Keep shell access to edit the setting
if you need to recover from an incorrect IP selection.

---

## The database path trap

The server's own `-db` default is `untis.db` **relative to the working
directory**. Start it from the repo root without `-db` and it silently creates
and uses a brand-new empty database.

Nothing then looks like a permission problem — the admin flag, the boost flags
and the editor flag are all simply absent, and the dashboard reports "not an
admin" for everyone. Pass `-db`, or use `run.sh`.

Check what the process actually has open:

```sh
ls -l /proc/$(pgrep -x untis-server)/fd | grep '\.db'
```

If that shows a bare `untis.db` in the repo root instead of
`data/untis.db`, you are on the wrong database.

---

## Docker Compose on a NAS

Linux host with Docker Compose. Use `compose.nas.yaml` (the image is prebuilt on
Docker Hub, no build on the NAS):

```yaml
services:
  untis-proxy:
    image: <your-namespace>/untisplus-proxy:latest
    container_name: untis-proxy
    restart: unless-stopped
    ports:
      - "8509:8509"
    environment:
      UNTIS_ADDR: ":8509"
      UNTIS_ENV: "prod"
      UNTIS_POLL_INTERVAL: "60s"
      UNTIS_NTFY_BASE: "https://ntfy.sh"
      UNTIS_PUBLIC_BASE: ""
    volumes:
      - ./data:/data
```

That is the shape of it; see `compose.nas.yaml` for the real file, which takes
`UNTIS_SCHOOL` and `UNTIS_IMAGE_REPO` from `.env` and refuses to start without
them. There is no version setting: the image knows its own version, and
`GET /status` reports it.

`compose.yaml` is the local-build variant (builds from the Dockerfile and joins
the `cloudflare-net` / `npm_network` external networks).

### Steps

1. **Create the folder** and drop in `compose.nas.yaml`:
   ```sh
   mkdir -p ~/untis-proxy/data && cd ~/untis-proxy
   ```

2. **Migrate the existing database** (carries over pool, perms, calendar tokens,
   recon snapshot) from the old host:
   ```sh
   scp data/untis.db your-nas:~/untis-proxy/data/untis.db
   ```
   Skip this to start empty (the pool re-scans on boot, but perms/tokens are
   lost).

3. **Start** — it pulls <your-namespace>/untisplus-proxy:latest automatically:
   ```sh
   docker compose -f compose.nas.yaml up -d
   ```

4. **Verify on the LAN**:
   ```sh
   curl http://<NAS-IP>:8509/status
   ```

5. **Manage it**:
   ```sh
   docker exec untis-proxy untisctl -db /data/untis.db status
   docker exec untis-proxy untisctl -db /data/untis.db perms list
   # gentlest registry rebuild (one fetch at a time, 1s apart, live %)
   docker exec -it untis-proxy untisctl -db /data/untis.db recon --mode slow
   # fastest rebuild, start over from the school year
   docker exec -it untis-proxy untisctl -db /data/untis.db recon --mode hard --full
   ```
   `recon` writes the database directly; restart the container afterwards so the
   running server loads the new element registry.

> `untisctl` is baked into the image as `/usr/local/bin/untisctl`. Always pass
> `-db` — inside the container the database is `/data/untis.db`, and the default
> `untis.db` relative to the working directory is a different (empty) file.

---

## Exposing it publicly (Cloudflare Tunnel)

The public URL runs through a **cloudflared (Cloudflare Tunnel)** container in
`host` network mode — a dashboard-managed, token-based tunnel, not the compose
labels themselves.

1. In Cloudflare **Zero Trust → Networks → Tunnels**, create a tunnel and add a
   public hostname (e.g. `untis-proxy.example.com`) → `http://localhost:8509`.
   Then set `UNTIS_PUBLIC_BASE` to that same `https://` URL in `.env`, so the
   click-through link on notifications is absolute rather than a relative path.
2. Run cloudflared on the NAS with that tunnel's token:
   ```sh
   docker run -d --name untis-tunnel --network host --restart unless-stopped \
     cloudflare/cloudflared:latest tunnel --no-autoupdate run --token <TOKEN>
   ```
3. Stop the old `untis-tunnel` on the previous host so two connectors do not
   fight over the hostname.

---

## Building and pushing the image

The runtime packages one stripped executable. `untis-server`, `untis-seed`
and `untis-perm` are aliases that preserve their existing commands and flags.
The standalone Go entry points remain available for native builds. A local
amd64 image measured about 25.7 MB compared with 36.8 MB for the previous beta,
using the uncompressed image size reported by Podman.

Use the [tagged GitHub workflow](#github-actions-cicd) for the canonical repository.
For an independently hosted image, build a versioned tag in your own namespace:

```sh
docker build --build-arg VERSION=<published-tag> -t <your-namespace>/untisplus-proxy:<published-tag> .
docker push <your-namespace>/untisplus-proxy:<published-tag>
```

A local build covers the local platform. Do not overwrite the canonical
multi-platform `latest` with it.

GitHub Actions publishes the canonical versioned images when a version tag is
pushed. The `dev` branch publishes `untisplus/untisplus-proxy:dev` after CI.
Its status response includes the commit used for the build.

---

## GitHub Actions (CI/CD)

Three workflows live in `.github/workflows/`:

| Workflow | Trigger | What it does |
|---|---|---|
| `ci.yml` | pull requests, pushes to `main`/`dev`, and called by the release | `gofmt`, `go vet`, `go build`, the full `go test ./...` suite, the admin UI runtime check, and `go test -race` for `internal/store` and `internal/proxy` |
| `docker.yml` | pull requests and pushes to `main`/`dev` | builds and smoke-tests the hardened image for `linux/amd64` **without pushing**, so a broken Dockerfile fails the PR instead of the release |
| `release.yml` | pushes to `dev` and tags matching `v*` | runs `ci.yml` and publishes the image. Version tags also create a GitHub release with generated notes. |

Failures show on the pull request and in the repository's **Actions** tab. To
make a red run block merging, enable branch protection for `main` and require
the `CI / Test` and `CI / Race detector` checks.

The `Docker` workflow also has a manual **Run workflow** option to build both
architectures without pushing, which validates the exact release build without
publishing an image.

### Required secrets

Add these under **Settings → Secrets and variables → Actions**. The publish job
uses the `DOCKER_TOKEN` environment, so either:

- create an environment named `DOCKER_TOKEN` and add both as **environment
  secrets** (this repository's setup), or
- add both as **repository secrets**.

| Secret | Value |
|---|---|
| `DOCKERHUB_USERNAME` | Docker Hub account that owns `untisplus/untisplus-proxy` |
| `DOCKERHUB_TOKEN` | Docker Hub **access token** with Read & Write (not the account password) |

`GITHUB_TOKEN` is provided automatically; the release job uses it to create the
GitHub release (`contents: write`). No other secrets are needed — tests are
self-contained and never read `.env`.

### Cutting a release

Push `main` first, then push the tag:

```sh
git switch main
git pull --ff-only
git push origin main
git tag v1.14.0
git push origin v1.14.0
```

That tag push runs the full CI gate, publishes
`untisplus/untisplus-proxy:v1.14.0` and `:latest` for `linux/amd64` and
`linux/arm64`, and creates the `v1.14.0` GitHub release. The tag is passed to
the build as `VERSION`, so `/status` reports it (`-version` is the flag that
sets the reported value).

The Docker build is a multi-arch buildx build. The `linux/arm64` binaries are
cross-compiled on the native amd64 builder (CGO is disabled), so both
architectures finish in roughly the same time instead of running the compiler
under QEMU. Docker layer and Go module caches are stored in the GitHub Actions
cache and reused on later runs.

To retry a failed release, open **Actions → Release → the run → Re-run all
jobs**. The Docker push is idempotent, and an existing GitHub release is left
alone rather than failing the rerun.

`scripts/release.sh` runs the local gate and submits one release tag to this
same pipeline. It does not publish an image directly. Both architectures are
smoke-tested at the tagged version before publication; prereleases do not
replace `latest`.

---

## The release gate

`scripts/release.sh` runs `go vet`, `go build`, the full tests and the dashboard
check, optionally backs up the database, then pushes only the selected release
tag. A clean committed checkout is required for shipping. GitHub Actions owns
the tested multi-platform image publication and GitHub release.

```sh
VERSION=v2.0.0 ./scripts/release.sh                           # gate, then submit tag
VERSION=<published tag> ./scripts/release.sh                      # explicit tag
PUSH=0 ./scripts/release.sh                                   # local gate only
VERSION=v2.0.0 BACKUP_DB=data/untis.db ./scripts/release.sh   # back up first
PUSH=0 BACKUP_DB=data/untis.db ./scripts/release.sh           # local gate + backup
```

| Env | Default | Meaning |
|---|---|---|
| `VERSION` | exact git tag, else `dev` | release tag; an explicit version is required for shipping |
| `PUSH` | `1` | set to `0` for the local gate without tag submission |
| `BACKUP_DB` | unset | live database to back up before shipping |
| `BACKUP_KEEP` | `7` | automatic backups to keep |

The script is additive on purpose: do not pre-patch the tag or README inside it,
so it fails loudly and pinpoints exactly which step is broken. The format check
is intentionally **not** a `gofmt` gate — some Go toolchain builds rewrite `''`
in comments to typographic quotes, which would produce spurious diffs;
vet/build/test are the local helper’s gates. GitHub CI additionally checks
`gofmt` and runs the race detector. CI currently triggers on `main` and `dev`, pull
requests and reusable workflow calls. A push still needs a successful run before release.

---

## Backups

The database holds every account secret, calendar token and notification
subscription, and upgrades run schema migrations that cannot be undone. Take a
copy before every deploy:

```sh
untisctl backup                       # data/untis.db.untis-backup-<UTC>.db
untisctl backup --out /mnt/nas/untis.db
untisctl backup --keep 7              # prune to the 7 newest automatic backups
```

`backup` uses SQLite's `VACUUM INTO`: safe to run against a live server, does
not block readers, and produces a single self-contained file with no `-wal`
sidecar. It refuses to overwrite an existing file, and `--keep` only prunes
files carrying the automatic `.untis-backup-<timestamp>.db` name of that same
database.

A backup command succeeding is not a completed restore drill. Before promotion,
restore a backup into a separate data directory and isolated instance, verify
accounts/settings and a read-only timetable flow, then document the rollback
steps. Stop the target instance before replacing its database; never overwrite
a live production database with a test copy.

Replay passwords/shared secrets and calendar tokens are sensitive database
contents. Restrict access to the data directory and backups; the application
stores replay credentials in plaintext. Protect host storage appropriately.
Provision the intended first administrator using `UNTIS_ADMIN`, `-admin` or
`untisctl`; login never promotes an account. The image now uses UID/GID
`10001:10001`, and the supplied compose files use a read-only root filesystem,
no Linux capabilities, no-new-privileges and a temporary `/tmp`.

After a fresh database or an intentional beta reset, an operator can provision
the first dashboard administrator using the exact upstream login:

```sh
docker compose exec untis-proxy untisctl -db /data/untis.db users admin --user YOUR_USERNAME
```

Replace `untis-proxy` if your Compose service has a different name, and replace
`YOUR_USERNAME` with the upstream login. The
administrator can then open `/admin/login` and enter a current WebUntis
authenticator code. WebUntis validates the code upstream and UntisPlus issues
its own session. The code alone does not enrol a reusable credential for later
background fetches.

**Upgrade existing bind mounts before restarting:** take a database backup, stop
the target instance, and make its data directory and database/WAL files writable
by UID/GID `10001:10001`. Restrict directory access to the operator and this user.
Do not apply ownership changes to unrelated stack directories. A rollback image
must also have access to the directory. The store creates/restricts database and
backup files to owner-only mode (`0600`); replay credentials remain plaintext.

Run `CONTAINER_RUNTIME=podman scripts/check-container.sh <image>` (or use Docker,
the default) to test non-root/read-only startup and a disposable database restore.
The smoke test has networking disabled and never contacts upstream. For an
actual backup, restore into an isolated instance before approving production.

Notification delivery validates every resolved address and dials a checked IP,
including on redirects and later DNS resolutions. Environment HTTP proxies are
not used for delivery. Internal Docker ntfy servers require the explicit
`UNTIS_ALLOW_PRIVATE_TARGETS=true` opt-in; only enable it when notification
creators are trusted to reach that network.

---

## Reading the log

`bin/untis-server.log` by default, appended across restarts:

| prefix | what it shows |
|---|---|
| `[intern] /WebUntis/jsonrpc_intern.do?…&m=<method> body=…` | every self-authenticating call the app made, with its full body |
| `[public] /WebUntis/jsonrpc.do?… method=<method> user=<name>` | `jsonrpc.do` calls: method and account only, the body stays out of the log (it can carry messages) |
| `[intern] class-scoped <method>: <user> -> <teacher>` | an editor's class-scoped call that was re-authenticated as the teacher source |
| `[notify] …` | change fan-out; a non-2xx receiver status is logged here |
| `[multi-school] auto-registered school "…"` | a school seen for the first time |

The `class-scoped` line is the quickest way to confirm an editor is actually
being boosted: if you do not see it, the user does not hold `editor` (check
`untisctl perms list`).

---

## Health and monitoring

Open **System settings → Timetable tools** in the admin dashboard to see
per-school polling, reconstruction coverage, and 24-hour notification
delivery timing. The timer starts when the proxy detects and queues a change
and ends when the outbox records the delivery as sent. The panel can also check
for class timetable changes immediately, resume reconstruction, or rebuild
it from the start of the school year.

```
GET /status     # cheap liveness probe
GET /healthz    # 200 when pools are current or access-limited; 503 for stale/failed polls
```

`/healthz` answers 200 while the proxy is serving and every school with a
non-empty pool has a recent known outcome, and 503 when a poll is stale or has a
non-permission failure. A recent explicit Untis access denial is reported in
`access_limited`: the account may still sign in and read its own timetable, but
the school/account does not allow the pooled class view. Point your container
healthcheck at `/healthz`, and use `/status` for liveness.

What `/healthz` does **not** return is the per-school detail: school name, class
count, scan progress, poll counters. That used to be public JSON, and anyone who
could reach the hostname got the whole picture in one unauthenticated GET. The
public probe now returns only the verdict and the shape — `status`, `uptime_sec`,
how many schools are watched, how many are behind, and how many have a confirmed
access limit. The reasons are withheld too,
because some of them quote class counts.

The full view is on the gated listener. It includes an `accessLimited` flag per
school, and Prometheus exposes the matching `untis_school_access_limited` gauge:

```sh
docker run -p 127.0.0.1:9109:9109 ... \
  -metrics-addr :9109          # inside a container
untis-server -metrics-addr 127.0.0.1:9109 ...   # on the host
curl -s 127.0.0.1:9109/healthz   # the per-school detail
curl -s 127.0.0.1:9109/metrics   # Prometheus text
```

That address serves `/healthz` and `/metrics` and nothing else, so a bind to
loopback or a private network is the whole access control — no credentials to
distribute, and it cannot be reached from outside by accident. Omit
`-metrics-addr` and neither endpoint exists.

`run.sh` polls `/healthz` and prints the code it got.

---

## Ops troubleshooting

**"I can't log into the dashboard"** — nearly always the database path, not the
permission: `isAdmin` reads the `users.admin` column of whatever `-db` points at.
See [the database path trap](#the-database-path-trap).

**"Everyone reports as not an admin"** — same cause: the running process is on
a fresh empty database where no row has `admin` set. Confirm with
`ls -l /proc/$(pgrep -x untis-server)/fd | grep '\.db'`.

**"Nothing gets delivered to my webhook/ntfy"** — check the `[notify]` lines.
A non-2xx receiver status is logged there. Remember ntfy JSON must be posted to
the server **root**, not `/<topic>` — see
[ntfy push](README.md#ntfy-push).

**"The absence editor is empty in the app"** — this is an identity problem, not
a deployment one. See
[the editor section](README.md#the-absencelesson-editor-needs-a-teacher-identity).
