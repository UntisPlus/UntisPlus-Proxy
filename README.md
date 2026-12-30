# untis-proxy

> Current status (2026-11-23): security hardening under validation; **production approval pending**.
> See [Production readiness review](docs/PRODUCTION-READINESS.md) for confirmed
> blockers, test evidence, and the distinction between committed and pending fixes.

[![CI](https://github.com/UntisPlus/UntisPlus-Proxy/actions/workflows/ci.yml/badge.svg)](https://github.com/UntisPlus/UntisPlus-Proxy/actions/workflows/ci.yml)

A Go reverse-proxy in front of WebUntis. It lets the **BetterPlus-Android** app
log in once and then:

- pool all users' classes so **every class timetable is available to everyone**
  (no per-user WebUntis grant needed),
- **reconstruct teacher / room / subject timetables** from the pooled class data,
- produce **iCal calendar subscription URLs for any element** — class,
  personal/student, teacher, room, subject,
- detect **timetable changes** and push them to the app via a live SSE stream,
- push the same changes to **ntfy** and **webhooks** so nothing depends on the
  app being open,
- accept the **base32 shared secret itself** at login (no need to type a live
  6-digit TOTP).

It is multi-school: the first login from a school it has never seen registers
that school — own pool, recon, caches, change polling — with no restart. An
admin can **block** a school or switch off new-school auto-registration from
the dashboard, so a school you do not serve cannot use the proxy.

> **Hosting, Docker, the tunnel, backups and troubleshooting live in
> [`DEPLOYMENT.md`](DEPLOYMENT.md).** This file is about what the proxy does and
> how to use it.

---

## Table of contents

- [How it works](#how-it-works)
- [Configuration](#configuration)
- [Permissions](#permissions)
- [Admin dashboard](#admin-dashboard)
- [Change detection](#change-detection)
- [Webhooks](#webhooks)
- [ntfy push](#ntfy-push)
- [API endpoints](#api-endpoints)
- [Calendar subscriptions](#calendar-subscriptions)
- [`untisctl` — operator CLI](#untisctl--operator-cli)
- [Provisioning new students](#provisioning-new-students)
- [Internals worth knowing](#internals-worth-knowing)
- [Docs](#docs)

---

## How it works

Upstream timetable visibility depends on the school account and its permissions. The proxy works around that by **pooling** instead of
escalating:

1. **Pooling.** Every user automatically donates their class to the pool on
   login when its effective **Share timetable with the pool** permission allows it. The pool is the union of all donated
   classes, and each pooled class is fetched with its owner's student key.
2. **Reconstruction.** A teacher, room or subject timetable is not stored
   anywhere by WebUntis. It is *reconstructed* by scanning the pooled classes
   and collecting every period where that element appears. This is what the
   `recon` permission grants.
3. **Forwarding (boosted).** Where reconstruction is not wanted, a request can
   instead be re-authenticated as a *saved teacher account* and forwarded raw.
   That is what the `boosted` permission grants — and it is also the identity
   used to unlock the app's editing UI (see
   [the editor section](#the-absencelesson-editor-needs-a-teacher-identity)).
4. **Change detection.** Every `-poll-interval` (60s by default) the proxy
   re-fetches each pooled class, diffs it against the last stored snapshot, and
   bumps a per-class version. Diffs are persisted and fanned out.

The school-wide **name catalog** used by the admin pickers and `untisctl`
lookups is kept in a separate table from the reconstructed element set, so it
never leaks into the list of elements a user is offered.

---

## Configuration

Every flag is also settable as an `UNTIS_*` env var (`-recon-refresh` →
`UNTIS_RECON_REFRESH`), which is how the compose files configure the container.
Precedence is **command-line flag > environment > built-in default**. A
malformed value is logged and falls back to the default rather than taking the
process down at boot.

| Flag | Default | Meaning |
|------|---------|---------|
| `-addr` | `:8509` | listen address |
| `-db` | `untis.db` | sqlite database path — **relative to the working directory** |
| `-server` | *(empty)* | fallback upstream host — normally left empty, since the host is auto-resolved per school via WebUntis school search |
| `-school` | **required** | school login name (the key data is stored under); no default — the proxy refuses to start without it |
| `-env` | `dev` | deployment mode: `dev` / `beta` / `prod` |
| `-version` | build version | reported build version; compiled in by the release build, so the image needs no version variable |
| `-ttl` | `5m` | freshness of the class timetable response and day caches |
| `-poll-interval` | `60s` | how often the change-detector polls each class |
| `-ntfy-base` | `https://ntfy.sh` | ntfy server for push delivery (any ntfy, incl. self-hosted) |
| `-ntfy-app-link` | `untis://setschool` | where an ntfy tap opens; `{school}` and `{classId}` are substituted, so the default launches the mobile app |
| `-public-base` | — | externally reachable base URL (scheme+host) used for click-through links where a web page is wanted instead of the app |
| `-login-max-attempts` | `5` | rejected logins per account or client address inside `-login-window` before lockout; `0` disables the limiter |
| `-login-window` | `15m` | login counting window *and* lockout duration |
| `-technik-full-history` | off | serve the synthetic Technik class its entire stored history instead of the requested range |
| `-calendar-token-max-days` | `0` | hard maximum token age; `0` means never expires |
| `-calendar-token-rotate-days` | `0` | replace calendar tokens older than this many days (changes the subscription URL); `0` means manual rotation only |
| `-retention-days` | `0` | delete finished-homework flags and private absence notes older than this many days; `0` keeps them forever |
| `-metrics-addr` | *(empty)* | bind address for the Prometheus endpoint; empty means `/metrics` is not served at all |
| `-admin` | — | comma-separated usernames bootstrapped as admins once |
| `-year-start` / `-year-end` | auto | school-year bounds |
| `-recon-refresh` | `21` | days a class's recon scan horizon may lag before it is re-enumerated |
| `-recon-rescan` | off | re-enumerate every pooled class from scratch at startup instead of resuming |

> **`-db` is the one flag that bites people.** The default is `untis.db`
> *relative to the working directory*, so starting the server from the repo root
> without `-db` silently creates and uses a brand-new empty database. Nothing
> then looks like a permission problem — the admin, boost and editor flags are
> simply absent, and the dashboard reports "not an admin" for everyone. Use
> `-db data/untis.db` or `scripts/run.sh`. See
> [`DEPLOYMENT.md`](DEPLOYMENT.md#the-database-path-trap).
The upstream host for a school is **auto-resolved** via WebUntis'
`searchSchool` API, so `-server` is only a fallback and is normally left empty.
The **school name** is the identifier for sessions, the class pool, recon, perms
and calendar tokens, so keep it consistent with the database you migrated — it is
also the one flag with no default, because guessing it would serve the wrong
school.

---

## Permissions

See [Basic, inherited-group exceptions and read-only diagnostics](docs/BASIC-AND-COMPATIBILITY.md)
for the clean upstream-read preset and per-person default controls.

For cancellation analytics JSON/exports, feature master switches, permission preview,
Technik action permissions and account-type admission rules, see
[Analytics and access controls](docs/ANALYTICS-AND-ACCESS.md).

Access is resolved from capability groups, account roles, role defaults, and
optional direct grants. In the dashboard, use **Permissions** to assign groups
to people, choose default groups for students, teachers, staff, and other
accounts, or create a custom group. People receive the groups configured for
their role plus any groups assigned directly to them. **People** is for account
and dashboard-admin management.

Account-type defaults inherited from the global configuration are labelled
**Shared default** in the school view. They are displayed for reference there;
changing them globally is an advanced action. Removing a school-specific
default never removes a global default from other schools.

The group editor exposes every supported permission separately. Each row has
**Leave unchanged**, **Allow**, and **Block**, plus an explanation under the info
icon. Ntfy creation and management are independent permissions; calendar link
creation is separate for personal, class, teacher, room, subject, and Technik
feeds. These permissions control user self-service; dashboard administrators
continue to use the administrative endpoints.

Save a new group with no automatic audience to assign it individually, or pick
an account type or **Everyone in this school**. Everyone includes existing and
future authenticated accounts, including account types not classified yet.
Editing a custom group replaces its rules in one transaction. Built-in groups
are copied to create an editable custom group, so startup migration cannot
reset your custom choices. Direct person grants take priority over assigned
groups; assigned groups take priority over account-type defaults. Within a
level, a block takes priority over an allow.

Teacher-account timetable permissions currently cover all available elements
of the selected kind; per-class, per-room, and per-teacher allowlists are not yet
implemented. Parent/staff defaults require school-specific person-type mappings.
WebUntis administrator admission rules require verified upstream identity
metadata and are not inferred from the local dashboard-admin flag.

**Share timetable with the pool** controls whether an account contributes its
class timetable. It is separate from viewing shared timetables. Use the group
editor or the checkbox in a person's access details to opt out. Pool membership,
source selection and reconstruction exclude opted-out accounts. A class stays
shared if another account still contributes it, and separately granted teacher
account access remains independent. Opting out does not delete upstream data or
remove the account's own timetable access. Existing student/teacher baselines
keep sharing enabled until it is explicitly disabled.

Guardian accounts retain the linked people returned by upstream separately from
the login identity. A guardian-style account whose account-level person differs
from its linked students uses guardian defaults and reads those children's
timetables through its own upstream account. Children are not added as pool
accounts. Account warnings shows the linked children; an absent account-level
class is not treated as a student enrolment failure for recognised guardians.

Built-in groups cover everyday student and teacher access, reconstructed
timetables, extended timetable access through an authorized staff account,
class record editing, and proxy-created Technik events. The effective access
view explains which capabilities a person receives. Less common capability
rules, server gates, role mappings, and direct grants are under **Advanced
permission settings**.

Absence reads (`getStudentAbsences2017`) are available by default; write
methods require the relevant editing capability and the upstream account's own
authorization. Being an admin of this proxy does not by itself grant write
access to Untis.

The `untisctl perms` commands and the older `/admin/perms` endpoints remain for
compatibility with existing installations and scripts. For new configuration,
use capability groups and role defaults in the dashboard or the `/admin/v2`
access endpoints.

> `getStudentAbsences2017` takes only `startDate`, `endDate`,
> `includeExcused` and `includeUnExcused` — **no `id` or `type`**; the student is
> identified by the auth block. **Omitting the two `include` flags makes it
> return an empty list with no error**, which reads exactly like "this student has
> no absences". Probe-verified 2026-10-01: an account with three absences returns
> 0 without the flags and 3 with them. `getAbsences`, `getAbsences2017`,
> `getOwnAbsence` and `getPersonAbsence` all return `-32601 Method not found` on
> this school — an earlier version of this README wrongly listed two of them.

Ask the server what you currently have with `GET /me`:

```json
{"username":"Jdoe","level":"recon",
 "permissions":{"recon":true,"boosted":false,"editor":false}}
```

### Recon scans resume, they do not restart

After a class is scanned, the reached date is persisted per class, so a restart
(or a school added later) only continues where the last sweep stopped. A class is
re-scanned once its stored horizon is more than `-recon-refresh` days behind the
target, which is what picks up newly added timetable. Partial sweeps merge into
the known element set; a full sweep replaces it, so elements that disappear from
every pooled class disappear from the pickers too.

`GET /admin/recon` (or the dashboard's recon section) reports scan progress per
school, and `POST /admin/recon/rescan` forces a complete sweep of every pooled
class without waiting for a restart. Boot with `-recon-rescan` to do the same
once at startup.

---

## Admin dashboard

Embedded single-page UI at **`/admin`**, gated by an admin session
(`users.admin`). New administrators land in the setup guide until onboarding is
complete. **Permissions** creates access groups from ready-made access sets,
sets defaults by account type, and assigns groups to individual people;
**People** manages dashboard administrator access and links each account to its
group assignments. Operational areas cover pool, tokens, schools, search,
webhooks, ntfy topics, outage alerts, recon, student events, event absences,
room maps, and the delivery outbox.

The login page uses the WebUntis authenticator flow, does not store the
username/code in browser storage, and routes incomplete setups to onboarding.
Admin changes and sign-out use same-origin checks; sign-out revokes the active
proxy session.

The **Account warnings** page lists incomplete saved registration details and
explains the next steps. Its authentication overview includes every account,
showing token/shared-secret only, password only, both, or neither. It exposes
only presence flags, never credential values, and distinguishes enrolled
background credentials from a live upstream verification. Missing student
classes and unclear identities are review items, not automatic deletion rules.

The People list marks accounts that still need app enrolment before background
fetching works. Signing in with an OTP creates a session. When the app keeps the
key on the device, it can still request a student's own timetable or class, or
a teacher's own timetable, with a fresh code and the corresponding permissions. Background
fetching requires an enrolled credential. For app key sign-in, JSON-RPC error
`-8526` indicates a proxy account-type login denial. Check the school and
server-wide rules in **Permissions → Feature switches & login rules**.

For a client that explicitly offers key enrolment, use the proxy's
`getUserData2017` login with the current numeric `auth.otp` and a matching
reusable `auth.key`. The proxy keeps the key local and saves it after upstream
accepts the code and the school admits the account. BetterUntis also supports
entering the key in the password field during manual account setup. If upstream
rejects it as a password, the proxy enrols it only after a separate successful
app login. Upstream requests for a second factor are preserved. A login that
sends only `auth.otp` can use an existing enrolment, but cannot create one.

Explicit per-account absence/lesson write denials also protect that account
when another person uses it as a saved teacher source. Timetable reads remain
available. Accounts with unknown or unrelated person types are excluded from
teacher source selection. Identity lookup chooses the active WebUntis person,
which may differ from the first person linked to a parent account.

`GET /admin/outbox` reports the notification-delivery backlog — counts by state
plus the most recent destinations that gave up, with their error. `/admin/status`
carries the same counts as an `outbox` object. The public `/healthz` and
`/status` never include this detail.

`GET /admin/audit?school=&limit=` returns the append-only admin audit trail that
the dashboard's **Audit trail** section renders: who changed what, when, for
which school. Token actions name the subscribed element instead of the token, so
reading the trail never hands out a live credential.

- All element pickers (class / **student** / teacher / room / subject) are
  fuzzy-searchable — no raw ids in the UI.
- Bootstrap the first admin with `untisctl users admin --user evan` (or
  `-admin evan` at boot).
- The ntfy table has a **test** button per topic that publishes a real test
  notification and reports the receiver's HTTP status. The test carries the same
  `title` / `tags` / `click` fields a real change does — including the sample
  digest — so a green test means the notification will actually *render*, not
  just that the socket is open.

Users can self-service subscriptions at `/api/webhooks` and `/api/ntfy`. The
target vocabulary is the calendar mint's — own class, personal, teacher, room,
subject (the element families gated by recon/boosted/staff), or school-wide for
editor/boosted/admin — and `GET /api/notifications/options` lists exactly what
the caller may watch. Both list endpoints return only the caller's own rows.

### Anonymous access

The proxy's read-only `#anonymous#` account is controlled by two layers:

- **Per school:** the **anonymous login** switch in the Schools table. On by
  default; turning it off refuses the upstream `#anonymous#` login and every
  capability for that school.
- **Deployment-wide:** the **Anonymous access** switches. They are off by
  default, so an existing deployment keeps its historical read-only behaviour.

| Capability | Effect when enabled |
|---|---|
| **classes** | Permit class targets exposed by the school’s detected/overridden anonymous profile. This does not grant proxy-pooled or reconstructed supplements. |
| **ntfy** | Create / list / test / delete ntfy subscriptions for allowed upstream class targets. |
| **webhooks** | Create / list / test / delete webhook subscriptions for allowed upstream class targets. |
| **live changes** | Poll `/api/timetable/changes` and open `/api/timetable/stream` for allowed upstream class targets. |

All four are **off by default**. Enabling a proxy feature does not expand the
set of targets upstream exposes to anonymous accounts. Enabled capabilities are
deployment-wide; only the login switch is per school. Anonymous sessions can
**never mint calendar links**. A public ICS token is a credential that outlives
the session and would bypass the anonymous login switch, so the calendar
endpoints require a stored account.

```sh
untisctl anonymous list              # global capability matrix
untisctl anonymous grant classes     # enable allowed anonymous class targets
untisctl anonymous revoke classes    # disable anonymous class feature access
untisctl anonymous grant ntfy        # also: webhooks, changes
```

The dashboard API for the global switches is `GET /admin/anonymous` and
`POST /admin/anonymous/{classes|ntfy|webhooks|changes}` with
`{"enabled":true|false}`; the per-school login is
`POST /admin/schools/{school}/anonymous`.

Anonymous sessions never create a stored user. They share one `#anonymous#`
owner per school, so subscriptions created anonymously are visible to other
anonymous sessions of that school; that is the cost of having no account.
Anonymous targets are limited to classes the change poller actually maintains,
and personal/teacher/room/subject targets stay unavailable.

Full reference: [`docs/ADMIN-WEBHOOKS-NTFY.md`](docs/ADMIN-WEBHOOKS-NTFY.md).

---

## Change detection

```
GET /api/timetable/changes?since=<version>   # pollable diff
GET /api/timetable/stream                    # SSE live stream
```

The server polls each pooled class every `-poll-interval`, diffs it against the
last stored snapshot, bumps the class version, and persists the change rows.

The poll window covers the current school week (Monday to Sunday) and extends
to `today+4` when that reaches further; on Mondays it starts on the Sunday just
gone so weekend changes are still diffed. That is the same range the app asks
for, so the poller's fresh fetch also warms the class timetable cache: the first
open of the day is answered from memory instead of waiting for the school
server. The window slides forward at midnight. The proxy remembers how far each
class's window has reached and stores lessons that appear only because a new day
entered the window as baseline data, not as changes. Without that, every
subscriber got a burst of "new lesson" notifications at midnight (01:00/02:00
local when the container runs in UTC). A lesson whose date was already inside the
observed window is still reported normally, so real upstream edits are never
hidden.

Both endpoints require a session. With no target parameter the stream keeps the
legacy app contract: the caller's own timetable (class changes checked against
their personal timetable, plus the private student-events counter), falling
back to their class for a session-only account. An explicit target narrows it:

| Query parameter | Stream target |
|---|---|
| *(none)* | personal, or the caller's class when there is no person id |
| `classId=5000` | that class |
| `personal=true` or `personId=N` | the caller's own timetable |
| `teacherId=N` / `roomId=N` / `subjectId=N` | changes whose rows name that element |
| `schoolWide=true` | every class in the school (editor/boosted/admin) |

Element streams fire only for elements **mentioned by the changed rows**, not for
every element in the class, and each element is notified once per change no
matter how many periods reference it. A changed or removed lesson also wakes the
element it is leaving, so a room move notifies both the old and the new room.
`schoolWide` is explicit on purpose: a parameterless request must never silently
escalate from one class to a whole school.

Payload:

```json
{"event":"change","school":"testschool","classId":5000,"version":7,
 "elementType":"CLASS","elementId":5000,
 "summary":"1 added, 1 removed",
 "digest":{"summary":"…","message":"…"},
 "changes":[…]}
```

`elementType`/`elementId` name the subscription target (empty/0 for
school-wide). The stream emits `event: snapshot` on connect, then `event: change`
per detected change, and `event: student-events` for the caller's own Technik
counter — on every target, since that signal is private to the session user.
This is what the Android app subscribes to.

**The digest** is the human-readable rendering of the same diff
(`Thu 01.10. 09:50–10:35 · Physik · room 12-14 → 01-Aula · TchrA · Substitution:
…`), used as the `message` of every ntfy notification and the
`X-Untis-Summary` header of every webhook.

---

## Webhooks

On every detected change, JSON is POSTed to configured URLs with:

- an optional HMAC-SHA256 signature in `X-Untis-Signature`,
- a single-line human summary in `X-Untis-Summary`,
- the full change payload as the body.

Each webhook targets **any element** (class / student / teacher / room / subject)
or is **school-wide**. It fires when the matching element is involved: the class
id, the student's class, or the teacher/room/subject name appearing in the
changed rows.

Deliveries are **durable**: each one is queued in the same transaction that
records the new timetable version, so a detected change is never silently
dropped, and it survives a restart. A failing destination retries with backoff
(30s doubling to a 15m cap, 8 attempts) and is then marked dead — visible via
`GET /admin/outbox` — while other destinations for the same change are unaffected.
See [docs/ADMIN-WEBHOOKS-NTFY.md](docs/ADMIN-WEBHOOKS-NTFY.md#delivery-reliability).

Creating a subscription is **idempotent for its destination** (owner, target and
URL; for ntfy, owner, target, topic and server). POSTing the same destination
twice returns the existing row instead of creating a second one, so a retried
request cannot double-deliver, and re-posting a webhook with a new secret rotates
that secret in place. A different URL/server or target is a different
subscription.

---

## ntfy push

Change events are fanned out to ntfy topics using the same per-element targeting
as webhooks; each notification names its element in the title
(`Timetable change — student Test Student`).
Student-targeted notifications include verified personal lessons. For example,
changes to an elective group outside the student's timetable are skipped.

**The JSON envelope is posted to the ntfy server *root*, not to `/<topic>`.**
This is an ntfy requirement, and getting it wrong fails silently: ntfy accepts a
POST to `/<topic>` with HTTP 200 and then stores the entire body as the message
*text*, so the reader sees raw JSON and the `title`/`tags`/`click` fields are
discarded. Posting to the root with the topic in the body is what makes the
notification render. See [the ntfy docs](https://docs.ntfy.sh/publish/#publish-as-json).

| Field | Value |
|---|---|
| `topic` | the topic name, as configured |
| `title` | names the target element |
| `message` | the human-readable digest |
| `tags` | `calendar` (and `white_check_mark` on tests) |
| `click` | `-ntfy-app-link` (default `untis://setschool`), with `{school}` / `{classId}` substituted — a tap opens the app |
| `priority` | default |

The default server is `-ntfy-base` (`https://ntfy.sh`); any topic can override it
with its own `baseUrl` for a self-hosted ntfy. Overrides are stored with trailing
slashes trimmed, so the dashboard cannot list two rows that are the same
subscription.

> **One push per destination.** Rows that resolve to the same server+topic are
> collapsed, so a class-wide change that matches both a `CLASS` row and a
> `STUDENT` row for that topic still produces one notification. Rows with a
> different topic or server are separate destinations, and each one delivers.

Tapping a notification opens `-ntfy-app-link`, which defaults to the mobile
app's own scheme (`untis://setschool`). `{school}` and `{classId}` are
URL-escaped and substituted before publishing. Set it to an `https://` URL if you
would rather land on a web page. An empty value keeps the built-in app-scheme
default, so a blank flag cannot silently disable taps.

### Login rate limiting

The key/password and OTP login endpoints count rejected attempts per account and
per client address. Five failures inside `-login-window` (15 minutes by default)
lock that key out for the rest of the window; the response is the usual
authentication error plus `Retry-After`. Successful logins clear the account
counter but not the address counter, so one valid account cannot whitewash a
spray from the same host. The counter is in-process and per-key — a brute-force
brake, not a distributed quota. Set `-login-max-attempts 0` to turn it off; only
upstream rejections count, so an Untis outage does not lock anyone out.

### Outage alerts

The dashboard's **Outage alerts (ntfy)** section (API: `/admin/outage-ntfy`)
sends an ntfy push when the class poller stops reaching Untis and another when
it recovers. Choose **all schools** to be told whenever any registered school is
down (the message names each one), or one school to watch only that school.

The trigger is **poll health**, not recon progress: the latest poll failed, no
poll has ever succeeded, or the last successful poll is more than ten minutes
old. A school with no pooled classes is ignored, and a blocked school is never
polled or alerted. The failure must persist for three minutes before the down
alert fires, so a single timeout does not page anyone; the recovery alert is sent
once and a sustained outage does not repeat. Each subscription can use its own
ntfy server (`baseUrl`), and every row has a **test** button.

```sh
curl -X POST /admin/outage-ntfy -d '{"topic":"untis-outages"}'
curl -X POST /admin/outage-ntfy -d '{"school":"myschool","topic":"untis-myschool"}'
```

---

## API endpoints

The [versioned OpenAPI contract](internal/proxy/static/openapi-v1.json) is
served at `GET /api/openapi/v1.json`. It covers `GET /api/v1/timetable/changes`,
including the [error codes](docs/APP-INTEGRATION.md#polling-diff-api) clients can
use to distinguish a successful empty result from a failed refresh.

**Status and health** (unauthenticated, for containers and monitoring)

```
GET /status      # cheap liveness probe
GET /healthz     # 200 when pools are current or access-limited; 503 for stale/failed polls
GET /me          # the signed-in user's effective permission level
```

`/metrics` is deliberately not in that list. The Prometheus endpoint labels every
series with the school name and reports the pool size and poll counters beside
it — not secrets, but a free inventory of the deployment. It used to be a bare
route on this handler, so anyone who could reach a public hostname got all of it
in one unauthenticated GET. It is now off unless you ask for it, and then it
listens somewhere else entirely:

```sh
untis-server -metrics-addr 127.0.0.1:9109 ...   # scrape from the host
docker run -p 127.0.0.1:9109:9109 ...          # inside a container
```

It serves `/metrics` and the detailed `/healthz`, and nothing else.

`/healthz` is on the public handler because a healthcheck needs it, but it
returns only the verdict and the shape — `status`, `uptime_sec`, how many schools
are watched, how many are behind, and how many have a confirmed Untis access
limit. The per-school detail it used to return
(school name, class count, scan progress, poll counters) was public JSON, and the
reason strings quote class counts, so both moved to the gated listener along with
`/metrics`. `/status` names no school and stays as it is.

`/healthz` reports per school the pooled class count, how far the recon scan has
covered through the target horizon, poll counters, and how long ago the last
**successful** class poll was. A recent explicit access denial is reported as
`accessLimited`; it means the school/account cannot read a pooled class and does
not by itself mean the login is dead. Other failed or stale polls remain degraded.

**Session and school selection.** The app logs in through
`/WebUntis/jsonrpc_intern.do?school=<name>&m=<method>` and gets a `JSESSIONID`
cookie; all `jsonrpc.do` calls then run on that session. `?school=` picks the
school on the login request.

**Subscriptions and changes**

```
GET  /api/timetable/changes?since=<version>[&sinceEvents=<eventVersion>]
GET  /api/timetable/stream
GET  /api/notifications/options                  # what you may watch (mirrors the app)
GET  /api/webhooks        /api/webhooks/{id}     # self-service, own rows only
GET  /api/ntfy            /api/ntfy/{id}         # self-service, own rows only
```

**Homework completion** (session-authenticated; the viewer comes from the session
cookie and never from the request body)

```
GET  /api/homework/flags                  # this student's own flags
POST /api/homework/done  {"homeworkId":123,"done":true}
```

The same flags also arrive enriched on the homework the app already reads: every
`homeWorks[]` entry in a `getHomeWork2017` or `getPeriodData2017` response gains
`done` (bool) and `doneAt` (RFC3339 or null), next to the untouched teacher-owned
`completed`. Untis's `completed` is the teacher's mark and is never written
through the proxy, so a student can answer for themselves without ever overwriting
a teacher. Writes are idempotent, and an enrichment that changes nothing returns
the upstream bytes unchanged.

**Absence notes** (session-authenticated, same contract)

```
GET  /api/absence/notes[?school=<name>]     # this student's own notes
POST /api/absence/notes   {"absenceKey":300001,"note":"bring workbook"}
POST /api/absence/notes   {"absenceKey":300001,"note":""}   # clears the note
```

Every entry in a `getStudentAbsences2017` response gains a private `note` and a
`derived` block (weekday, date, class name, reason text, and the subject of the
lesson the absence displaced where that is unambiguous). Upstream `text` is the
*teacher's* comment and `excuse.text` is upstream's own excuse text — neither is
touched, and the student's note is a separate field.

**Technik / custom events** (admin-authored, one student at a time)

```
GET    /api/admin/events?username=<name>            # admin: list one student's events
POST   /api/admin/events                           # admin: create
PATCH  /api/admin/events/{id}                      # admin: edit (partial)
DELETE /api/admin/events/{id}                      # admin: remove
```

An admin can put an entry on one student's own timetable — a Technik slot, a
meeting, any dated entry with a time. It is served on that student's
`getTimetable2017`, on their `/week/{token}` page and in their `.ics` feed, and on
**no** class, teacher, room or subject feed: those have no viewer, so there is no
identity to key an event on.

Events reach a client as extra periods in `result.timetable.periods`, carrying a
`customEventId` (the stable event id) and a `customRevision`. The `isCustom`
marker the official app uses is deliberately **not** sent — a class view is shared
by a whole group, so an editor's private event has no place there — and a client
tells an event from a real lesson by the presence of `customEventId`. The `id` is
negative (`customEventIDSpace` − event id) and **does not change when the event is
edited**; the revision is reported separately in `customRevision`. In the `.ics`
feed they carry a `custom-`-prefixed UID and a `SEQUENCE` that rises on edit.
`TRANSP:TRANSPARENT` marks them as not occupying the time.

Deleting an event removes it from every future fetch but **does not retract it
from calendars that already hold it** — see
[docs/APP-INTEGRATION.md](docs/APP-INTEGRATION.md#technik--custom-events) for why
no cancellation is pushed. Admins manage events in the dashboard's *Student
events* section. Each edit bumps a per-student counter exposed as `eventVersion`
on `/api/timetable/changes` and as a `student-events` SSE frame, so the student
is told to refetch; those signals deliberately bypass the shared webhook and ntfy
topics, which the whole class can see.

In **Events & Absences**, use the student and room dropdowns to select event
targets or filter attendance. For a custom CSV, choose the separator, header
record and first data record. Assign a column or fixed value to each destination
field, preview the rows, then save. Each row targets one student. Event absence
rows match that student's existing appointment by date and title, optionally
narrowed by room/start time, or by date and appointment key. An omitted absence
time uses the event time. Imports create proxy events and update local event
registers. The Technik export button still supports the original export format.
See the [CSV mapping guide](docs/EVENTS-CSV-IMPORT.md) for an example, supported
fields, permissions and API details.

**Notes are private to the student, by construction.** They are stored per viewer
and are only ever attached to an absence whose own `studentId` matches the
session. `getStudentAbsences2017` is not a class-scoped method, so it is never
replayed as a boosted teacher, and no editor or teacher response has a code path
to a note lookup. An absence with no `studentId`, or one belonging to a different
student, is passed through completely undecorated.

**Calendar**

```
POST   /api/calendar/token         # request a calendar subscription token
GET    /api/calendar/options       # what you can subscribe to (mirrors the app)
GET    /api/calendar/tokens        # the tokens you created
PATCH  /api/calendar/{token}       # change a token's lookahead window (days)
DELETE /api/calendar/{token}       # revoke one of your tokens
POST   /api/calendar/{token}/rotate # replace one of your tokens (new URL)
GET    /api/calendar/{token}.ics   # the iCal feed (Outlook/Google subscribe)
GET    /week/{token}               # mobile week/month page for the same token (no app needed)
GET    /week/{token}.csv            # the same window as CSV (?view=month&month=YYYY-MM or ?from=YYYY-MM-DD)
```

**Admin** — `/admin` (UI), `/admin/login`, and the `/admin/*` JSON API
(users, perms, pool, tokens, schools, webhooks, ntfy, recon, status, outbox,
events).

---

## Calendar subscriptions

`POST /api/calendar/token` requires a logged-in session. Exactly one target:

| Field | Access | Description |
|---|---|---|
| `{"classId": 5000}` | pool members (or boosted/staff) | class timetable |
| `{"classId": 2000000000}` | techniker | the synthetic **Technik** aggregate class (union of everyone's events) |
| `{"personal": true}` | self | your own personal student timetable |
| `{"personId": 5006}` | self (must be your own person id) | student timetable — same as `personal`, explicit id form (used by the dashboard student picker) |
| `{"teacherId": 123}` | recon, boosted, or staff | teacher timetable (reconstructed) |
| `{"roomId": 456}` | recon, boosted, or staff | room timetable (reconstructed) |
| `{"subjectId": 789}` | recon, boosted, or staff | subject timetable (reconstructed) |

Optional: `{"timezone": "Europe/Berlin"}` and `{"days": 30}` (lookahead, clamped to 365).

`GET /api/calendar/options` returns exactly what the caller may subscribe to,
mirroring the masterData visibility the proxy sets at login: everyone gets the
pooled classes and their personal timetable; a recon user also gets the
teachers/rooms/subjects the scan enumerated; a boosted or staff account gets
every element; a techniker also gets the Technik class. `GET /api/calendar/tokens`
lists only the caller's own subscriptions, and `DELETE`/`PATCH /api/calendar/{token}`
revoke or re-scope one of them (owner-checked).

It returns a stable URL:

```
https://<host>/api/calendar/7aff8e9dd4707fde8c992c3902be0c96.ics
```

Paste that into **Outlook → Add calendar → From internet** (or iCloud/Google).
`/week/{token}` renders a rolling seven days server-side — no JavaScript, no
app, no subscription — resolving names the same way the feed does and marking
`entfällt`, `Vertretung` and `Klausur` when the school server reports them, so a
parent can just bookmark the URL. Prev/next arrows move a week at a time;
`?view=month` swaps to a month grid (with `?month=YYYY-MM` navigation), and the
same window downloads as CSV from the visible `CSV` link. The `iCal-Datei
herunterladen` link is a one-shot `.ics` download, distinct from the subscription
URL. The token is the credential, exactly like the `.ics` feed.

**Token rotation.** `POST /api/calendar/{token}/rotate` (owner only) mints a new
token and deletes the old one atomically; the subscription URL changes, so the
old link stops working immediately. The dashboard exposes the same action as
`POST /admin/tokens/{token}/rotate`. Auto-rotation is opt-in:
`-calendar-token-rotate-days N` replaces tokens older than N days on a daily
sweep, and `-calendar-token-max-days N` is a separate hard expiry. Both default
to off, because rotation silently breaks every calendar client that still holds
the old URL.

**Timing:** the server re-fetches at most `-ttl` (5 min) stale. Calendar
providers re-subscribe on their own schedule (often hours), so expect calendar
edits to appear well after the change-detection stream, which fires within one
`-poll-interval` (~60s).

The dashboard's token tab can mint a student token from its **student search**
picker; `untisctl calendar student` does the same from the CLI.

---

## `untisctl` — operator CLI

A single tool to manage the database (perms, users, pool, tokens, status)
instead of stacking flags. It edits the SQLite DB directly, so it can run against
a live server's data file.

```sh
go build ./cmd/untisctl
./untisctl -db data/untis.db <command>
```

### users — accounts and secrets

```sh
untisctl users list
untisctl users add --user Asmith --secret <base32-key> --method key
untisctl users add --user X --secret <password> --method password
untisctl users admin --user evan        # grant admin (or --off to revoke)
untisctl users remove --user Asmith     # also removes secret, perms, personal tokens
untisctl users check                   # live login test for every stored account,
                                       # each against the school saved on that account
untisctl users check --remove-classless # also delete accounts the API reports without a class
```

Users store either a password (`method=password`) or a **base32 TOTP secret**
(`method=key`, 16 chars, e.g. `<REDACTED-TOTP-SEED>`). The server logs these
accounts into WebUntis on their behalf.

**Paste-the-secret login:** at the `keyLogin`/`getUserData2017` login you may
paste the **base32 shared secret itself** where the 6-digit TOTP goes — the
proxy derives the live code and validates it upstream, then remembers the secret
so the account is replayable afterwards. A rejected/foreign paste never
overwrites a stored key (it is only persisted after the real server accepts the
login).

**Retained password:** when an app enrolls an account it sends the account's
real Untis password to `getAppSharedSecret` (upstream answers with the TOTP
secret). The proxy keeps that password too, in the `secrets` table beside the
key (`secrets.password`), for replay by the proxy and privileged local tooling; the dashboard API exposes only credential-presence flags. It is stored in
plaintext — WebUntis needs the password itself to replay a login — and only when
a client actually sends it; an account that only ever uses the TOTP flow has no
password on record. `untisctl users add --method password` and the admin UI store
it the same way. `dumpcreds` prints both the key and the password.

### perms

See [Permissions](#permissions).

```sh
untisctl perms default list                  # current new-user default set
untisctl perms default grant recon           # add a default permission
untisctl perms default revoke boosted        # remove one
untisctl perms default clear                 # no defaults
```

### anonymous — deployment-wide capabilities

```sh
untisctl anonymous list                      # classes, ntfy, webhooks, changes
untisctl anonymous grant classes             # enable allowed anonymous class targets
untisctl anonymous revoke webhooks           # disable one capability
```

These are global by design. The anonymous **login** stays per school and is
toggled from the dashboard's Schools table.

### pool — classes

```sh
untisctl pool list   # pooled classes + their owner account
```

A class is in the pool as soon as any user belongs to it (`class_id` set).

### calendar — calendar subscriptions

```sh
untisctl calendar list                                # all tokens
untisctl calendar create --class 5000                 # class timetable
untisctl calendar create --teacher Müller             # teacher (fuzzy name)
untisctl calendar create --room Aula                  # room (fuzzy name)
untisctl calendar create --subject BIO                # subject (fuzzy name)
untisctl calendar create --personal --user jdoe     # personal timetable
untisctl calendar student --user jdoe               # student timetable (interactive DB user picker)
untisctl calendar revoke <tok>                        # revoke one
untisctl tokens list                                  # alias for calendar list
untisctl tokens revoke <tok>                          # alias for calendar revoke
```

Fuzzy name lookup: exact match → substring match → Levenshtein suggestions.
Numeric IDs pass through directly. Ambiguous matches list all candidates.

### totp — one-time codes / QR for a key account

```sh
untisctl totp Asmith              # current 6-digit code + seconds left
untisctl totp Asmith --scan       # otpauth:// URI + ANSI QR (needs qrencode)
```

Flags are accepted in any position (`totp Asmith --scan`). Reads the account's
base32 secret from the DB and computes the live RFC-6238 code — handy for the app
login when you don't have an authenticator handy.

### recon — rebuild the teacher/room/subject registry

The background scan enumerates the elements that appear in the pooled classes'
timetables. When that registry is empty, stale, or was built while the wrong
classes were pooled, run a sweep directly instead of waiting for the next boot:

```sh
untisctl -school example-school recon --mode slow          # resume, one fetch at a time, 1s apart
untisctl -school example-school recon --mode hard          # resume, 8 fetches at once
untisctl -school example-school recon --mode hard --full   # ignore saved horizons, start at the school year
untisctl -school example-school recon --mode hard --full --dry-run   # size only, no requests/writes
untisctl -school example-school recon --mode slow --concurrency 2 --delay 250ms
```

`--mode hard` is the fastest way to fill a stale registry but puts the most load
on the school server; `--mode slow` is the safe default while users are active.
Both print a live percentage; `--full` starts every class at the year start
instead of resuming from its saved scan horizon. Each class is fetched in
<=2-week chunks, and a failed class does not advance its saved horizon, so the
next run retries it.

The command reads and writes the SQLite file directly. A **running server keeps
its own in-memory element registry**, so restart the proxy (or use the
dashboard's recon rescan) for a CLI sweep to become visible; the next boot loads
the persisted set immediately.

### status — database stats

```sh
untisctl status
# users, pool size, recon element counts, perms rows, token count
```

### backup — restorable copy of the database

```sh
untisctl backup                       # data/untis.db.untis-backup-<UTC>.db next to the live file
untisctl backup --out /mnt/nas/untis.db
untisctl backup --keep 7              # keep the 7 newest automatic backups
```

The database holds every account secret, calendar token and notification
subscription, and upgrades run schema migrations that cannot be undone, so take
a copy before every deploy. `backup` uses SQLite's `VACUUM INTO`: safe against a
live server, non-blocking for readers, and the result is a single
self-contained file with no `-wal` sidecar. It refuses to overwrite an existing
file, and `--keep` only prunes files carrying the automatic
`.untis-backup-<timestamp>.db` name of that same database.

---

## Provisioning new students

Once per person, provision their WebUntis account into the DB so the proxy can
authenticate as them (becomes a pool owner / can log in):

1. Add the account with `untisctl users add` (key or password).
2. Optionally grant reconstruction perms with `untisctl perms grant ...`.
3. `untisctl users check` to confirm the stored logins actually work.

The seed tool (`cmd/seed`) does the same from a `credentials.txt` INI-style file
and also fills in `person_id` / `class_id` by logging in live.

---

## Internals worth knowing

These are the two things that make the app's editor work, and both are
counter-intuitive enough to be worth writing down.

### The absence/lesson editor needs a teacher identity

The app builds its absence editor (and the per-lesson editing sheet) from
`getPeriodData2017`. Upstream answers that method with the **class roster, the
class register, the absence state and the per-period `can` capabilities only when
the request authenticates as a teacher**. The identical call made with a student
identity comes back with an empty answer:

| field of a `getPeriodData2017` result | as a student | as a teacher |
|---|---|---|
| `referencedStudents` | `0` | class size |
| `studentIds` / `classRoles` | `0` | class size / entries |
| `absences` | `null` | the actual entries |
| `can` | `READ_HOMEWORK`, `READ_PERIODINFO` | includes `READ_STUD_ABSENCE`, `WRITE_STUD_ABSENCE`, `READ/WRITE_CLASSREGEVENT`, … |

So an editor's screen comes up **empty** unless that call is made as a teacher —
no `can` rewrite can fix it, because the data itself is withheld. `classScopedMethods`
in `internal/proxy/proxy.go` lists the class-scoped methods (`getPeriodData2017`
plus the absence/lesson writes) that are therefore **re-authenticated as the
boosted teacher source for users holding `editor`**, on both the
self-authenticating `jsonrpc_intern.do` path and the session `jsonrpc.do` path.

This is deliberately narrow:

- **Personal data stays personal.** Everything else — the user's own timetable,
  their own absences, `getUserData2017` — keeps running on the requester's own
  account. The editor flag widens *editing*, it never turns a personal read into
  somebody else's.
- **Only editors are lifted.** A non-editor's `getPeriodData2017` is forwarded
  with their own account, so nobody reaches class data they were not granted.
- **A write still needs the permission upstream grants it.** Routing through the
  teacher lets the write succeed for someone who legitimately holds `editor`; it
  does not grant a teacher more than the teacher already has.

### Capability rewriting

Upstream derives each period's `can` list from the account the request
authenticated as, and the app hides any UI whose capability is missing. The proxy
rewrites `can` on the way out (`internal/proxy/caps.go`):

- **`READ_LESSONTOPIC` is always added.** `text.lesson` is part of every period we
  already send, but a pooled class is fetched with the class owner's student
  key, whose capabilities are only `READ_HOMEWORK`/`READ_PERIODINFO` — without
  this the app shows teacher, class and room and silently hides the lesson topic.
- **Every non-`READ_` capability is dropped unless the user holds `editor`.** A
  boosted user is forwarded through a *teacher* account, which returns the full
  teacher capability set; without the rewrite the app would offer editing on
  classes the user only has read access to. The server-side write-method gate
  refuses those calls regardless, so this only removes dead buttons — and with
  `editor` they come back unchanged.

In the app, classes are always shown; **teacher/room/subject element types are
hidden unless the user has recon or is boosted** (the masterData `displayAllowed`
flags are set from the user's effective access). For a recon user the flags are
also restricted to the elements the pooled classes actually reference, so the
app's pickers offer only elements that can be reconstructed.

---

## Troubleshooting

**"The app calls nothing for absences"** — check the log before concluding the
app is broken. The absence editor is fed by `getPeriodData2017`, and a screen
that stays empty is usually the student-vs-teacher identity issue described
above, not a missing call. To confirm an editor is actually being boosted, the
log prints `[intern] class-scoped <method>: <user> -> <teacher>`; if you do not
see it, the user does not hold `editor`. See
[`DEPLOYMENT.md`](DEPLOYMENT.md#reading-the-log) for the log format.

**"I can't log into the dashboard"** is nearly always the database path, not the
permission — see [the `-db` note](#configuration) and
[`DEPLOYMENT.md`](DEPLOYMENT.md#the-database-path-trap).

**"My ntfy notification showed up as raw JSON"** — the envelope was posted to
`/<topic>` instead of the server root; see [ntfy push](#ntfy-push).

---

## Docs

Everything is in a `.md` file in this repository. Reference material first —
those describe how the current code behaves and are kept in step with it.

| Doc | Read it for |
|---|---|
| [`docs/AUDIT-2026-11-24.md`](docs/AUDIT-2026-11-24.md) | account boundaries, runtime optimization and release changes |
| [`DEPLOYMENT.md`](DEPLOYMENT.md) | running it, Docker, the tunnel, `-metrics-addr`, backups, the log, ops troubleshooting |
| [`docs/ANALYTICS-AND-ACCESS.md`](docs/ANALYTICS-AND-ACCESS.md) | teacher cancellation reports, feature switches, and terminal smoke test |
| [`docs/EVENTS-CSV-IMPORT.md`](docs/EVENTS-CSV-IMPORT.md) | room and student dropdowns, CSV mapping, previews and import API |
| [`docs/APP-INTEGRATION.md`](docs/APP-INTEGRATION.md) | the contract for a client that wants live changes |
| [`docs/ADMIN-WEBHOOKS-NTFY.md`](docs/ADMIN-WEBHOOKS-NTFY.md) | full `/admin/*` API, ntfy, multi-school |
| [`docs/GOD-API-PLAN.md`](docs/GOD-API-PLAN.md) | the Basic/Reconstruction/Boosted/Editor permission tiers and planned upstream API coverage |

Design records — shipped, kept because the reasoning behind each decision is
still load-bearing:

| Doc | Read it for |
|---|---|
| [`docs/PLANNED-FEATURES.md`](docs/PLANNED-FEATURES.md) | the decisions behind personal homework done, private absence notes, per-student Technik events, and the notification-delivery outbox |

Then the checklists. These are **dated records of test passes, not living
specs** — a `[x]` means it passed on the date it was run against the version named
in its heading, not that it passes today. Re-run them rather than trusting a tick,
and check the version before comparing output.

| Doc | Read it for |
|---|---|
| [`FEATURE-CHECKLIST.md`](FEATURE-CHECKLIST.md) | what is implemented, and when |
| [`MANUAL-QA-CHECKLIST.md`](MANUAL-QA-CHECKLIST.md) | the manual pass, step by step — **the one to follow for a new deploy** |
| [`TESTING-CHECKLIST.md`](TESTING-CHECKLIST.md) | API surface walk-through, coverage checklist |

Two conventions, so a stale number cannot quietly pass as current:

- Anything version-specific is written as **`<published tag>` or `dev`**, never a
  literal tag. `dev` in `/status` means the version was not compiled in; a real tag
  means it was.
- Anything about **which endpoints are public** is asserted from the public
  address. `/status` and `/healthz` are there; `/metrics` and the per-school
  health detail are not, unless `-metrics-addr` is set. See
  [`DEPLOYMENT.md`](DEPLOYMENT.md#health-and-monitoring).
