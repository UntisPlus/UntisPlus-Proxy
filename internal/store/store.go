package store

import (
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"untis-proxy/internal/access"

	_ "modernc.org/sqlite"
)

// norm normalizes a username so the same account is always keyed identically
// regardless of how the client capitalizes it (usernames are case-insensitive).
func norm(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

// eventKey is the key a hand-authored student event is filed under. It is `norm`
// plus a German fold of the umlauts, because a short name an admin types in the
// transit calendar ("Gruen") and the same student's login ("grün") differ only
// in how the umlaut was spelled. Folding both sides to "grun" is what lets an
// imported event reach a student whose login the import could not see yet.
//
// It is deliberately separate from `norm`: the users table is keyed by the exact
// login, and widening that key would risk two distinct accounts collapsing into
// one. Only the proxy-owned events table, which no login ever queries directly,
// is addressed by this looser key.
func eventKey(username string) string {
	folded := norm(username)
	return umlautFolder.Replace(folded)
}

// umlautFolder folds the umlaut spellings that differ between a typed short name
// and an Untis login. "ae"/"oe"/"ue" are left alone: folding them to the base
// vowel too would merge genuinely different accounts ("mueller" and "müller"),
// which is a worse failure than a missed match.
var umlautFolder = strings.NewReplacer(
	"ä", "a",
	"ö", "o",
	"ü", "u",
	"ß", "ss",
)

// userCols lists the users table columns in scan order (scanUser/scanUserRow).
const userCols = "id,username,password,method,person_id,person_type,class_id,class_name,email,display_name,created_at,last_seen,school,admin"

type User struct {
	ID          int64
	Username    string
	Password    string
	Method      string // "password" or "key"
	PersonID    int64
	PersonType  int64
	ClassID     int64
	ClassName   string
	Email       string
	DisplayName string
	School      string
	Admin       bool
	CreatedAt   time.Time
	LastSeen    time.Time
}

type Class struct {
	ID   int64
	Name string
}

// ClassToken binds an opaque calendar subscription token to a school and
// either a class (ClassID > 0) or a personal student timetable (PersonID > 0).
type ClassToken struct {
	Token       string
	School      string
	ClassID     int64
	PersonID    int64
	ElementType string
	ElementID   int64
	Timezone    string
	Days        int
	CreatedAt   int64
	LastAccess  int64
	CreatedBy   string
}

type Store struct {
	db *sql.DB
}

// underTest reports whether this process was started by `go test`. A test binary
// defines the -test.* flag set, which nothing else does.
func underTest() bool {
	return flag.Lookup("test.v") != nil
}

// Open opens (creating if needed) the sqlite database at path.
//
// Under `go test` the path must live in a temporary directory. Tests get their
// database from t.TempDir(), which is removed when the test finishes, so a test
// can neither leave rows behind for the dashboard to display nor write to the
// real database by passing a repo-relative path such as "data/untis.db". The
// check is the guard rather than a cleanup step: a test that quietly targeted
// production data would otherwise be invisible until someone noticed a stray
// calendar token in the admin UI.
func Open(path string) (*Store, error) {
	if underTest() {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		tmp, err := filepath.Abs(os.TempDir())
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(abs, tmp+string(filepath.Separator)) {
			return nil, fmt.Errorf("refusing to open %q under test: a test database must live in a temporary directory (t.TempDir()), not in %s", path, tmp)
		}
	}
	// Create/restrict the file before SQLite opens WAL sidecars. SQLite inherits
	// the database mode for them; credentials must never default to world-readable.
	if path != ":memory:" {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		chmodErr := file.Chmod(0o600)
		closeErr := file.Close()
		if chmodErr != nil {
			return nil, chmodErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	// _txlock=immediate makes a write transaction take the write lock when it
	// begins, so the busy timeout applies there. With the default deferred
	// transaction, a writer that starts after another writer has committed is
	// handed SQLITE_BUSY on the upgrade, which no busy handler can retry
	// without risking deadlock.
	db, err := sql.Open("sqlite", path+
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	// WAL lets readers proceed while the poller writes, so a single connection
	// no longer has to serialize timetable reads behind every snapshot
	// transaction. More than one writer still serializes at SQLite's write
	// lock, with busy_timeout absorbing the wait.
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		username TEXT NOT NULL UNIQUE,
		password TEXT NOT NULL DEFAULT '',
		method TEXT NOT NULL DEFAULT 'password',
		person_id INTEGER NOT NULL DEFAULT 0,
		person_type INTEGER NOT NULL DEFAULT 0,
		class_id INTEGER NOT NULL DEFAULT 0,
		class_name TEXT NOT NULL DEFAULT '',
		email TEXT NOT NULL DEFAULT '',
		display_name TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0,
		last_seen INTEGER NOT NULL DEFAULT 0,
		school TEXT NOT NULL DEFAULT '',
		admin INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		return nil, err
	}
	// PoolContains and OwnerForClass run on every class timetable request and
	// filter by class_id, so without this the users table is scanned in full per
	// request. The composite keeps the school discriminator in the same index
	// so a multi-school deployment can still resolve one class cheaply.
	if _, err = db.Exec(`CREATE INDEX IF NOT EXISTS users_class_school
		ON users (class_id, school)`); err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS secrets (
		username TEXT NOT NULL PRIMARY KEY,
		secret TEXT NOT NULL,
		password TEXT NOT NULL DEFAULT '',
		updated_at INTEGER NOT NULL
	)`)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS perms (
		username TEXT NOT NULL,
		feature TEXT NOT NULL,
		allowed INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (username, feature)
	)`)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS recon_elements (
		el_type TEXT NOT NULL,
		el_id INTEGER NOT NULL,
		PRIMARY KEY (el_type, el_id)
	)`)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS recon_scan (
		school TEXT NOT NULL,
		class_id INTEGER NOT NULL,
		scan_until TEXT NOT NULL,
		PRIMARY KEY (school, class_id)
	)`)
	if err != nil {
		return nil, err
	}
	// element_names is the school-wide name catalog from the upstream master
	// data. It is deliberately separate from recon_elements, which holds only
	// the elements the pooled classes actually reference: mixing them made
	// "reconstructed" mean "every element the school has", so every teacher and
	// room showed up as selectable while most of them had no data to load.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS element_names (
		el_type TEXT NOT NULL,
		el_id INTEGER NOT NULL,
		school TEXT NOT NULL DEFAULT '',
		name TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (el_type, el_id)
	)`)
	if err != nil {
		return nil, err
	}
	// LookupElement filters by type and school; the primary key alone only gets
	// the type prefix, so this index keeps the lookup from scanning every name
	// of a type.
	if _, err = db.Exec(`CREATE INDEX IF NOT EXISTS element_names_type_school
		ON element_names (el_type, school)`); err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS schools (
		school TEXT NOT NULL PRIMARY KEY,
		added_at INTEGER NOT NULL DEFAULT 0,
		last_seen INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS settings (
		key TEXT NOT NULL PRIMARY KEY,
		value TEXT NOT NULL DEFAULT ''
	)`)
	if err != nil {
		return nil, err
	}
	// migration: permissions granted to a user the first time the proxy sees
	// them. Recon is the shipped default because it unlocks the reconstructed
	// teacher/room/subject views without handing out raw teacher-account
	// forwarding. INSERT OR IGNORE keeps an admin's later choice intact.
	for _, kv := range []struct{ key, value string }{
		{SettingDefaultPermRecon, "1"},
		{SettingDefaultPermBoosted, "0"},
		{SettingDefaultPermEditor, "0"},
		{SettingDefaultPermTechniker, "0"},
	} {
		if _, err := db.Exec(`INSERT OR IGNORE INTO settings (key, value) VALUES (?, ?)`, kv.key, kv.value); err != nil {
			return nil, err
		}
	}
	// proxy_sessions keeps the app logged in across a proxy restart. The cookie
	// is the app's only credential once the login handshake is done, so losing
	// this table turned every deploy into a forced re-login on every phone.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS proxy_sessions (
		id TEXT NOT NULL PRIMARY KEY,
		username TEXT NOT NULL,
		class_id INTEGER NOT NULL DEFAULT 0,
		expires INTEGER NOT NULL
	)`)
	if err != nil {
		return nil, err
	}
	if err := addColumnIfMissing(db, "proxy_sessions", "user_id", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS webhooks (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		school TEXT NOT NULL DEFAULT '',
		class_id INTEGER NOT NULL DEFAULT 0,
		url TEXT NOT NULL,
		secret TEXT NOT NULL DEFAULT '',
		enabled INTEGER NOT NULL DEFAULT 1,
		created_by TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS ntfy_topics (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		school TEXT NOT NULL DEFAULT '',
		class_id INTEGER NOT NULL DEFAULT 0,
		topic TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 1,
		created_by TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		return nil, err
	}
	// Outage alerts are deliberately a separate table from ntfy_topics: they are
	// not timetable-change subscriptions, and mixing them into the change-delivery
	// matching code would make an outage topic look like a timetable target. An
	// empty school is the "all schools" scope.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS outage_ntfy (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		school TEXT NOT NULL DEFAULT '',
		topic TEXT NOT NULL,
		base_url TEXT NOT NULL DEFAULT '',
		enabled INTEGER NOT NULL DEFAULT 1,
		created_by TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS outage_ntfy_identity
		ON outage_ntfy (school, topic, base_url)`)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS class_tokens (
		token TEXT NOT NULL PRIMARY KEY,
		school TEXT NOT NULL,
		class_id INTEGER NOT NULL DEFAULT 0,
		person_id INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		last_access INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS timetable_versions (
		school TEXT NOT NULL,
		class_id INTEGER NOT NULL,
		version INTEGER NOT NULL DEFAULT 0,
		observed_start TEXT NOT NULL DEFAULT '',
		observed_end TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (school, class_id)
	)`)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS timetable_changes (
		school TEXT NOT NULL,
		class_id INTEGER NOT NULL,
		period_id INTEGER NOT NULL,
		kind TEXT NOT NULL DEFAULT 'ADDED',
		start TEXT NOT NULL DEFAULT '',
		end TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		room TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		mod_ver INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (school, class_id, period_id)
	)`)
	if err != nil {
		return nil, err
	}
	// Absence enrichment reads a class's periods over a date range once per
	// response. The primary key cannot serve that (it leads with period_id), and
	// the range predicate on start needs its own index to avoid scanning every
	// period of the school.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS timetable_changes_range
		ON timetable_changes (school, class_id, start)`); err != nil {
		return nil, err
	}
	// notification_outbox makes delivery survive a failed send. One row per
	// destination, written inside the same transaction that stamps the new
	// class version, so a change can never be committed without a delivery
	// being queued for it.
	//
	// Per-destination rows, not one row per change: a single class change fans
	// out to every matching webhook and ntfy topic, and if delivery were
	// retried as one unit then one permanently broken destination would replay
	// the whole fan-out forever — the same duplicate-notification failure the
	// re-notification flood in v1.4.4 was.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS notification_outbox (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		school TEXT NOT NULL,
		class_id INTEGER NOT NULL,
		version INTEGER NOT NULL,
		dest TEXT NOT NULL,          -- 'webhook' or 'ntfy'
		dest_id INTEGER NOT NULL,    -- row id in webhooks / ntfy_topics
		payload TEXT NOT NULL,       -- exact bytes to send
		state TEXT NOT NULL DEFAULT 'pending', -- pending | sending | dead
		attempts INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0,
		next_attempt_at INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		return nil, err
	}
	if _, err = db.Exec(`CREATE INDEX IF NOT EXISTS notification_outbox_pending
		ON notification_outbox (state, next_attempt_at, id)`); err != nil {
		return nil, err
	}
	// admin_audit is the append-only trail of administrative mutations. It is
	// separate from the event-register log because it covers the dashboard as a
	// whole: users, permissions, subscriptions, tokens and events.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS admin_audit (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		at INTEGER NOT NULL DEFAULT 0,
		actor TEXT NOT NULL DEFAULT '',
		school TEXT NOT NULL DEFAULT '',
		action TEXT NOT NULL DEFAULT '',
		target TEXT NOT NULL DEFAULT '',
		detail TEXT NOT NULL DEFAULT ''
	)`)
	if err != nil {
		return nil, err
	}
	if _, err = db.Exec(`CREATE INDEX IF NOT EXISTS admin_audit_recent
		ON admin_audit (id DESC)`); err != nil {
		return nil, err
	}
	// homework_done is the student's own "I finished this" flag, kept by the
	// proxy rather than upstream on purpose: Untis' own `completed` field is
	// the teacher's decision for the whole class, so writing it would either
	// fail or overwrite a teacher's judgement. Keyed by the upstream homework id
	// and by viewer, so two students in the same class never see each other's
	// answers on a shared timetable URL.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS homework_done (
		school TEXT NOT NULL,
		username TEXT NOT NULL,
		hw_id INTEGER NOT NULL,
		done_at INTEGER NOT NULL,
		PRIMARY KEY (school, username, hw_id)
	)`)
	if err != nil {
		return nil, err
	}
	// absence_notes is the student's own private note on one absence. There is no
	// upstream field for it: an absence carries `text`, which is the *teacher's*
	// comment, and `excuse.text`, which is upstream's own excuse text. Neither can
	// be reused, so the note lives here. Keyed by the upstream absence id and by
	// viewer, so a note is never visible on another student's record.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS absence_notes (
		school TEXT NOT NULL,
		username TEXT NOT NULL,
		absence_key INTEGER NOT NULL,
		note TEXT NOT NULL DEFAULT '',
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (school, username, absence_key)
	)`)
	if err != nil {
		return nil, err
	}
	// student_events is one hand-authored event on one student's schedule, created
	// by an admin. Upstream has no such concept — a Technik appointment, a study
	// group, a doctor's slot — so the row is entirely proxy-owned.
	//
	// Keyed by viewer and never by class: these events belong to a person, and a
	// class token has no viewer, so a class-wide feed must not show them. Two
	// students on the same timetable therefore never see each other's events, even
	// though the underlying lessons are shared.
	//
	// revision is a per-row counter rather than reusing updated_at, because an .ics
	// client compares SEQUENCE to decide whether a VEVENT changed, and two edits
	// within the same second would otherwise be indistinguishable to it.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS student_events (
		event_id INTEGER PRIMARY KEY AUTOINCREMENT,
		school TEXT NOT NULL,
		username TEXT NOT NULL,
		date TEXT NOT NULL,
		start_time TEXT NOT NULL,
		end_time TEXT NOT NULL,
		title TEXT NOT NULL,
		subject TEXT NOT NULL DEFAULT '',
		room TEXT NOT NULL DEFAULT '',
		teacher TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		created_by TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		revision INTEGER NOT NULL DEFAULT 1
	)`)
	if err != nil {
		return nil, err
	}
	// The range read is the only query that matters for serving, and it filters on
	// school, username and date.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS student_events_range
		ON student_events (school, username, date)`); err != nil {
		return nil, err
	}
	// A per-student counter, bumped on every edit. A poller cannot derive this from
	// the events themselves: a delete leaves no row behind, so a max(updated_at)
	// would not move and a client would never learn the event is gone. It is keyed
	// by school and username rather than shared through the class outbox, because a
	// class-visible counter would tell a classmate that someone else's schedule
	// changed.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS student_event_versions (
		school TEXT NOT NULL,
		username TEXT NOT NULL,
		version INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (school, username)
	)`)
	if err != nil {
		return nil, err
	}
	// event_absences is the techniker's local absence register for one
	// hand-authored appointment. Upstream has no record for a proxy event, so
	// there is nothing to write to Untis: a row here means "this student is
	// marked absent from this appointment" and its absence from the table means
	// present. The appointment is keyed by the fields every viewer sees
	// (date, times, title, subject, room, teacher, description) rather than by a
	// single event id, because one appointment is stored as one row per assigned
	// technician and they must all resolve to the same register.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS event_absences (
		school TEXT NOT NULL,
		appointment_key TEXT NOT NULL,
		date TEXT NOT NULL DEFAULT '',
		username TEXT NOT NULL,
		start_time TEXT NOT NULL DEFAULT '',
		end_time TEXT NOT NULL DEFAULT '',
		created_by TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (school, appointment_key, username)
	)`)
	if err != nil {
		return nil, err
	}
	// The absence register's "checked" flag, one per appointment, mirroring the
	// upstream absenceChecked the teacher submits. Kept apart from the per-student
	// rows so "nobody is absent" and "not yet checked" stay distinguishable.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS event_absence_checked (
		school TEXT NOT NULL,
		appointment_key TEXT NOT NULL,
		checked_by TEXT NOT NULL DEFAULT '',
		checked_at INTEGER NOT NULL,
		PRIMARY KEY (school, appointment_key)
	)`)
	if err != nil {
		return nil, err
	}
	// event_absence_log is the append-only audit trail for the register: every
	// mark, undo, edit and submit is written here and nothing here is ever
	// deleted, so the history of who recorded what survives even after the
	// register row itself is gone. It is the dashboard's changelog.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS event_absence_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		school TEXT NOT NULL,
		appointment_key TEXT NOT NULL DEFAULT '',
		date TEXT NOT NULL DEFAULT '',
		username TEXT NOT NULL DEFAULT '',
		action TEXT NOT NULL,
		detail TEXT NOT NULL DEFAULT '',
		actor TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	)`)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS event_absence_log_range
		ON event_absence_log (school, created_at)`); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS event_absences_range
		ON event_absences (school, date)`); err != nil {
		return nil, err
	}
	// migration: add person_id to class_tokens for older databases
	if err := addColumnIfMissing(db, "class_tokens", "person_id", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return nil, err
	}
	// migration: element_type/element_id/timezone for calendar token generalization
	if err := addColumnIfMissing(db, "class_tokens", "element_type", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	if err := addColumnIfMissing(db, "class_tokens", "element_id", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return nil, err
	}
	if err := addColumnIfMissing(db, "class_tokens", "timezone", "TEXT NOT NULL DEFAULT 'Europe/Berlin'"); err != nil {
		return nil, err
	}
	// migration: add name column to recon_elements for CLI fuzzy lookup
	if err := addColumnIfMissing(db, "recon_elements", "name", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	// migration: add school column to recon_elements for per-school element sets
	if err := addColumnIfMissing(db, "recon_elements", "school", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	// migration: names used to live in recon_elements, which also holds the
	// reconstructed-element sets. Move the catalog into its own table and drop
	// the polluted ids so the next recon sweep rebuilds the sets from the pooled
	// classes' real periods. Without this every school element looked
	// reconstructed - and therefore selectable in the app - while almost none of
	// them had a timetable to load.
	if err := migrateElementNames(db); err != nil {
		return nil, err
	}
	// migration: add days column to class_tokens for configurable lookahead
	if err := addColumnIfMissing(db, "class_tokens", "days", "INTEGER NOT NULL DEFAULT 30"); err != nil {
		return nil, err
	}
	// migration: track who created a calendar token
	if err := addColumnIfMissing(db, "class_tokens", "created_by", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	// migration: per-topic ntfy server override (empty = global default)
	if err := addColumnIfMissing(db, "ntfy_topics", "base_url", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	// migration: add school column to users for multi-school support
	if err := addColumnIfMissing(db, "users", "school", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	// migration: an admin can refuse a school that auto-registered from a login.
	// The row stays so the decision survives a restart and the school can be
	// unblocked from the dashboard.
	if err := addColumnIfMissing(db, "schools", "blocked", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return nil, err
	}
	// migration: per-school anonymous login switch. Enabled by default so the
	// behaviour of existing deployments does not change until an admin turns it
	// off for a school.
	if err := addColumnIfMissing(db, "schools", "anonymous", "INTEGER NOT NULL DEFAULT 1"); err != nil {
		return nil, err
	}
	// migration: add admin flag column to users
	if err := addColumnIfMissing(db, "users", "admin", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return nil, err
	}
	// migration: keep the account password next to the replay key so an account
	// that logs in by TOTP still has its password on record for later use
	if err := addColumnIfMissing(db, "secrets", "password", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	if err := addColumnIfMissing(db, "secrets", "school", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	// migration: target element (class/student/teacher/room/subject) for ntfy
	// topics and webhooks; class_id stays for legacy class-only rows
	if err := addColumnIfMissing(db, "ntfy_topics", "element_type", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	if err := addColumnIfMissing(db, "ntfy_topics", "element_id", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return nil, err
	}
	if err := addColumnIfMissing(db, "webhooks", "element_type", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	if err := addColumnIfMissing(db, "webhooks", "element_id", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return nil, err
	}
	// migration: teacher name column in the change snapshot so teacher-targeted
	// notifications can match a changed class
	if err := addColumnIfMissing(db, "timetable_changes", "teacher", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	// migration: remember the last date the polling window reached. The change
	// detector fetches [today-1, today+4], so at every midnight one new day
	// enters the window. Without this marker those lessons look exactly like
	// lessons that were just added upstream, and every subscriber gets a burst
	// of "new lesson" pushes once a day.
	if err := addColumnIfMissing(db, "timetable_versions", "observed_end", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	// migration: remember the first date the polling window reached. The window
	// start moves backwards when the app starts asking for a whole school week
	// (Monday..Sunday) instead of [today-1, today+4], or on Sunday/Monday when
	// the poller widens its range. Those newly visible earlier days are baseline
	// data, not lessons added upstream, exactly like a new far edge at midnight.
	if err := addColumnIfMissing(db, "timetable_versions", "observed_start", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, err
	}
	// migration: record the last time an account's reusable credential was used
	// to pull upstream data, separately from its last app login (last_seen).
	if err := addColumnIfMissing(db, "users", "last_pull", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return nil, err
	}
	// migration: WebUntis reports -1 for "no class". Normalize legacy rows so
	// no negative sentinel is treated as a real class donation.
	if _, err := db.Exec(`UPDATE users SET class_id=0, class_name='' WHERE class_id<0`); err != nil {
		return nil, err
	}
	// backfill: set element_type/element_id on existing tokens
	if _, err := db.Exec(`UPDATE class_tokens SET element_type='CLASS', element_id=class_id WHERE class_id>0 AND element_type=''`); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`UPDATE class_tokens SET element_type='STUDENT', element_id=person_id WHERE person_id>0 AND element_type=''`); err != nil {
		return nil, err
	}
	// backfill: legacy ntfy/webhook rows were class-targeted
	if _, err := db.Exec(`UPDATE ntfy_topics SET element_type='CLASS', element_id=class_id WHERE class_id>0 AND element_type=''`); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`UPDATE webhooks SET element_type='CLASS', element_id=class_id WHERE class_id>0 AND element_type=''`); err != nil {
		return nil, err
	}
	// Migration: a subscription is identified by who owns it, what it watches and
	// where it delivers — not by when it was created, and not by its secret. The
	// secret is mutable configuration: rotating it used to leave a second row
	// delivering to the same URL with a different signature. Two identical rows
	// only ever caused duplicate deliveries and two dashboard entries nobody
	// could tell apart, so collapse them before the identity index makes that
	// impossible to create again. The newest row survives so a rotated secret
	// wins over the old one. Outbox rows for the dropped duplicates are pruned
	// too: a queued delivery pointing at a row that no longer exists would
	// otherwise be replayed for a destination the user removed.
	if _, err := db.Exec(`DELETE FROM webhooks WHERE id NOT IN (
		SELECT MAX(id) FROM webhooks
		GROUP BY school, created_by, element_type, element_id, url)`); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM ntfy_topics WHERE id NOT IN (
		SELECT MIN(id) FROM ntfy_topics
		GROUP BY school, created_by, element_type, element_id, topic, base_url)`); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM notification_outbox
		WHERE (dest='webhook' AND dest_id NOT IN (SELECT id FROM webhooks))
		   OR (dest='ntfy' AND dest_id NOT IN (SELECT id FROM ntfy_topics))`); err != nil {
		return nil, err
	}
	// The unique indexes are what make AddWebhook/AddNtfyTopic idempotent under a
	// concurrent double-tap, not just sequential retries: SELECT-then-INSERT lets
	// two requests both find nothing and both insert.
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS webhooks_identity
		ON webhooks (school, created_by, element_type, element_id, url)`); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS ntfy_topics_identity
		ON ntfy_topics (school, created_by, element_type, element_id, topic, base_url)`); err != nil {
		return nil, err
	}
	if err := migrateAccessSchema(db); err != nil {
		return nil, err
	}
	// Seed shipped default permissions for fresh installs (v1.15 compat): recon on,
	// others off. INSERT OR IGNORE preserves explicit admin choices (including
	// cleared/disabled defaults stored as "0") across restarts.
	for _, kv := range []struct{ key, value string }{
		{SettingDefaultPermRecon, "1"},
		{SettingDefaultPermBoosted, "0"},
		{SettingDefaultPermEditor, "0"},
		{SettingDefaultPermTechniker, "0"},
	} {
		if _, err := db.Exec(`INSERT OR IGNORE INTO settings (key, value) VALUES (?, ?)`, kv.key, kv.value); err != nil {
			return nil, err
		}
	}
	st := &Store{db: db}
	if err := st.normalizeUsernames(); err != nil {
		return nil, err
	}
	if err := st.migrateAccessData(); err != nil {
		return nil, err
	}
	return st, nil
}

// normalizeUsernames merges accounts whose usernames differ only by case into a
// single lowercase-canonical account (usernames are case-insensitive). The most
// recently active variant wins for profile data; secrets and permission flags
// are merged across all variants.
func (s *Store) normalizeUsernames() error {
	rows, err := s.db.Query(`SELECT id,username,password,method,person_id,person_type,class_id,class_name,email,display_name,created_at,last_seen,school,admin
		FROM users ORDER BY last_seen DESC, id DESC`)
	if err != nil {
		return err
	}
	groups := map[string][]*User{}
	var order []string
	for rows.Next() {
		var u User
		var ca, ls int64
		var admin int
		if err := rows.Scan(&u.ID, &u.Username, &u.Password, &u.Method, &u.PersonID, &u.PersonType,
			&u.ClassID, &u.ClassName, &u.Email, &u.DisplayName, &ca, &ls, &u.School, &admin); err != nil {
			rows.Close()
			return err
		}
		u.Admin = admin != 0
		u.CreatedAt, u.LastSeen = time.Unix(ca, 0), time.Unix(ls, 0)
		key := norm(u.Username)
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], &u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	need := false
	for _, key := range order {
		g := groups[key]
		if len(g) > 1 || g[0].Username != key {
			need = true
			break
		}
	}
	if !need {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	merged := 0
	type mergedPerms struct {
		school string
		perms  map[string]bool
	}
	toSync := map[string]mergedPerms{}
	for _, key := range order {
		g := groups[key]
		if len(g) == 1 && g[0].Username == key {
			continue
		}
		// The first member is the most recently active (ORDER BY last_seen).
		best := g[0]

		// school and admin are not part of the profile data upstream reports,
		// so a merge must not drop the school association or demote an admin.
		// (Before this, re-inserting the merged row without these columns wiped
		// both, which looked like an account losing its registration/admin on
		// the next login that triggered a case merge.)
		if best.School == "" {
			for _, m := range g {
				if m.School != "" {
					best.School = m.School
					break
				}
			}
		}
		for _, m := range g {
			if m.Admin {
				best.Admin = true
				break
			}
		}

		// Merge secrets (newest non-empty wins) and perms (OR; boosted beats
		// recon in the impossible conflict case) across every variant. Keep the
		// password and school columns too: dropping them here used to strand the
		// canonical account with a school-less credential on the next login.
		var sec, secPass, secSchool string
		var secAt int64
		perms := map[string]bool{}
		for _, m := range g {
			var msec, mpass, mschool string
			var mat int64
			if err := s.loadSecretRow(tx, m.Username, &msec, &mpass, &mschool, &mat); err != nil {
				tx.Rollback()
				return err
			}
			if (msec != "" || mpass != "") && (sec == "" && secPass == "" || mat >= secAt) {
				sec, secPass, secSchool, secAt = msec, mpass, mschool, mat
			}
			if secSchool == "" && mschool != "" {
				secSchool = mschool
			}
			if err := s.loadPerms(tx, m.Username, perms); err != nil {
				tx.Rollback()
				return err
			}
		}
		if perms[FeatureRecon] && perms[FeatureBoosted] {
			perms[FeatureRecon] = false
		}

		// Drop every variant row (user + its secret + its per-user perms).
		for _, m := range g {
			if _, err := tx.Exec(`DELETE FROM users WHERE username=?`, m.Username); err != nil {
				tx.Rollback()
				return err
			}
			if _, err := tx.Exec(`DELETE FROM secrets WHERE username=?`, m.Username); err != nil {
				tx.Rollback()
				return err
			}
			if _, err := tx.Exec(`DELETE FROM perms WHERE username=? AND username<>?`, m.Username, globalPermUser); err != nil {
				tx.Rollback()
				return err
			}
			// clear v2 rows for any case variant username
			for _, q := range []string{
				`DELETE FROM user_cap_groups WHERE username=?`,
				`DELETE FROM user_cap_grants WHERE username=?`,
				`DELETE FROM user_cap_prefs WHERE username=?`,
			} {
				if _, err := tx.Exec(q, m.Username); err != nil {
					tx.Rollback()
					return err
				}
			}
		}

		// Reinsert one canonical lowercase account with the best profile data.
		best.Username = key
		admin := 0
		if best.Admin {
			admin = 1
		}
		if _, err := tx.Exec(`INSERT INTO users
			(username, password, method, person_id, person_type, class_id, class_name, email, display_name, school, admin, created_at, last_seen)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			best.Username, best.Password, best.Method, best.PersonID, best.PersonType,
			best.ClassID, best.ClassName, best.Email, best.DisplayName, best.School, admin,
			best.CreatedAt.Unix(), best.LastSeen.Unix()); err != nil {
			tx.Rollback()
			return err
		}
		if sec != "" || secPass != "" {
			if _, err := tx.Exec(`INSERT INTO secrets (username, secret, password, school, updated_at) VALUES (?,?,?,?,?)`,
				key, sec, secPass, secSchool, secAt); err != nil {
				tx.Rollback()
				return err
			}
		}
		for f, v := range perms {
			allow := 0
			if v {
				allow = 1
			}
			if _, err := tx.Exec(`INSERT INTO perms (username, feature, allowed) VALUES (?,?,?)`,
				key, f, allow); err != nil {
				tx.Rollback()
				return err
			}
		}
		toSync[key] = mergedPerms{school: best.School, perms: perms}
		merged += len(g)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Rebuild v2 effective grants for merged users from their canonicalized perm rows.
	for user, mp := range toSync {
		_ = s.clearUserAccessAssignments(mp.school, user)
		// also clear by empty school in case school changed; keep simple by clearing canonical username across scopes
		_, _ = s.db.Exec(`DELETE FROM user_cap_groups WHERE username=?`, norm(user))
		_, _ = s.db.Exec(`DELETE FROM user_cap_grants WHERE username=?`, norm(user))
		_, _ = s.db.Exec(`DELETE FROM user_cap_prefs WHERE username=?`, norm(user))
		for _, f := range []string{FeatureRecon, FeatureBoosted, FeatureEditor, FeatureTechniker} {
			if mp.perms[f] {
				_ = s.applyDirectFeatureFromV1(user, f, true)
			} else {
				// apply explicit false only for recon? applyDirectFeatureFromV1 handles false semantics
				// (recon false adds denies; techniker false adds denies; others mostly remove groups)
				// only meaningful if previously set, but safe to be explicit for compat where needed.
				if f == FeatureRecon || f == FeatureTechniker {
					// don't force denies on merge unless present as explicit false? perms map only has true entries from loadPerms?
					// loadPerms stores allowed bool for rows present; absent means no explicit row.
				}
			}
		}
		// apply explicit false/denies for known v1 features that had rows? loadPerms stored value v!=0 for each row.
		// but we lost row presence distinction except value; re-query not needed: if a feature was explicitly denied in v1 perms,
		// perms[f] is false but row existed - loadPerms sets out[f]=v!=0 so false means explicit deny only if row existed.
		// We need to know row existence; adjust: rebuild from DB for canonical user.
		_ = s.syncUserAccessFromPermRows(user)
	}
	log.Printf("merged %d case-insensitive duplicate account(s)", merged)
	return nil
}

// hasCaseVariant reports whether any users row's normalized username equals
// username while its stored casing differs (i.e. a case-variant already exists).
func (s *Store) hasCaseVariant(username string) bool {
	rows, err := s.db.Query(`SELECT username FROM users`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false
		}
		if norm(name) == username {
			return true
		}
	}
	return false
}

func (s *Store) loadSecretRow(tx *sql.Tx, username string, sec, password, school *string, at *int64) error {
	*sec, *password, *school = "", "", ""
	*at = 0
	err := tx.QueryRow(`SELECT secret, password, school, updated_at FROM secrets WHERE username=?`, username).Scan(sec, password, school, at)
	if err == sql.ErrNoRows {
		return nil
	}
	return err
}

func (s *Store) loadPerms(tx *sql.Tx, username string, out map[string]bool) error {
	rows, err := tx.Query(`SELECT feature, allowed FROM perms WHERE username=?`, username)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var f string
		var v int
		if err := rows.Scan(&f, &v); err != nil {
			return err
		}
		out[f] = v != 0
	}
	return rows.Err()
}

// addColumnIfMissing adds a column to a table if it does not already exist.
func addColumnIfMissing(db *sql.DB, table, column, ddl string) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	_, err = db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + ddl)
	return err //nolint
}

// elementNamesMigrated keys the settings row that records the one-time split of
// the name catalog out of recon_elements.
const elementNamesMigrated = "element_names_v2"

// migrateElementNames moves every name row out of recon_elements into
// element_names and clears the polluted reconstructed-element table. It runs
// once per database; the ids come back on the next recon sweep, which rebuilds
// the sets from the pooled classes' periods.
func migrateElementNames(db *sql.DB) error {
	var v string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key=?`, elementNamesMigrated).Scan(&v); err == nil && v == "1" {
		return nil
	}
	if _, err := db.Exec(`INSERT INTO element_names (school, el_type, el_id, name)
		SELECT school, el_type, el_id, name FROM recon_elements WHERE name!=''
		ON CONFLICT(el_type, el_id) DO UPDATE SET name=excluded.name, school=excluded.school`); err != nil {
		return err
	}
	// The class scan progress goes too: with an empty registry every pooled
	// class must be re-enumerated, otherwise the sweep would resume ("already
	// scanned") and leave the selectable set empty.
	if _, err := db.Exec(`DELETE FROM recon_scan`); err != nil {
		return err
	}
	if _, err := db.Exec(`DELETE FROM recon_elements`); err != nil {
		return err
	}
	_, err := db.Exec(`INSERT INTO settings (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, elementNamesMigrated)
	return err
}

// UpsertCredential records an account's replay material in the secrets table.
// The base32 shared secret (the TOTP replay key) and the account password live in
// separate columns, and each is written only when non-empty: a TOTP login that
// carries no password cannot wipe a stored one, and a password login that carries
// no secret cannot wipe the stored key. updated_at moves on every call.
func (s *Store) UpsertCredential(username, secret, password string) error {
	username = norm(username)
	if secret == "" && password == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO secrets (username, secret, password, updated_at)
		VALUES (?,?,?,?)
		ON CONFLICT(username) DO UPDATE SET
			secret = CASE WHEN excluded.secret<>'' THEN excluded.secret ELSE secrets.secret END,
			password = CASE WHEN excluded.password<>'' THEN excluded.password ELSE secrets.password END,
			updated_at = excluded.updated_at`,
		username, secret, password, time.Now().Unix())
	return err
}

// UpsertSecret stores only the base32 replay key, leaving any recorded password
// untouched.
func (s *Store) UpsertSecret(username, secret string) error {
	return s.UpsertCredential(username, secret, "")
}

// SetAccountPassword records an account password without touching its replay key.
// It is how a password seen at login or setup is kept for later use.
func (s *Store) SetAccountPassword(username, password string) error {
	return s.UpsertCredential(username, "", password)
}

func (s *Store) GetSecret(username string) (string, error) {
	var sec string
	err := s.db.QueryRow(`SELECT secret FROM secrets WHERE username=?`, norm(username)).Scan(&sec)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return sec, err
}

// GetCredential returns the stored replay key and account password for a user.
// Either may be empty; a missing row is not an error.
func (s *Store) GetCredential(username string) (secret, password string, err error) {
	err = s.db.QueryRow(`SELECT secret, password FROM secrets WHERE username=?`,
		norm(username)).Scan(&secret, &password)
	if err == sql.ErrNoRows {
		return "", "", nil
	}
	return secret, password, err
}

// ClearUserCredential removes only reusable upstream credentials and proxy
// sessions. Account identity, permissions, groups, tokens and other user data
// remain intact so the user can sign in again without losing access grants.
func (s *Store) ClearUserCredential(username string) (int64, error) {
	username = norm(username)
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	var n int64
	for _, query := range []string{
		`UPDATE users SET password='' WHERE username=?`,
		`DELETE FROM secrets WHERE username=?`,
		`DELETE FROM proxy_sessions WHERE username=?`,
	} {
		res, execErr := tx.Exec(query, username)
		if execErr != nil {
			_ = tx.Rollback()
			return 0, execErr
		}
		count, _ := res.RowsAffected()
		n += count
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	return n, nil
}

// GetAccountPassword returns the stored account password for a user, or "".
func (s *Store) GetAccountPassword(username string) (string, error) {
	_, password, err := s.GetCredential(username)
	return password, err
}

// globalPermUser is the special perms row username holding the global switch
// for a reconstruction element type. Per-user rows override it.
const globalPermUser = "*"

// GlobalPermUser exposes the global-switch perms username to other packages.
func GlobalPermUser() string { return globalPermUser }

// Permission feature names.
const (
	// FeatureRecon grants reconstruction of teacher/room/subject timetables
	// from the pooled class data.
	FeatureRecon = "recon"
	// FeatureBoosted grants raw forwarding of all class/teacher/room/subject
	// timetables through a saved teacher account (own personal timetable and the
	// info center still use the user's own account). Reading your own absences
	// is always allowed. It does NOT include the write methods.
	FeatureBoosted = "boosted"
	// FeatureEditor grants the absence/lesson/subject write (editing) methods
	// (set/add/update/delete/change). It implies boosted: an editor is a
	// boosted user who may also edit, a boosted user alone may only read.
	FeatureEditor = "editor"
	// FeatureTechniker grants sight of the synthetic "Technik" aggregate class,
	// whose timetable carries every student's hand-authored Technik events. It
	// is independent of the other flags: it neither implies nor is implied by
	// boosted, editor or recon. Events stay per-student on every other surface;
	// this flag only decides whether the merged class is offered and served.
	FeatureTechniker = "techniker"
)

// BoostFeatures are the per-user features that imply Boosted raw timetable
// access (full teacher-account forwarding). Editing is a separate flag on top,
// so "editor" means "boosted and may edit". They are mutually exclusive with
// the reconstruction flag.
var BoostFeatures = []string{FeatureBoosted, FeatureEditor}

// HasPerm reports whether a user has an explicit per-user permission row set to
// allowed. Global switches do not count. (v1 compat mirror)
func (s *Store) HasPerm(username, feature string) (bool, error) {
	var v int
	row := s.db.QueryRow(`SELECT allowed FROM perms WHERE username=? AND feature=?`, norm(username), feature)
	if err := row.Scan(&v); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return v != 0, nil
}

// ReconAccess reports whether a user may use reconstruction of teacher/room/
// subject timetables. v2: resolved from effective fine-grained capabilities
// (per-user override/direct grants, groups, role defaults, server gates, prefs).
func (s *Store) ReconAccess(username, elType string) (bool, error) {
	if norm(username) == globalPermUser {
		v, err := s.HasPerm(globalPermUser, FeatureRecon)
		return v, err
	}
	return s.reconAccessEffective(username, elType), nil
}

// BoostedAccess reports whether a user effectively gets Boosted raw timetable
// forwarding (v2 effective).
func (s *Store) BoostedAccess(username string) (bool, error) {
	return s.boostedAccessEffective(username), nil
}

// EditorAccess reports whether a user holds the editor flag (v2 effective).
func (s *Store) EditorAccess(username string) (bool, error) {
	return s.editorAccessEffective(username), nil
}

// SetReconType sets the global switch for reconstruction across all users.
func (s *Store) SetReconType(elType string, allowed bool) error {
	_ = elType
	if err := s.setPermRow(globalPermUser, FeatureRecon, allowed); err != nil {
		return err
	}
	return s.setGlobalReconRoleDefaults(allowed)
}

// SetReconOverride grants or revokes reconstruction for a single user, taking
// precedence over the global switch.
func (s *Store) SetReconOverride(username, elType string, allowed bool) error {
	_ = elType
	if err := s.SetPerm(username, FeatureRecon, allowed); err != nil {
		return err
	}
	return nil
}

// SetBoostedFlag grants or revokes the boosted (raw teacher forwarding) flag.
func (s *Store) SetBoostedFlag(username string, allowed bool) error {
	return s.SetPerm(username, FeatureBoosted, allowed)
}

// SetPerm grants or revokes an arbitrary per-user permission feature.
func (s *Store) SetPerm(username, feature string, allowed bool) error {
	return s.setPerm(username, feature, allowed)
}

func (s *Store) setPermRow(username, feature string, allowed bool) error {
	username = norm(username)
	v := 0
	if allowed {
		v = 1
	}
	_, err := s.db.Exec(`INSERT INTO perms (username, feature, allowed) VALUES (?,?,?)
		ON CONFLICT(username, feature) DO UPDATE SET allowed=excluded.allowed`,
		username, feature, v)
	return err
}

func (s *Store) setPerm(username, feature string, allowed bool) error {
	username = norm(username)
	if username != globalPermUser && allowed {
		switch feature {
		case FeatureRecon:
			_ = s.setPerm(username, FeatureBoosted, false)
		case FeatureBoosted:
			_ = s.setPerm(username, FeatureRecon, false)
		}
	}
	if err := s.setPermRow(username, feature, allowed); err != nil {
		return err
	}
	if username == globalPermUser {
		if feature == FeatureRecon {
			return s.setGlobalReconRoleDefaults(allowed)
		}
		return nil
	}
	return s.applyDirectFeatureFromV1(username, feature, allowed)
}

func (s *Store) setPermFalse(username, feature string) error {
	if err := s.setPermRow(username, feature, false); err != nil {
		return err
	}
	if norm(username) == globalPermUser {
		return nil
	}
	return s.applyDirectFeatureFromV1(username, feature, false)
}

// ClearReconOverrides removes any per-user permission overrides for a username
// so they fall back to the global/default switches again (v1 compat behavior).
func (s *Store) ClearReconOverrides(username string) (int64, error) {
	username = norm(username)
	res, err := s.db.Exec(`DELETE FROM perms WHERE username=? AND username<>?`,
		username, globalPermUser)
	if err != nil {
		return 0, err
	}
	school := s.userSchoolByUsername(username)
	_ = s.clearUserAccessAssignments(school, username)
	n, _ := res.RowsAffected()
	return n, nil
}

// RevokeAll clears every permission row (global switches and per-user
// overrides), returning every user to the default state (v1 compat).
func (s *Store) RevokeAll() (int64, error) {
	res, err := s.db.Exec(`DELETE FROM perms`)
	if err != nil {
		return 0, err
	}
	// clear v2 assignments/grants and global recon role defaults; keep groups/role mappings.
	_, _ = s.db.Exec(`DELETE FROM user_cap_groups`)
	_, _ = s.db.Exec(`DELETE FROM user_cap_grants`)
	_, _ = s.db.Exec(`DELETE FROM user_cap_prefs`)
	if gid, ok, _ := s.groupIDByName("", CapGroupRecon); ok {
		_, _ = s.db.Exec(`DELETE FROM role_default_groups WHERE school='' AND group_id=?`, gid)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// maxAdminBootstrapKey keys the settings row remembering which usernames were
// seeded as admins from the -admin flag, so a later demotion via the API is not
// silently re-applied on restart.
const adminBootstrapKey = "admin_bootstrap"

// IsAdmin reports whether a user holds the admin flag (DB `admin` column).
func (s *Store) IsAdmin(username string) (bool, error) {
	u, err := s.GetUser(username)
	if err != nil || u == nil {
		return false, err
	}
	return u.Admin, nil
}

// SetAdmin sets the admin flag for a user, creating the row if it does not
// exist yet. Existing rows are updated directly: UpsertUser deliberately never
// removes the admin flag, so demotion cannot go through the general upsert.
func (s *Store) SetAdmin(username string, admin bool) error {
	username = norm(username)
	u, err := s.GetUserAnyCase(username)
	if err != nil {
		return err
	}
	if u == nil {
		return s.UpsertUser(&User{Username: username, Admin: admin})
	}
	v := 0
	if admin {
		v = 1
	}
	_, err = s.db.Exec(`UPDATE users SET admin=? WHERE username=?`, v, u.Username)
	return err
}

// AdminBootstrapSeeded reports whether the -admin bootstrap list has already
// been applied for the given usernames.
func (s *Store) AdminBootstrapSeeded() (bool, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, adminBootstrapKey).Scan(&v)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil && v != "", err
}

// MarkAdminBootstrapSeeded records that the -admin flag list has been applied.
func (s *Store) MarkAdminBootstrapSeeded() error {
	_, err := s.db.Exec(`INSERT INTO settings (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, adminBootstrapKey)
	return err
}

// HasAnyAdmin reports whether any user currently holds the admin flag.
func (s *Store) HasAnyAdmin() (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(1) FROM users WHERE admin<>0`).Scan(&n)
	return n > 0, err
}

const (
	SettingSetupCompleted  = "setup_completed"
	SettingSetupFreshClaim = "setup_fresh_claim"
)

// SetupCompleted reports whether initial onboarding has been explicitly completed.
func (s *Store) SetupCompleted() (bool, error) {
	v, ok, err := s.GetSetting(SettingSetupCompleted)
	if err != nil || !ok {
		return false, err
	}
	return strings.TrimSpace(v) == "1" || strings.EqualFold(strings.TrimSpace(v), "true"), nil
}

// SetSetupCompleted marks initial onboarding as completed or resets it.
func (s *Store) SetSetupCompleted(done bool) error {
	v := "0"
	if done {
		v = "1"
	}
	return s.SetSetting(SettingSetupCompleted, v)
}

// SetupFreshClaim reports whether the first admin was claimed through the
// fresh-setup flow (as opposed to an existing/upgraded instance).
func (s *Store) SetupFreshClaim() (bool, error) {
	v, ok, err := s.GetSetting(SettingSetupFreshClaim)
	if err != nil || !ok {
		return false, err
	}
	return strings.TrimSpace(v) == "1" || strings.EqualFold(strings.TrimSpace(v), "true"), nil
}

func (s *Store) SetSetupFreshClaim(v bool) error {
	val := "0"
	if v {
		val = "1"
	}
	return s.SetSetting(SettingSetupFreshClaim, val)
}

// normalizeSetupState avoids showing onboarding on existing/upgraded instances
// that predate the setup flow: if admins exist and setup was never explicitly
// completed or freshly claimed, treat setup as completed.
func (s *Store) normalizeSetupState() error {
	done, err := s.SetupCompleted()
	if err != nil || done {
		return err
	}
	fresh, err := s.SetupFreshClaim()
	if err != nil || fresh {
		return err
	}
	hasAdmin, err := s.HasAnyAdmin()
	if err != nil || !hasAdmin {
		return err
	}
	return s.SetSetupCompleted(true)
}

// SetupNeeded reports whether first-run admin claim/onboarding entry is needed.
// Existing instances with an admin (or explicitly completed/fresh-claimed setup)
// are not treated as needing initial claim.
func (s *Store) SetupNeeded() (bool, error) {
	if err := s.normalizeSetupState(); err != nil {
		return false, err
	}
	done, err := s.SetupCompleted()
	if err != nil || done {
		return false, err
	}
	fresh, err := s.SetupFreshClaim()
	if err != nil || fresh {
		return false, err
	}
	hasAdmin, err := s.HasAnyAdmin()
	if err != nil {
		return false, err
	}
	return !hasAdmin, nil
}

// SetupOnboarding reports whether onboarding UI should be shown to admins:
// setup is not completed and this is a fresh setup flow (pre-claim or claimed).
func (s *Store) SetupOnboarding() (bool, error) {
	if err := s.normalizeSetupState(); err != nil {
		return false, err
	}
	done, err := s.SetupCompleted()
	if err != nil || done {
		return false, err
	}
	fresh, err := s.SetupFreshClaim()
	if err != nil {
		return false, err
	}
	if fresh {
		return true, nil
	}
	hasAdmin, err := s.HasAnyAdmin()
	if err != nil {
		return false, err
	}
	return !hasAdmin, nil
}

// SetSetting stores an arbitrary opaque blob under a key. It is used to
// persist process-local caches (the raw getUserData2017 masterData) so a
// restart does not reset them.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// GetSetting reads a stored blob. The boolean reports whether the key exists.
func (s *Store) GetSetting(key string) (string, bool, error) {
	return (accessReader{s.db}).GetSetting(key)
}

// DeleteSetting removes a stored blob.
func (s *Store) DeleteSetting(key string) error {
	_, err := s.db.Exec(`DELETE FROM settings WHERE key=?`, key)
	return err
}

func (r accessReader) GetSetting(key string) (string, bool, error) {
	var v string
	err := r.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// SettingsByPrefix returns every setting whose key starts with the prefix.
func (s *Store) SettingsByPrefix(prefix string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT key, value FROM settings WHERE key LIKE ?`, prefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// ProxySession is a persisted app session. It mirrors session.Session without
// importing the session package, keeping the store independent of the HTTP
// layer that owns the cookie lifecycle.
type ProxySession struct {
	UserID   int64
	ID       string
	Username string
	ClassID  int64
	Expires  time.Time
}

// SaveSession persists one app session so a proxy restart does not log every
// phone out. Expired rows are pruned on read and on startup.
func (s *Store) SaveSession(id, username string, classID int64, expires time.Time) error {
	userID, err := s.SessionUserID(username)
	if err != nil {
		return err
	}
	return s.SaveBoundSession(id, username, classID, userID, expires)
}

// SessionUserID returns the account generation used by durable app sessions.
func (s *Store) SessionUserID(username string) (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT id FROM users WHERE username=?`, norm(username)).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return id, err
}

func (s *Store) SaveBoundSession(id, username string, classID, userID int64, expires time.Time) error {
	if id == "" {
		return nil
	}
	res, err := s.db.Exec(`INSERT INTO proxy_sessions (id,username,class_id,user_id,expires)
 SELECT ?,?,?,?,? WHERE (?=0 AND ?='#anonymous#') OR EXISTS (SELECT 1 FROM users WHERE username=? AND id=?)
 ON CONFLICT(id) DO UPDATE SET username=excluded.username,class_id=excluded.class_id,user_id=excluded.user_id,expires=excluded.expires`,
		id, norm(username), classID, userID, expires.Unix(), userID, norm(username), norm(username), userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return errors.New("session account no longer exists")
	}
	return err
}

// DeleteSession forgets one app session, used on logout.
func (s *Store) DeleteSession(id string) error {
	_, err := s.db.Exec(`DELETE FROM proxy_sessions WHERE id=?`, id)
	return err
}

// LoadSessions returns every unexpired session. Expired rows are removed in the
// same call so the table does not grow without a separate maintenance job.
func (s *Store) LoadSessions(now time.Time) ([]ProxySession, error) {
	if _, err := s.db.Exec(`DELETE FROM proxy_sessions WHERE expires<=? OR (username<>'#anonymous#' AND NOT EXISTS (SELECT 1 FROM users WHERE users.username=proxy_sessions.username AND users.id=proxy_sessions.user_id))`, now.Unix()); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT id, username, class_id, user_id, expires FROM proxy_sessions WHERE expires>?`, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProxySession
	for rows.Next() {
		var p ProxySession
		var expires int64
		if err := rows.Scan(&p.ID, &p.Username, &p.ClassID, &p.UserID, &expires); err != nil {
			return nil, err
		}
		p.Expires = time.Unix(expires, 0)
		out = append(out, p)
	}
	return out, rows.Err()
}

// PruneSessions deletes expired sessions.
func (s *Store) PruneSessions(now time.Time) error {
	_, err := s.db.Exec(`DELETE FROM proxy_sessions WHERE expires<=?`, now.Unix())
	return err
}

// School is one registered upstream Untis school.
type School struct {
	Name     string
	AddedAt  time.Time
	LastSeen time.Time
	// Blocked refuses every public request for this school. The row and its
	// data stay, so unblocking is a single flag flip rather than a re-import.
	Blocked bool
	// Anonymous permits the upstream "#anonymous#" read-only login. It is on
	// by default so existing deployments keep working, but an admin can turn
	// it off for a school that should require a real account.
	Anonymous bool
}

// ErrUnknownAnonymousFeature is returned when an admin asks to toggle a
// capability that does not exist.
var ErrUnknownAnonymousFeature = errors.New("unknown anonymous feature")

// ErrUnknownPerm is returned when a caller names a permission that does not
// exist. It keeps the default-permission whitelist from silently accepting a
// typo and creating a dead setting.
var ErrUnknownPerm = errors.New("unknown permission")

// Global anonymous capabilities. They are deployment-wide on purpose: an
// anonymous session is one shared identity, so a per-school capability matrix
// invited cross-school fallbacks (the calendar mint resolving its school
// differently from every other endpoint). The per-school login switch remains
// the one school-level control: a capability only applies to a school whose
// anonymous login is enabled.
const (
	SettingAnonNtfy     = "anonymous_ntfy"
	SettingAnonWebhooks = "anonymous_webhooks"
	SettingAnonChanges  = "anonymous_changes"
	// SettingAnonClasses lets anonymous sessions use the proxy's pooled-class
	// index when upstream's #anonymous# account hides classes. It is off by
	// default so anonymous stays as close to stock WebUntis as possible.
	SettingAnonClasses = "anonymous_classes"
)

// Default permissions stored in settings and applied to every newly inserted
// user row. They never override an existing user's explicit rows.
const (
	SettingDefaultPermRecon     = "default_perm_recon"
	SettingDefaultPermBoosted   = "default_perm_boosted"
	SettingDefaultPermEditor    = "default_perm_editor"
	SettingDefaultPermTechniker = "default_perm_techniker"
)

// anonymousFeatureKey maps the public capability names onto their settings
// key. "login" is deliberately not here: it stays per school.
func anonymousFeatureKey(feature string) (string, bool) {
	switch feature {
	case "ntfy":
		return SettingAnonNtfy, true
	case "webhooks":
		return SettingAnonWebhooks, true
	case "changes":
		return SettingAnonChanges, true
	case "classes":
		return SettingAnonClasses, true
	}
	return "", false
}

// SettingSchoolsAllowNew is the settings key that decides whether an unknown
// school may auto-register from its first login. A missing row means yes,
// preserving the behaviour every existing deployment had before the switch
// existed.
const (
	SettingSchoolsAllowNew = "schools_allow_new"
	// SettingTrustedProxies stores the comma/space-separated list of trusted
	// reverse-proxy IPs/CIDRs. When the direct peer matches, forwarded client-IP
	// headers are honored for real client IP resolution.
	SettingTrustedProxies = "trusted_proxies"
)

// AllowNewSchools reports whether a school that is not registered yet may
// register itself by logging in.
func (s *Store) AllowNewSchools() (bool, error) {
	v, ok, err := s.GetSetting(SettingSchoolsAllowNew)
	if err != nil {
		return false, err
	}
	if !ok {
		return true, nil
	}
	return v != "0", nil
}

// SetAllowNewSchools stores the auto-registration switch.
func (s *Store) SetAllowNewSchools(allow bool) error {
	v := "0"
	if allow {
		v = "1"
	}
	return s.SetSetting(SettingSchoolsAllowNew, v)
}

// ListSchools returns every registered school, most recently seen first.
func (s *Store) ListSchools() ([]*School, error) {
	rows, err := s.db.Query(`SELECT school, added_at, last_seen, blocked, anonymous FROM schools ORDER BY last_seen DESC, school`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*School
	for rows.Next() {
		var sc School
		var a, ls, blocked, anonymous int64
		if err := rows.Scan(&sc.Name, &a, &ls, &blocked, &anonymous); err != nil {
			return nil, err
		}
		sc.AddedAt, sc.LastSeen = time.Unix(a, 0), time.Unix(ls, 0)
		sc.Blocked = blocked != 0
		sc.Anonymous = anonymous != 0
		out = append(out, &sc)
	}
	return out, rows.Err()
}

// SchoolInfo returns one registered school, or nil when it is unknown.
func (s *Store) SchoolInfo(school string) (*School, error) {
	var sc School
	var a, ls, blocked, anonymous int64
	err := s.db.QueryRow(`SELECT school, added_at, last_seen, blocked, anonymous FROM schools WHERE school=?`, school).
		Scan(&sc.Name, &a, &ls, &blocked, &anonymous)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sc.AddedAt, sc.LastSeen = time.Unix(a, 0), time.Unix(ls, 0)
	sc.Blocked = blocked != 0
	sc.Anonymous = anonymous != 0
	return &sc, nil
}

// KnownSchool reports whether a school is already registered.
func (s *Store) KnownSchool(school string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM schools WHERE school=?`, school).Scan(&n)
	return n > 0, err
}

// UpsertSchool registers (or bumps last_seen for) a school. It deliberately
// leaves the blocked flag untouched: a blocked school that keeps trying must
// not clear its own block by being upserted.
func (s *Store) UpsertSchool(school string) error {
	_, err := s.db.Exec(`INSERT INTO schools (school, added_at, last_seen) VALUES (?,?,?)
		ON CONFLICT(school) DO UPDATE SET last_seen=excluded.last_seen`,
		school, time.Now().Unix(), time.Now().Unix())
	return err
}

// SetSchoolBlocked blocks or unblocks a school. Blocking a school that is not
// registered yet creates the row, so an admin can pre-empt a login.
func (s *Store) SetSchoolBlocked(school string, blocked bool) error {
	b := 0
	if blocked {
		b = 1
	}
	now := time.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO schools (school, added_at, last_seen, blocked) VALUES (?,?,?,?)
		ON CONFLICT(school) DO UPDATE SET blocked=excluded.blocked`,
		school, now, now, b)
	return err
}

// SetSchoolAnonymous enables or disables the anonymous login for a school. It
// creates the row when needed, exactly like SetSchoolBlocked, so the decision
// can be made before the school ever logs in.
func (s *Store) SetSchoolAnonymous(school string, enabled bool) error {
	a := 0
	if enabled {
		a = 1
	}
	now := time.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO schools (school, added_at, last_seen, anonymous) VALUES (?,?,?,?)
		ON CONFLICT(school) DO UPDATE SET anonymous=excluded.anonymous`,
		school, now, now, a)
	return err
}

// AnonymousAllowed reports whether a school may use the anonymous login. An
// unknown school follows the auto-registration decision, so a deployment that
// accepts new schools keeps accepting their anonymous logins until an admin
// turns the switch off.
func (s *Store) AnonymousAllowed(school string) (bool, error) {
	info, err := s.SchoolInfo(school)
	if err != nil {
		return false, err
	}
	if info == nil {
		return s.AllowNewSchools()
	}
	return info.Anonymous, nil
}

// SetAnonymousFeature stores one global anonymous capability. The names are
// whitelisted so a typo cannot silently create a dead setting.
func (s *Store) SetAnonymousFeature(feature string, enabled bool) error {
	key, ok := anonymousFeatureKey(feature)
	if !ok {
		return ErrUnknownAnonymousFeature
	}
	v := "0"
	if enabled {
		v = "1"
	}
	return s.SetSetting(key, v)
}

// AnonymousFeature reports whether one global anonymous capability is enabled.
// A missing setting means off, preserving the historical read-only behaviour
// of existing deployments.
func (s *Store) AnonymousFeature(feature string) (bool, error) {
	key, ok := anonymousFeatureKey(feature)
	if !ok {
		return false, ErrUnknownAnonymousFeature
	}
	v, set, err := s.GetSetting(key)
	if err != nil {
		return false, err
	}
	return set && v != "0", nil
}

// AnonymousFeatures returns the whole global capability matrix. This is what
// the dashboard renders, so it never has to know the settings keys.
func (s *Store) AnonymousFeatures() (map[string]bool, error) {
	out := map[string]bool{}
	for _, feature := range []string{"classes", "ntfy", "webhooks", "changes"} {
		on, err := s.AnonymousFeature(feature)
		if err != nil {
			return nil, err
		}
		out[feature] = on
	}
	return out, nil
}

// defaultPermKey maps a permission feature onto its settings key.
func defaultPermKey(feature string) (string, bool) {
	switch feature {
	case FeatureRecon:
		return SettingDefaultPermRecon, true
	case FeatureBoosted:
		return SettingDefaultPermBoosted, true
	case FeatureEditor:
		return SettingDefaultPermEditor, true
	case FeatureTechniker:
		return SettingDefaultPermTechniker, true
	}
	return "", false
}

// DefaultPerms returns the permissions applied to a newly inserted user. A
// missing key is off, except that the Open migration seeds recon on.
func (s *Store) DefaultPerms() (map[string]bool, error) {
	out := map[string]bool{}
	for _, feature := range []string{FeatureRecon, FeatureBoosted, FeatureEditor, FeatureTechniker} {
		key, _ := defaultPermKey(feature)
		v, set, err := s.GetSetting(key)
		if err != nil {
			return nil, err
		}
		out[feature] = set && v != "0"
	}
	return out, nil
}

// SetDefaultPerm turns one default permission on or off for future users.
// Recon and boosted remain mutually exclusive, exactly like per-user rows.
func (s *Store) SetDefaultPerm(feature string, allowed bool) error {
	key, ok := defaultPermKey(feature)
	if !ok {
		return ErrUnknownPerm
	}
	v := "0"
	if allowed {
		v = "1"
	}
	if err := s.SetSetting(key, v); err != nil {
		return err
	}
	if allowed {
		switch feature {
		case FeatureRecon:
			_ = s.SetSetting(SettingDefaultPermBoosted, "0")
		case FeatureBoosted:
			_ = s.SetSetting(SettingDefaultPermRecon, "0")
		}
	}
	// update v2 default-new-user group grants and role defaults
	return s.setDefaultNewUserCapGroup(feature, allowed)
}

// ClearDefaultPerms removes every default, so newly seen users start with no
// permissions at all.
func (s *Store) ClearDefaultPerms() error {
	for _, feature := range []string{FeatureRecon, FeatureBoosted, FeatureEditor, FeatureTechniker} {
		key, _ := defaultPermKey(feature)
		if err := s.SetSetting(key, "0"); err != nil {
			return err
		}
	}
	if id, ok, _ := s.groupIDByName("", CapGroupDefaultNewUser); ok {
		_, _ = s.db.Exec(`DELETE FROM cap_group_grants WHERE group_id=?`, id)
		_, _ = s.db.Exec(`DELETE FROM role_default_groups WHERE group_id=?`, id)
	}
	return nil
}

// applyDefaultPerms grants the configured defaults to one new user. Only
// allowed defaults are written; absence already means denied.
func (s *Store) applyDefaultPerms(username string) error {
	defaults, err := s.DefaultPerms()
	if err != nil {
		return err
	}
	// Apply to access model (per-user groups/direct grants) and keep v1 explicit perm rows
	// for compat/admin visibility. Defaults are applied only on first insert.
	for _, feature := range []string{FeatureRecon, FeatureBoosted, FeatureEditor, FeatureTechniker} {
		if !defaults[feature] {
			continue
		}
		if err := s.setPermRow(norm(username), feature, true); err != nil {
			return err
		}
		if err := s.applyDirectFeatureFromV1(username, feature, true); err != nil {
			return err
		}
	}
	return nil
}

// DeleteSchool removes a school registration. Its pool, users, tokens and other
// per-school rows are left alone: this is an access/list decision, not a
// data-wipe. With auto-registration disabled, the school then cannot log in
// again until an admin registers it.
func (s *Store) DeleteSchool(school string) error {
	_, err := s.db.Exec(`DELETE FROM schools WHERE school=?`, school)
	return err
}

// Webhook is a change-delivery webhook subscription.
type Webhook struct {
	ID          int64
	School      string
	ElementType string // "", CLASS, STUDENT, TEACHER, ROOM or SUBJECT
	ElementID   int64  // id of the target element (0 + no type = school-wide)
	ClassID     int64  // legacy class target, kept for backwards compatibility
	URL         string
	Secret      string
	Enabled     bool
	CreatedBy   string
	CreatedAt   time.Time
}

// Target resolves the element a subscription watches. It returns the school
// wide (empty) target for all-class rows created before element generalization.
func (w *Webhook) Target() (et string, eid int64) {
	if w.ElementType != "" {
		return w.ElementType, w.ElementID
	}
	if w.ClassID > 0 {
		return "CLASS", w.ClassID
	}
	return "", 0
}

// WebhookByIdentity returns the webhook with the exact identity, optionally
// scoped to the owner. The secret is deliberately not part of the identity:
// re-posting the same destination with a new secret rotates it in place.
func (s *Store) WebhookByIdentity(school, createdBy string, et string, eid int64, url string) (*Webhook, error) {
	q := `SELECT id, school, element_type, element_id, class_id, url, secret, enabled, created_by, created_at
		FROM webhooks
		WHERE school=? AND element_type=? AND element_id=? AND url=?`
	args := []any{school, et, eid, url}
	if createdBy != "" {
		q += ` AND created_by=?`
		args = append(args, createdBy)
	}
	q += ` LIMIT 1`
	row := s.db.QueryRow(q, args...)
	var w Webhook
	var en, ca int64
	if err := row.Scan(&w.ID, &w.School, &w.ElementType, &w.ElementID, &w.ClassID, &w.URL, &w.Secret, &en, &w.CreatedBy, &ca); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	w.Enabled, w.CreatedAt = en != 0, time.Unix(ca, 0)
	return &w, nil
}

// AddWebhook registers a webhook subscription and returns its id. Re-posting
// the same destination (same owner, target and URL) returns the existing row
// and rotates its secret/enabled state instead of creating a second one, so a
// retried or double-tapped save cannot produce duplicate deliveries. The secret
// is configuration for that destination, not part of its identity.
func (s *Store) AddWebhook(w *Webhook) (int64, error) {
	en := 0
	if w.Enabled {
		en = 1
	}
	et, eid := w.Target()
	_, err := s.db.Exec(`INSERT INTO webhooks (school, element_type, element_id, class_id, url, secret, enabled, created_by, created_at)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT (school, created_by, element_type, element_id, url)
		DO UPDATE SET secret=excluded.secret, enabled=excluded.enabled, class_id=excluded.class_id`,
		w.School, et, eid, w.ClassID, w.URL, w.Secret, en, w.CreatedBy, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return s.webhookIDByIdentity(w.School, et, eid, w.URL, w.CreatedBy)
}

func (s *Store) webhookIDByIdentity(school, et string, eid int64, url, createdBy string) (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT id FROM webhooks
		WHERE school=? AND created_by=? AND element_type=? AND element_id=? AND url=?
		LIMIT 1`, school, createdBy, et, eid, url).Scan(&id)
	return id, err
}

// ListWebhooks returns webhook subscriptions for a school (or all when school is "").
func (s *Store) ListWebhooks(school string) ([]*Webhook, error) {
	q := `SELECT id, school, element_type, element_id, class_id, url, secret, enabled, created_by, created_at FROM webhooks`
	var args []any
	if school != "" {
		q += ` WHERE school=?`
		args = append(args, school)
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Webhook
	for rows.Next() {
		var w Webhook
		var en, ca int64
		if err := rows.Scan(&w.ID, &w.School, &w.ElementType, &w.ElementID, &w.ClassID, &w.URL, &w.Secret, &en, &w.CreatedBy, &ca); err != nil {
			return nil, err
		}
		w.Enabled, w.CreatedAt = en != 0, time.Unix(ca, 0)
		out = append(out, &w)
	}
	return out, rows.Err()
}

// DeleteWebhook removes a webhook subscription by id.
func (s *Store) DeleteWebhook(id int64) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM webhooks WHERE id=?`, id)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// NtfyTopic is a configured ntfy push topic subscription.
type NtfyTopic struct {
	ID          int64
	School      string
	ElementType string // "", CLASS, STUDENT, TEACHER, ROOM or SUBJECT
	ElementID   int64  // id of the target element (0 + no type = school-wide)
	ClassID     int64  // legacy class target, kept for backwards compatibility
	Topic       string
	BaseURL     string // empty = use the global default ntfy server
	Enabled     bool
	CreatedBy   string
	CreatedAt   time.Time
}

// Target resolves the element a topic watches. It returns the school wide
// (empty) target for all-class rows created before element generalization.
func (n *NtfyTopic) Target() (et string, eid int64) {
	if n.ElementType != "" {
		return n.ElementType, n.ElementID
	}
	if n.ClassID > 0 {
		return "CLASS", n.ClassID
	}
	return "", 0
}

// NtfyTopicByDetails returns the ntfy topic with the exact identity, optionally
// scoped to the owner.
func (s *Store) NtfyTopicByDetails(school, createdBy string, et string, eid int64, topic, baseURL string) (*NtfyTopic, error) {
	q := `SELECT id, school, element_type, element_id, class_id, topic, base_url, enabled, created_by, created_at
		FROM ntfy_topics
		WHERE school=? AND element_type=? AND element_id=? AND topic=? AND base_url=?`
	args := []any{school, et, eid, topic, baseURL}
	if createdBy != "" {
		q += ` AND created_by=?`
		args = append(args, createdBy)
	}
	q += ` LIMIT 1`
	row := s.db.QueryRow(q, args...)
	var n NtfyTopic
	var en, ca int64
	if err := row.Scan(&n.ID, &n.School, &n.ElementType, &n.ElementID, &n.ClassID, &n.Topic, &n.BaseURL, &en, &n.CreatedBy, &ca); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	n.Enabled, n.CreatedAt = en != 0, time.Unix(ca, 0)
	return &n, nil
}

// AddNtfyTopic registers an ntfy topic subscription and returns its id.
// Re-adding the exact same subscription (same owner, target, topic and server)
// returns the existing row, so a retried or double-tapped save cannot produce
// duplicate notifications.
func (s *Store) AddNtfyTopic(n *NtfyTopic) (int64, error) {
	en := 0
	if n.Enabled {
		en = 1
	}
	et, eid := n.Target()
	res, err := s.db.Exec(`INSERT INTO ntfy_topics (school, element_type, element_id, class_id, topic, base_url, enabled, created_by, created_at)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT (school, created_by, element_type, element_id, topic, base_url) DO NOTHING`,
		n.School, et, eid, n.ClassID, n.Topic, n.BaseURL, en, n.CreatedBy, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	if nrows, err := res.RowsAffected(); err == nil && nrows == 0 {
		return s.ntfyTopicIDByIdentity(n.School, et, eid, n.Topic, n.BaseURL, n.CreatedBy)
	}
	return res.LastInsertId()
}

func (s *Store) ntfyTopicIDByIdentity(school, et string, eid int64, topic, baseURL, createdBy string) (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT id FROM ntfy_topics
		WHERE school=? AND created_by=? AND element_type=? AND element_id=? AND topic=? AND base_url=?
		LIMIT 1`, school, createdBy, et, eid, topic, baseURL).Scan(&id)
	return id, err
}

// ListNtfyTopics returns ntfy topic subscriptions for a school (or all when school is "").
func (s *Store) ListNtfyTopics(school string) ([]*NtfyTopic, error) {
	q := `SELECT id, school, element_type, element_id, class_id, topic, base_url, enabled, created_by, created_at FROM ntfy_topics`
	var args []any
	if school != "" {
		q += ` WHERE school=?`
		args = append(args, school)
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*NtfyTopic
	for rows.Next() {
		var n NtfyTopic
		var en, ca int64
		if err := rows.Scan(&n.ID, &n.School, &n.ElementType, &n.ElementID, &n.ClassID, &n.Topic, &n.BaseURL, &en, &n.CreatedBy, &ca); err != nil {
			return nil, err
		}
		n.Enabled, n.CreatedAt = en != 0, time.Unix(ca, 0)
		out = append(out, &n)
	}
	return out, rows.Err()
}

// DeleteNtfyTopic removes an ntfy topic subscription by id.
func (s *Store) DeleteNtfyTopic(id int64) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM ntfy_topics WHERE id=?`, id)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// OutageNtfy is an ntfy subscription that reports poll outages rather than
// timetable changes. An empty School means "all schools": the alert names every
// school that is currently down.
type OutageNtfy struct {
	ID        int64
	School    string
	Topic     string
	BaseURL   string
	Enabled   bool
	CreatedBy string
	CreatedAt time.Time
}

// Scope is the dashboard/API rendering of the target: "all" or a school name.
func (o *OutageNtfy) Scope() string {
	if o.School == "" {
		return "all"
	}
	return o.School
}

// AddOutageNtfy registers an outage subscription and returns its id. Re-adding
// the exact same scope/topic/server returns the existing row, so a double-tap
// cannot create duplicate down/recovery alerts.
func (s *Store) AddOutageNtfy(o *OutageNtfy) (int64, error) {
	en := 0
	if o.Enabled {
		en = 1
	}
	res, err := s.db.Exec(`INSERT INTO outage_ntfy (school, topic, base_url, enabled, created_by, created_at)
		VALUES (?,?,?,?,?,?)
		ON CONFLICT (school, topic, base_url) DO NOTHING`,
		o.School, o.Topic, o.BaseURL, en, o.CreatedBy, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	if nrows, err := res.RowsAffected(); err == nil && nrows == 0 {
		var id int64
		if err := s.db.QueryRow(`SELECT id FROM outage_ntfy WHERE school=? AND topic=? AND base_url=? LIMIT 1`,
			o.School, o.Topic, o.BaseURL).Scan(&id); err != nil {
			return 0, err
		}
		return id, nil
	}
	return res.LastInsertId()
}

// ListOutageNtfy returns every outage subscription, in creation order.
func (s *Store) ListOutageNtfy() ([]*OutageNtfy, error) {
	rows, err := s.db.Query(`SELECT id, school, topic, base_url, enabled, created_by, created_at
		FROM outage_ntfy ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*OutageNtfy
	for rows.Next() {
		var o OutageNtfy
		var en, ca int64
		if err := rows.Scan(&o.ID, &o.School, &o.Topic, &o.BaseURL, &en, &o.CreatedBy, &ca); err != nil {
			return nil, err
		}
		o.Enabled, o.CreatedAt = en != 0, time.Unix(ca, 0)
		out = append(out, &o)
	}
	return out, rows.Err()
}

// OutageNtfyByID returns one outage subscription, or nil.
func (s *Store) OutageNtfyByID(id int64) (*OutageNtfy, error) {
	var o OutageNtfy
	var en, ca int64
	err := s.db.QueryRow(`SELECT id, school, topic, base_url, enabled, created_by, created_at
		FROM outage_ntfy WHERE id=?`, id).
		Scan(&o.ID, &o.School, &o.Topic, &o.BaseURL, &en, &o.CreatedBy, &ca)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o.Enabled, o.CreatedAt = en != 0, time.Unix(ca, 0)
	return &o, nil
}

// DeleteOutageNtfy removes an outage subscription by id.
func (s *Store) DeleteOutageNtfy(id int64) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM outage_ntfy WHERE id=?`, id)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PermRow is a single row in the perms table.
type PermRow struct {
	Username string
	Feature  string
	Allowed  bool
}

// AllPerms returns every permission row, global switches (username "*")
// first, then per-user overrides.
func (s *Store) AllPerms() ([]PermRow, error) {
	rows, err := s.db.Query(`SELECT username, feature, allowed FROM perms
		ORDER BY username='*' DESC, username, feature`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PermRow
	for rows.Next() {
		var p PermRow
		var a int
		if err := rows.Scan(&p.Username, &p.Feature, &a); err != nil {
			return nil, err
		}
		p.Allowed = a != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

// SaveReconElements upserts the scanned teacher/room/subject set for a school as
// a warm-start seed for the background enumeration. It never deletes rows:
// Element ids only: the name catalog lives in element_names. Mixing the two
// made every known school element count as reconstructed (and thus selectable)
// in the app even though only a fraction have any timetable to load.
// (re)written on every login from masterData), so pruning here would wipe names
// for elements outside the currently-scanned pool.
func (s *Store) SaveReconElements(school string, elems map[string][]int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ins, err := tx.Prepare(`INSERT INTO recon_elements (school, el_type, el_id) VALUES (?,?,?)
		ON CONFLICT(el_type, el_id) DO UPDATE SET school=excluded.school`)
	if err != nil {
		return err
	}
	defer ins.Close()
	for t, ids := range elems {
		for _, id := range ids {
			if _, err := ins.Exec(school, t, id); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		tx.Rollback()
		return err
	}
	return nil
}

// UpsertElementNames records human-readable names for recon elements so the
// CLI can fuzzy-lookup teachers/rooms/subjects once a login has delivered
// masterData. Conflicts on (el_type, el_id) update the name in place.
func (s *Store) UpsertElementNames(school, elType string, names map[int64]string) error {
	if len(names) == 0 {
		return nil
	}
	stmt, err := s.db.Prepare(`INSERT INTO element_names (school, el_type, el_id, name) VALUES (?,?,?,?)
		ON CONFLICT(el_type, el_id) DO UPDATE SET name=excluded.name, school=excluded.school`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for id, name := range names {
		if name == "" {
			continue
		}
		if _, err := stmt.Exec(school, elType, id, name); err != nil {
			return err
		}
	}
	return nil
}

// LoadReconElements returns the persisted teacher/room/subject set as
// type -> [ids] for a school (rows with an unrecorded school match any).
func (s *Store) LoadReconElements(school string) (map[string][]int64, error) {
	rows, err := s.db.Query(`SELECT el_type, el_id FROM recon_elements WHERE school=? OR school=''`, school)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]int64{}
	for rows.Next() {
		var t string
		var id int64
		if err := rows.Scan(&t, &id); err != nil {
			return nil, err
		}
		out[t] = append(out[t], id)
	}
	return out, rows.Err()
}

// SaveReconScanAt records how far a class's recon scan reached. The stored
// horizon is what lets the next StartRecon resume the enumeration at that date
// instead of re-fetching the whole year from the school server.
func (s *Store) SaveReconScanAt(school string, classID int64, until string) error {
	_, err := s.db.Exec(`INSERT INTO recon_scan (school, class_id, scan_until) VALUES (?,?,?)
		ON CONFLICT(school, class_id) DO UPDATE SET scan_until=excluded.scan_until`,
		school, classID, until)
	return err
}

// ReconScan returns the recorded scan horizon per pooled class for a school.
// Classes missing from the map were never scanned.
func (s *Store) ReconScan(school string) (map[int64]string, error) {
	rows, err := s.db.Query(`SELECT class_id, scan_until FROM recon_scan WHERE school=?`, school)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var classID int64
		var until string
		if err := rows.Scan(&classID, &until); err != nil {
			return nil, err
		}
		out[classID] = until
	}
	return out, rows.Err()
}

// ClearReconScan forgets the scan progress of a school so the next StartRecon
// re-scans every pooled class from the year start (the "rescan" escape hatch
// for when new teachers/rooms must be re-enumerated).
func (s *Store) ClearReconScan(school string) error {
	_, err := s.db.Exec(`DELETE FROM recon_scan WHERE school=?`, school)
	return err
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) UpsertUser(u *User) error {
	return s.upsertUser(u, false)
}

// UpsertLoginUser accepts only an identity whose upstream proof already bound
// the credential row to this school. Check again inside the write to cover
// concurrent enrollment and account deletion.
func (s *Store) UpsertLoginUser(u *User) error {
	return s.upsertUser(u, true)
}

func (s *Store) upsertUser(u *User, login bool) error {
	if u.ClassID < 0 {
		// WebUntis uses -1 for "no class"; never persist a negative class id.
		u.ClassID = 0
		u.ClassName = ""
	}
	if u.PersonID < 0 {
		// WebUntis also reports -1 for "no school person" on generic accounts.
		u.PersonID = 0
	}
	now := time.Now()
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now
	}
	u.Username = norm(u.Username)
	// If the canonical lowercase row does not exist yet but a differently-cased
	// variant does (e.g. a login right after a capital-cased account was seeded),
	// collapse the variants first so the upsert below re-targets the merged row
	// instead of creating yet another case-duplicate.
	var existingSchool string
	isNew := false
	err := s.db.QueryRow(`SELECT school FROM users WHERE username=?`, u.Username).Scan(&existingSchool)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		isNew = true
		if s.hasCaseVariant(u.Username) {
			if err := s.normalizeUsernames(); err != nil {
				return err
			}
			err = s.db.QueryRow(`SELECT school FROM users WHERE username=?`, u.Username).Scan(&existingSchool)
			switch {
			case err == nil:
				isNew = false
			case errors.Is(err, sql.ErrNoRows):
				isNew = true
			default:
				return err
			}
		}
	case err != nil:
		return err
	}
	if u.School == "" {
		u.School = existingSchool
		if u.School == "" {
			defaultSchool, _, err := s.GetSetting(accountDefaultSchool)
			if err != nil {
				return err
			}
			u.School = defaultSchool
		}
	}
	admin := 0
	if u.Admin && !login {
		admin = 1
	}
	res, err := s.db.Exec(`INSERT INTO users
		(username, password, method, person_id, person_type, class_id, class_name, email, display_name, created_at, last_seen, school, admin)
		SELECT ?,?,?,?,?,?,?,?,?,?,?,?,?
		WHERE NOT ? OR EXISTS (SELECT 1 FROM secrets WHERE username=? AND school=?)
		ON CONFLICT(username) DO UPDATE SET
			-- An OTP-only app login carries no reusable credential. Never let it
			-- wipe a password/key already enrolled on this account.
			password=CASE WHEN ? AND excluded.password='' THEN users.password ELSE excluded.password END,
			method=CASE WHEN ? AND excluded.password='' THEN users.method ELSE excluded.method END,
			person_id=excluded.person_id,
			person_type=excluded.person_type,
			class_id=excluded.class_id,
			class_name=excluded.class_name,
			email=excluded.email,
			display_name=excluded.display_name,
			-- School and admin are not part of the upstream profile. A login
			-- (or upsert) that does not know them must not erase them: an empty
			-- school keeps the recorded one, and an admin is only ever added by
			-- an upsert, never silently removed. Demotion goes through SetAdmin.
			school=CASE WHEN excluded.school='' THEN users.school ELSE excluded.school END,
			admin=MAX(users.admin, excluded.admin),
			last_seen=excluded.last_seen
		WHERE NOT ? OR users.school=excluded.school`,
		u.Username, u.Password, u.Method, u.PersonID, u.PersonType,
		u.ClassID, u.ClassName, u.Email, u.DisplayName,
		u.CreatedAt.Unix(), now.Unix(), u.School, admin,
		login, u.Username, u.School, login, login, login)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrAccountSchool
	}
	if isNew {
		// Apply the operator's default permission set only on the first insert.
		// An existing account keeps exactly the flags an admin gave it.
		return s.applyDefaultPerms(u.Username)
	}
	return nil
}

func (s *Store) Touch(username string) error {
	_, err := s.db.Exec(`UPDATE users SET last_seen=? WHERE username=?`, time.Now().Unix(), norm(username))
	return err
}

// TouchPull stamps the last time this account's saved credential was used to
// fetch upstream data (pooled timetables, analytics, reconstruction, etc.).
// It is distinct from Touch/last_seen, which records the last app login.
func (s *Store) TouchPull(username string) error {
	_, err := s.db.Exec(`UPDATE users SET last_pull=? WHERE username=?`, time.Now().Unix(), norm(username))
	return err
}

// LastPulls returns the last upstream-pull timestamp for every user, in Unix
// seconds (0 when the account has never been used to pull data).
func (s *Store) LastPulls() (map[string]int64, error) {
	rows, err := s.db.Query(`SELECT username, last_pull FROM users`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var name string
		var ts int64
		if err := rows.Scan(&name, &ts); err != nil {
			return nil, err
		}
		out[name] = ts
	}
	return out, rows.Err()
}

func (s *Store) GetUser(username string) (*User, error) {
	return s.scanUser(s.db.QueryRow(
		`SELECT `+userCols+` FROM users WHERE username=?`,
		norm(username)))
}

// GetUserAnyCase resolves a username regardless of the casing stored in the
// database. A login (or admin action) under a different case must find the
// existing profile before the write-time merge canonicalizes it; the exact
// GetUser lookup would otherwise miss the row and lose its admin flag/school.
func (s *Store) GetUserAnyCase(username string) (*User, error) {
	return s.scanUser(s.db.QueryRow(
		`SELECT `+userCols+` FROM users WHERE username=? COLLATE NOCASE
		 ORDER BY last_seen DESC, id DESC LIMIT 1`,
		norm(username)))
}

// GetUserInSchool returns a user only if that user belongs to the named school.
// GetUser ignores the school, so in a multi-school deployment where two schools
// have a student of the same name it answers with whichever row came first —
// enough to reject a valid username, or to accept one that exists only in the
// other school. A row with no school predates multi-school and is accepted for
// any school, but only when no row for that school exists.
func (s *Store) GetUserInSchool(school, username string) (*User, error) {
	return s.scanUser(s.db.QueryRow(
		`SELECT `+userCols+` FROM users WHERE username=? AND (school=? OR school='')
		ORDER BY school='' LIMIT 1`, norm(username), school))
}

// UserByPersonID returns a user with the given person id, preferring the most
// recently active one.
func (s *Store) UserByPersonID(personID int64) (*User, error) {
	return s.scanUser(s.db.QueryRow(`SELECT `+userCols+`
		FROM users WHERE person_id=? ORDER BY last_seen DESC, id DESC LIMIT 1`, personID))
}

// StudentByPersonID resolves a personal timetable within its school. Upstream
// person IDs can overlap across schools.
func (s *Store) StudentByPersonID(school string, personID int64) (*User, error) {
	return s.scanUser(s.db.QueryRow(`SELECT `+userCols+`
		FROM users WHERE person_id=? AND person_type=5 AND (school=? OR school='')
		ORDER BY (school=?) DESC, last_seen DESC, id DESC LIMIT 1`, personID, school, school))
}

// ClassForPerson returns the class a student person belongs to, so change
// events for that class can be fanned out to student-targeted topics.
func (s *Store) ClassForPerson(school string, personID int64) (int64, error) {
	var c int64
	err := s.db.QueryRow(`SELECT class_id FROM users
		WHERE person_id=? AND person_type=5 AND class_id>0 AND (school=? OR school='')
		ORDER BY last_seen DESC, id DESC LIMIT 1`, personID, school).Scan(&c)
	if err != nil {
		return 0, err
	}
	return c, nil
}

// Pool returns the pooled classes for a school: every class whose users belong
// to the given school (or whose school has not been recorded, a pre-multi-
// school account, treated as matching any school). An empty school matches every
// school, which is what the admin dashboard's overview wants.
//
// The empty case needs its own SQL rather than a parameter: passing "" as the
// bound value turns `(school=? OR school=”)` into `school=” OR school=”`,
// which matches only the legacy rows with no school recorded — so a dashboard
// overview over a single-school deployment asked for the pool of its own school
// and was told the pool was empty.
// Sharing permission controls donation, independently of viewing permissions.
// Materialise candidates before resolving permissions: nested queries must not
// hold a users cursor open. Class-specific queries retain the class/school index.
func (s *Store) poolCandidates(db queryReader, school string, classID int64, replayOnly, allSchools bool) ([]*User, error) {
	query := `SELECT ` + userCols + ` FROM users WHERE class_id>0`
	args := []any{}
	if classID > 0 {
		query = `SELECT ` + userCols + ` FROM users WHERE class_id=?`
		args = append(args, classID)
	}
	if !allSchools {
		query += ` AND (school=? OR school='')`
		args = append(args, school)
	}
	if replayOnly {
		query += ` AND password<>''`
	}
	if classID == 0 {
		query += ` ORDER BY class_id,class_name DESC`
	} else {
		query += ` ORDER BY last_seen DESC,id DESC`
	}
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var users []*User
	for rows.Next() {
		u, e := s.scanUserRow(rows)
		if e != nil {
			return nil, e
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

func (s *Store) SharesTimetable(school string, u *User) bool {
	if u == nil {
		return false
	}
	if u.School != "" {
		school = u.School
	}
	return s.EffectiveHas(school, u, access.CapPoolTimetableShare)
}

func (s *Store) Pool(school string) ([]Class, error) {
	tx, err := s.beginRead()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	users, err := s.poolCandidates(tx, school, 0, false, school == "")
	if err != nil {
		return nil, err
	}
	classes := map[int64]string{}
	scopes := map[string]*poolSharing{}
	for _, u := range users {
		if u.ClassID <= 0 || (school != "" && u.School != "" && u.School != school) {
			continue
		}
		// Candidates arrive with the preferred display name first. Stop
		// resolving permissions for a class once one donor qualifies.
		if _, ok := classes[u.ClassID]; ok {
			continue
		}
		donorSchool := u.School
		if donorSchool == "" {
			donorSchool = school
		}
		scope := scopes[donorSchool]
		if scope == nil {
			scope, err = newPoolSharing(tx, donorSchool)
			if err != nil {
				return nil, err
			}
			scopes[donorSchool] = scope
		}
		allowed, err := scope.allows(u)
		if err != nil {
			return nil, err
		}
		if !allowed {
			continue
		}
		classes[u.ClassID] = u.ClassName
	}
	out := make([]Class, 0, len(classes))
	for id, name := range classes {
		out = append(out, Class{ID: id, Name: name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *Store) UserCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (s *Store) PoolContains(school string, classID int64) (bool, error) {
	user, err := s.classContributor(school, classID, false)
	return user != nil, err
}

// OwnerForClass never uses an account that has opted out of sharing.
func (s *Store) OwnerForClass(school string, classID int64) (*User, error) {
	return s.classContributor(school, classID, true)
}

func (s *Store) classContributor(school string, classID int64, replayOnly bool) (*User, error) {
	if classID <= 0 {
		return nil, nil
	}
	tx, err := s.beginRead()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	users, err := s.poolCandidates(tx, school, classID, replayOnly, false)
	if err != nil {
		return nil, err
	}
	if len(users) == 0 {
		return nil, nil
	}
	scope, err := newPoolSharing(tx, school)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		if allowed, err := scope.allows(u); err == nil && allowed {
			return u, nil
		}
	}
	return nil, nil
}

// BoostedSourceAccounts returns all users with replayable secrets (password <> ”)
// who have a recognised teacher identity (person_type 1 or 2). These are the "teacher accounts
// lying around" that a boosted user draws raw data from.
func (s *Store) BoostedSourceAccounts(school string) ([]*User, error) {
	rows, err := s.db.Query(`SELECT `+userCols+`
		FROM users WHERE password<>'' AND person_type IN (1,2) AND (school=? OR school='')
		ORDER BY last_seen DESC`, school)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := s.scanUserRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) AnyUser(school string) (*User, error) {
	return s.scanUser(s.db.QueryRow(`SELECT `+userCols+`
		FROM users WHERE school=? OR school='' ORDER BY last_seen DESC, id DESC LIMIT 1`, school))
}

// ListUsers returns every account, most recently seen first.
func (s *Store) ListUsers() ([]*User, error) {
	rows, err := s.db.Query(`SELECT ` + userCols + ` FROM users ORDER BY last_seen DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := s.scanUserRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ListStudents returns student accounts (person_type 5 = pupil, as stamped by
// upstream logins) with a person ID, ordered by class then display name.
// Teachers and unlogged-in accounts are excluded so the admin student picker
// never overlaps the teacher/room/subject pickers. Unrecorded-school accounts
// (school=”) count for any school.
func (s *Store) ListStudents(school string) ([]*User, error) {
	rows, err := s.db.Query(`SELECT `+userCols+`
		FROM users WHERE person_id > 0 AND person_type = 5 AND (school=? OR school='')
		ORDER BY class_name, display_name, username`, school)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := s.scanUserRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// DeleteUser removes an account plus its secret, per-user permission overrides
// private data, subscriptions, app sessions and personal calendar tokens. Global switches are
// untouched.
func (s *Store) DeleteUser(username string) (int64, error) {
	return s.clearUserData(username, false)
}

// ClearUserData removes everything tied to an account while keeping the account
// itself (and its school and admin flag) so the next sign-in re-enrols it cleanly.
// Credentials, upstream identity/class, per-user permissions, sessions, tokens,
// subscriptions and private data are all removed.
func (s *Store) ClearUserData(username string) (int64, error) {
	return s.clearUserData(username, true)
}

func (s *Store) clearUserData(username string, keepAccount bool) (int64, error) {
	username = norm(username)
	u, err := s.GetUser(username)
	if err != nil {
		return 0, err
	}
	if !keepAccount && u == nil {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	n := int64(0)
	var del func(q string, args ...any) error
	del = func(q string, args ...any) error {
		res, err := tx.Exec(q, args...)
		if err != nil {
			return err
		}
		c, _ := res.RowsAffected()
		n += c
		return nil
	}
	if keepAccount {
		res, err := tx.Exec(`UPDATE users SET password='', method='password', person_id=0, person_type=0,
			class_id=0, class_name='', email='', display_name='', last_seen=0, last_pull=0 WHERE username=?`, username)
		if err != nil {
			tx.Rollback()
			return 0, err
		}
		c, _ := res.RowsAffected()
		n += c
	} else if err := del(`DELETE FROM users WHERE username=?`, username); err != nil {
		tx.Rollback()
		return 0, err
	}
	for _, table := range []string{"proxy_sessions", "homework_done", "absence_notes", "student_events", "student_event_versions", "event_absences"} {
		if err := del("DELETE FROM "+table+" WHERE username=?", username); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	for _, table := range []string{"class_tokens", "webhooks", "ntfy_topics", "outage_ntfy"} {
		if err := del("DELETE FROM "+table+" WHERE created_by=? COLLATE NOCASE", username); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	if err := del(`DELETE FROM account_person_links WHERE username=?`, username); err != nil {
		tx.Rollback()
		return 0, err
	}
	suffix := controlKey("", username)
	if err := del(`DELETE FROM settings WHERE (key LIKE 'analytics-access/%' OR key LIKE 'admission-identity/%' OR key LIKE 'default-groups/%' OR key LIKE 'compatibility/%') AND substr(key,-length(?))=?`, suffix, suffix); err != nil {
		tx.Rollback()
		return 0, err
	}
	for _, table := range []string{"user_cap_groups", "user_cap_grants", "user_cap_prefs"} {
		if err := del("DELETE FROM "+table+" WHERE username=?", username); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	if err := del(`DELETE FROM secrets WHERE username=?`, username); err != nil {
		tx.Rollback()
		return 0, err
	}
	if err := del(`DELETE FROM perms WHERE username=? AND username<>?`, username, globalPermUser); err != nil {
		tx.Rollback()
		return 0, err
	}
	if u != nil && u.PersonID > 0 {
		if err := del(`DELETE FROM class_tokens WHERE person_id=? AND class_id=0 AND school=?`, u.PersonID, u.School); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		tx.Rollback()
		return 0, err
	}
	return n, nil
}

// RepairIncompleteUser removes the stale class donation of an account that has
// no reusable credential, so it stops being counted as an ownerless pooled
// class. Everything else — person identity, role, permissions, group
// assignments, tokens and private data — is deliberately left untouched; the
// user keeps the exact same access once they sign in again.
func (s *Store) RepairIncompleteUser(username string) (int64, error) {
	username = norm(username)
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	res, err := tx.Exec(`UPDATE users SET class_id=0, class_name='', last_seen=0, last_pull=0 WHERE username=?`, username)
	if err != nil {
		tx.Rollback()
		return 0, err
	}
	n, _ := res.RowsAffected()
	if _, err := tx.Exec(`DELETE FROM proxy_sessions WHERE username=?`, username); err != nil {
		tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		tx.Rollback()
		return 0, err
	}
	return n, nil
}

// IncompleteAccounts lists accounts that donated a class to the pool without a
// reusable credential. They cannot fetch background timetables for that class
// and must sign in again with a password or app key.
func (s *Store) IncompleteAccounts() ([]string, error) {
	rows, err := s.db.Query(`SELECT u.username FROM users u
		LEFT JOIN secrets s ON s.username=u.username
		WHERE u.password='' AND COALESCE(s.secret,'')='' AND COALESCE(s.password,'')=''
			AND (u.class_id>0 OR u.class_name<>'')
		ORDER BY u.username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func (s *Store) scanUser(row *sql.Row) (*User, error) {
	var u User
	var ca, ls int64
	var admin int
	err := row.Scan(&u.ID, &u.Username, &u.Password, &u.Method, &u.PersonID, &u.PersonType,
		&u.ClassID, &u.ClassName, &u.Email, &u.DisplayName, &ca, &ls, &u.School, &admin)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.Admin = admin != 0
	u.CreatedAt = time.Unix(ca, 0)
	u.LastSeen = time.Unix(ls, 0)
	return &u, nil
}

// scanUserRow is the *sql.Rows equivalent of scanUser.
func (s *Store) scanUserRow(row *sql.Rows) (*User, error) {
	var u User
	var ca, ls int64
	var admin int
	err := row.Scan(&u.ID, &u.Username, &u.Password, &u.Method, &u.PersonID, &u.PersonType,
		&u.ClassID, &u.ClassName, &u.Email, &u.DisplayName, &ca, &ls, &u.School, &admin)
	if err != nil {
		return nil, err
	}
	u.Admin = admin != 0
	u.CreatedAt = time.Unix(ca, 0)
	u.LastSeen = time.Unix(ls, 0)
	return &u, nil
}

func (s *Store) CreateClassToken(t *ClassToken) error {
	days := t.Days
	if days <= 0 {
		days = 30
	}
	_, err := s.db.Exec(`INSERT INTO class_tokens (token, school, class_id, person_id, element_type, element_id, timezone, days, created_at, last_access, created_by)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, t.Token, t.School, t.ClassID, t.PersonID, t.ElementType, t.ElementID, t.Timezone, days, t.CreatedAt, t.LastAccess, t.CreatedBy)
	return err
}

// classTokenSelect is the shared column list for the per-element dedup lookups.
const classTokenSelect = `SELECT token, school, class_id, person_id, element_type, element_id, timezone, days, created_at, last_access, created_by
	FROM class_tokens WHERE `

// ClassTokenForClass returns the existing token for a school+class, if any.
// createdBy, when non-empty, restricts the match to one owner: the self-service
// mint is per-user, so an app user never receives (or silently reuses) a token
// an admin or the CLI created. Admin tooling passes "" to reuse the single
// shared per-element token.
func (s *Store) ClassTokenForClass(school string, classID int64, createdBy string) (*ClassToken, error) {
	q := classTokenSelect + `school=? AND class_id=?`
	args := []any{school, classID}
	if createdBy != "" {
		q += ` AND created_by=?`
		args = append(args, createdBy)
	}
	return s.scanClassToken(s.db.QueryRow(q, args...))
}

// ClassTokenForPerson returns the existing personal token for a school+person.
// createdBy scopes the match to one owner; see ClassTokenForClass.
func (s *Store) ClassTokenForPerson(school string, personID int64, createdBy string) (*ClassToken, error) {
	q := classTokenSelect + `school=? AND person_id=?`
	args := []any{school, personID}
	if createdBy != "" {
		q += ` AND created_by=?`
		args = append(args, createdBy)
	}
	return s.scanClassToken(s.db.QueryRow(q, args...))
}

// ClassTokenForElement returns the existing token for a school+element type+id.
// createdBy, when non-empty, restricts the match to one owner (see
// ClassTokenForClass); "" matches the shared token regardless of owner.
func (s *Store) ClassTokenForElement(school, elType string, elID int64, createdBy string) (*ClassToken, error) {
	q := classTokenSelect + `school=? AND element_type=? AND element_id=?`
	args := []any{school, elType, elID}
	if createdBy != "" {
		q += ` AND created_by=?`
		args = append(args, createdBy)
	}
	return s.scanClassToken(s.db.QueryRow(q, args...))
}

func (s *Store) ClassTokenByToken(token string) (*ClassToken, error) {
	return s.scanClassToken(s.db.QueryRow(`SELECT token, school, class_id, person_id, element_type, element_id, timezone, days, created_at, last_access, created_by
		FROM class_tokens WHERE token=?`, token))
}

func (s *Store) scanClassToken(row *sql.Row) (*ClassToken, error) {
	var t ClassToken
	err := row.Scan(&t.Token, &t.School, &t.ClassID, &t.PersonID, &t.ElementType, &t.ElementID, &t.Timezone, &t.Days, &t.CreatedAt, &t.LastAccess, &t.CreatedBy)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if t.Days <= 0 {
		t.Days = 30
	}
	return &t, nil
}

// ListClassTokensByUser returns the calendar subscription tokens created by one
// user, newest first. The self-service list must never expose another user's
// tokens, so it scopes on created_by rather than returning every row.
func (s *Store) ListClassTokensByUser(createdBy string) ([]*ClassToken, error) {
	rows, err := s.db.Query(`SELECT token, school, class_id, person_id, element_type, element_id, timezone, days, created_at, last_access, created_by
		FROM class_tokens WHERE created_by=? ORDER BY created_at DESC`, createdBy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ClassToken
	for rows.Next() {
		var t ClassToken
		if err := rows.Scan(&t.Token, &t.School, &t.ClassID, &t.PersonID, &t.ElementType, &t.ElementID, &t.Timezone, &t.Days, &t.CreatedAt, &t.LastAccess, &t.CreatedBy); err != nil {
			return nil, err
		}
		if t.Days <= 0 {
			t.Days = 30
		}
		out = append(out, &t)
	}
	return out, rows.Err()
}

// ListClassTokens returns every calendar subscription token, newest first.
func (s *Store) ListClassTokens() ([]*ClassToken, error) {
	rows, err := s.db.Query(`SELECT token, school, class_id, person_id, element_type, element_id, timezone, days, created_at, last_access, created_by
		FROM class_tokens ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ClassToken
	for rows.Next() {
		var t ClassToken
		if err := rows.Scan(&t.Token, &t.School, &t.ClassID, &t.PersonID, &t.ElementType, &t.ElementID, &t.Timezone, &t.Days, &t.CreatedAt, &t.LastAccess, &t.CreatedBy); err != nil {
			return nil, err
		}
		if t.Days <= 0 {
			t.Days = 30
		}
		out = append(out, &t)
	}
	return out, rows.Err()
}

// RotateClassToken replaces a calendar token with a freshly generated one while
// keeping its school, element, timezone, lookahead and owner. The old value is
// deleted in the same transaction, so a rotation can never leave two live
// credentials for one subscription.
func (s *Store) RotateClassToken(oldToken, newToken string, now int64) (*ClassToken, error) {
	old, err := s.ClassTokenByToken(oldToken)
	if err != nil || old == nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO class_tokens (token, school, class_id, person_id, element_type, element_id, timezone, days, created_at, last_access, created_by)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		newToken, old.School, old.ClassID, old.PersonID, old.ElementType, old.ElementID,
		old.Timezone, old.Days, now, now, old.CreatedBy); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM class_tokens WHERE token=?`, oldToken); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	rotated := *old
	rotated.Token = newToken
	rotated.CreatedAt = now
	rotated.LastAccess = now
	return &rotated, nil
}

// DeleteClassToken removes a calendar subscription token by its value.
func (s *Store) DeleteClassToken(token string) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM class_tokens WHERE token=?`, token)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// TouchClassToken updates the last-access timestamp of an existing token.
func (s *Store) TouchClassToken(token string, at int64) error {
	_, err := s.db.Exec(`UPDATE class_tokens SET last_access=? WHERE token=?`, at, token)
	return err
}

// UpdateClassTokenDays changes the lookahead window (days) of a calendar token.
func (s *Store) UpdateClassTokenDays(token string, days int) (int64, error) {
	res, err := s.db.Exec(`UPDATE class_tokens SET days=? WHERE token=?`, days, token)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListElementsWithNames returns every persisted element ID and its name,
// grouped by element type (CLASS, TEACHER, ROOM, SUBJECT). Rows from
// unrecorded schools (school=”) count for every school. Used by the admin
// search picker so the dashboard never needs a live upstream call.
func (s *Store) ListElementsWithNames(school string) (map[string]map[int64]string, error) {
	rows, err := s.db.Query(
		`SELECT el_type, el_id, name FROM element_names WHERE (school=? OR school='') AND name!=''`,
		school)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[int64]string{}
	for rows.Next() {
		var t string
		var id int64
		var name string
		if err := rows.Scan(&t, &id, &name); err != nil {
			return nil, err
		}
		if out[t] == nil {
			out[t] = map[int64]string{}
		}
		out[t][id] = name
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Master element names (for CLI fuzzy lookup)
// ---------------------------------------------------------------------------

// SaveMasterNames persists element names from the upstream master data fetch.
// The map is a complete snapshot of one element type for the school, so rows for
// that (school, type) that the snapshot no longer lists are pruned: a rename or a
// removal upstream would otherwise leave a stale name in the catalog forever and
// the scan in LookupElement would keep growing. Rows with an empty school are
// shared across deployments and are never pruned.
func (s *Store) SaveMasterNames(school, elType string, names map[int64]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	up, err := tx.Prepare(`INSERT INTO element_names (school, el_type, el_id, name) VALUES (?,?,?,?)
		ON CONFLICT(el_type, el_id) DO UPDATE SET name=excluded.name`)
	if err != nil {
		return err
	}
	defer up.Close()
	for id, name := range names {
		if _, err := up.Exec(school, elType, id, name); err != nil {
			return err
		}
	}
	if school != "" {
		// Mark the snapshot then delete the stragglers. A temp table avoids
		// building an IN list whose length is bounded only by the catalog size.
		if _, err := tx.Exec(`CREATE TEMP TABLE IF NOT EXISTS keep_element_names (el_id INTEGER PRIMARY KEY)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM keep_element_names`); err != nil {
			return err
		}
		ins, err := tx.Prepare(`INSERT OR IGNORE INTO keep_element_names (el_id) VALUES (?)`)
		if err != nil {
			return err
		}
		defer ins.Close()
		for id := range names {
			if _, err := ins.Exec(id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM element_names
			WHERE school=? AND el_type=? AND el_id NOT IN (SELECT el_id FROM keep_element_names)`,
			school, elType); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		tx.Rollback()
		return err
	}
	return nil
}

// LookupElement resolves a user-provided name or numeric ID to an element ID.
// It supports:
//   - pure numeric input → returned as-is (validated to be > 0)
//   - exact case-insensitive name match → returned
//   - unique substring match → returned
//   - multiple matches → error with candidates listed
//   - no match → error with closest Levenshtein suggestions
//
// Rows from unrecorded-school entries (school=”) match any school.
func (s *Store) LookupElement(school, elType, input string) (int64, error) {
	// Pure numeric → use directly
	if id, ok := parseID(input); ok {
		return id, nil
	}

	// Fetch all elements of this type with names
	rows, err := s.db.Query(`SELECT el_id, name FROM element_names WHERE el_type=? AND (school=? OR school='') AND name!=''`, elType, school)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type elem struct {
		id   int64
		name string
	}
	var all []elem
	for rows.Next() {
		var e elem
		if err := rows.Scan(&e.id, &e.name); err != nil {
			return 0, err
		}
		all = append(all, e)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(all) == 0 {
		return 0, fmt.Errorf("no %s elements with known names in the database", elType)
	}

	query := strings.ToLower(input)

	// 1. Exact match
	for _, e := range all {
		if strings.ToLower(e.name) == query {
			return e.id, nil
		}
	}

	// 2. Substring match
	var subMatches []elem
	for _, e := range all {
		if strings.Contains(strings.ToLower(e.name), query) {
			subMatches = append(subMatches, e)
		}
	}
	if len(subMatches) == 1 {
		return subMatches[0].id, nil
	}
	if len(subMatches) > 1 {
		names := make([]string, len(subMatches))
		for i, e := range subMatches {
			names[i] = fmt.Sprintf("%s (id=%d)", e.name, e.id)
		}
		return 0, fmt.Errorf("ambiguous %q — did you mean:\n  %s", input, strings.Join(names, "\n  "))
	}

	// 3. Levenshtein suggestions
	type candidate struct {
		name string
		id   int64
		dist int
	}
	var cands []candidate
	for _, e := range all {
		d := levenshtein(strings.ToLower(e.name), query)
		if d <= 3 {
			cands = append(cands, candidate{e.name, e.id, d})
		}
	}
	if len(cands) > 0 {
		// Sort by distance, then alphabetically
		for i := 1; i < len(cands); i++ {
			for j := i; j > 0 && (cands[j].dist < cands[j-1].dist ||
				(cands[j].dist == cands[j-1].dist && cands[j].name < cands[j-1].name)); j-- {
				cands[j], cands[j-1] = cands[j-1], cands[j]
			}
		}
		names := make([]string, 0, len(cands))
		for _, c := range cands {
			names = append(names, fmt.Sprintf("%s (id=%d)", c.name, c.id))
		}
		return 0, fmt.Errorf("%q not found — did you mean:\n  %s", input, strings.Join(names, "\n  "))
	}

	return 0, fmt.Errorf("%q not found among %ss", input, elType)
}

// ElementName resolves a recon element's display name by id. It is used to
// match teacher/room/subject-targeted notifications against change rows.
func (s *Store) ElementName(school, elType string, id int64) string {
	if id <= 0 {
		return ""
	}
	var name string
	err := s.db.QueryRow(`SELECT name FROM element_names
		WHERE el_type=? AND el_id=? AND (school=? OR school='') AND name!=''`, elType, id, school).Scan(&name)
	if err != nil {
		// Fallback for rows written before names moved to element_names.
		err = s.db.QueryRow(`SELECT name FROM recon_elements
			WHERE el_type=? AND el_id=? AND (school=? OR school='') AND name!=''`, elType, id, school).Scan(&name)
		if err != nil {
			return ""
		}
	}
	return name
}

func parseID(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	var id int64
	for _, c := range s {
		id = id*10 + int64(c-'0')
	}
	return id, id > 0
}

// levenshtein computes the edit distance between two strings.
func levenshtein(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = min3(curr[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

func min3(a, b, c int) int {
	if a < b {
		if a < c {
			return a
		}
		return c
	}
	if b < c {
		return b
	}
	return c
}

// PeriodRow is the persistent snapshot of one period used for change detection.
type PeriodRow struct {
	PeriodID    int64
	Kind        string // ADDED, CHANGED or REMOVED
	Start       string
	End         string
	Subject     string
	Room        string
	Teacher     string
	Description string
	ModVer      int64
}

func (s *Store) ClassVersion(school string, classID int64) int64 {
	var v int64
	_ = s.db.QueryRow(`SELECT version FROM timetable_versions WHERE school=? AND class_id=?`, school, classID).Scan(&v)
	return v
}

// ObservedWindowEnd returns the last date the class's polling window reached
// (YYYY-MM-DD), or "" when no windowed poll has been recorded.
func (s *Store) ObservedWindowEnd(school string, classID int64) string {
	var v string
	_ = s.db.QueryRow(`SELECT observed_end FROM timetable_versions WHERE school=? AND class_id=?`,
		school, classID).Scan(&v)
	return v
}

// ObservedWindowStart returns the earliest date the class's polling window has
// ever reached (YYYY-MM-DD), or "" when no windowed poll has been recorded.
// It only moves backwards: a window that temporarily widens keeps the earlier
// date as observed forever.
func (s *Store) ObservedWindowStart(school string, classID int64) string {
	var v string
	_ = s.db.QueryRow(`SELECT observed_start FROM timetable_versions WHERE school=? AND class_id=?`,
		school, classID).Scan(&v)
	return v
}

// SchoolVersion returns the highest class version in a school: a monotone
// counter that only advances when a polled class timetable actually changed
// (see ReplaceClassSnapshot). Used as a coarse change counter for feeds that
// are not tied to a single class, e.g. reconstructed teacher/room/subject ICS.
func (s *Store) SchoolVersion(school string) int64 {
	var v int64
	_ = s.db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM timetable_versions WHERE school=?`, school).Scan(&v)
	return v
}

// LoadClassSnapshot returns the latest known periods for a class.
func (s *Store) LoadClassSnapshot(school string, classID int64) ([]PeriodRow, error) {
	rows, err := s.db.Query(`SELECT period_id, kind, start, end, subject, room, teacher, description, mod_ver
		FROM timetable_changes WHERE school=? AND class_id=? ORDER BY period_id`, school, classID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PeriodRow
	for rows.Next() {
		var r PeriodRow
		if err := rows.Scan(&r.PeriodID, &r.Kind, &r.Start, &r.End, &r.Subject, &r.Room, &r.Teacher, &r.Description, &r.ModVer); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReplaceClassSnapshot transactionally rewrites the snapshot for a class and
// returns the number of rows whose mod version changed. See ApplyClassSnapshot
// for the change-detection rules; this is the form that queues no deliveries.
func (s *Store) ReplaceClassSnapshot(school string, classID int64, next []PeriodRow, newVer int64, dropRemovedBefore string) (int, error) {
	return s.ApplyClassSnapshot(school, classID, next, newVer, dropRemovedBefore, nil)
}

// Enqueuer queues one pending delivery while a snapshot transaction is still
// open. put writes the row into notification_outbox on the transaction's own
// connection, so the queue entry and the version bump commit together.
type Enqueuer func(changed []PeriodRow, put func(dest string, destID int64, payload []byte) error) error

// ApplyClassSnapshot transactionally rewrites the snapshot for a class. It
// returns the number of rows whose mod version changed. Removed periods whose
// start date is before dropRemovedBefore (format YYYY-MM-DD) are silently
// deleted rather than being reported, so periods that merely age out of the
// sliding fetch window do not trigger spurious REMOVED notifications.
//
// When the change is non-empty and enqueue is non-nil, enqueue is called with
// the changed rows while the transaction is still open, so queued deliveries
// become durable in the very same commit that stamps newVer. That ordering is
// the point: the version bump and the notification must not be able to disagree.
// Before this, the version was committed first and the send was fired from a
// goroutine afterwards, so a failed or dropped send lost the notification
// permanently — the next poll saw no change and re-sent nothing.
//
// enqueue must not query the Store. The pool runs a single connection, so a
// read inside this transaction would wait for the very connection the
// transaction holds and deadlock. Anything needed while enqueueing — such as
// the list of webhooks and ntfy topics — has to be read beforehand.
func (s *Store) ApplyClassSnapshot(school string, classID int64, next []PeriodRow, newVer int64, dropRemovedBefore string, enqueue Enqueuer) (int, error) {
	return s.applyClassSnapshot(school, classID, next, newVer, dropRemovedBefore, "", "", enqueue)
}

// ApplyClassSnapshotWindow is ApplyClassSnapshot with the dates the fetched
// window covers (YYYY-MM-DD). A lesson on a date the previous window did not
// reach has never been observed before, so it is stored as a baseline snapshot
// row instead of an ADDED change: the window widening at either edge (a new day
// at midnight, or an earlier day when the app asks for a whole school week) must
// not announce a whole day of lessons to every subscriber. An empty
// observedStart and observedEnd keep the legacy behaviour, where every
// previously unseen period is ADDED.
func (s *Store) ApplyClassSnapshotWindow(school string, classID int64, next []PeriodRow, newVer int64, dropRemovedBefore, observedStart, observedEnd string, enqueue Enqueuer) (int, error) {
	return s.applyClassSnapshot(school, classID, next, newVer, dropRemovedBefore, observedStart, observedEnd, enqueue)
}

func (s *Store) applyClassSnapshot(school string, classID int64, next []PeriodRow, newVer int64, dropRemovedBefore, observedStart, observedEnd string, enqueue Enqueuer) (int, error) {
	old, err := s.LoadClassSnapshot(school, classID)
	if err != nil {
		return 0, err
	}
	oldByID := map[int64]PeriodRow{}
	for _, r := range old {
		oldByID[r.PeriodID] = r
	}
	changed := 0
	var changedRows []PeriodRow
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// The version row holds both the current version and the window marker.
	// Read them on the transaction's own connection: the caller computed newVer
	// from a separate read, and baseline rows must carry a version that is not
	// newer than the version actually stored.
	var prevVer int64
	var prevObservedStart, prevObservedEnd string
	_ = tx.QueryRow(`SELECT version, observed_start, observed_end FROM timetable_versions WHERE school=? AND class_id=?`,
		school, classID).Scan(&prevVer, &prevObservedStart, &prevObservedEnd)
	// A row written before observed_start existed knows its far edge but not its
	// near one. Treat today (the drop horizon) as the earliest date it can vouch
	// for: everything earlier is baseline for this one poll, which is the
	// conservative choice. Without this the first poll after the upgrade would
	// announce a whole school week of "new" lessons, which is exactly the burst
	// the marker exists to prevent. The real window start is persisted below, so
	// the fallback only applies once.
	if prevObservedStart == "" && prevObservedEnd != "" && observedStart != "" {
		if dropRemovedBefore != "" {
			prevObservedStart = dropRemovedBefore
		} else {
			prevObservedStart = prevObservedEnd
		}
	}
	// Both markers are monotone: the window edge may only widen. observed_start
	// takes the earliest date ever reached, observed_end the latest.
	newObservedStart := prevObservedStart
	if observedStart != "" && (newObservedStart == "" || observedStart < newObservedStart) {
		newObservedStart = observedStart
	}
	newObservedEnd := prevObservedEnd
	if observedEnd != "" && observedEnd > newObservedEnd {
		newObservedEnd = observedEnd
	}
	if _, err := tx.Exec(`DELETE FROM timetable_changes WHERE school=? AND class_id=?`, school, classID); err != nil {
		return 0, err
	}
	for _, r := range next {
		prev, existed := oldByID[r.PeriodID]
		cur := r
		// A period on a date the window has only just reached was never in the
		// snapshot because it was outside the fetch horizon, not because it was
		// added upstream. It is baseline data: storing it keeps the next diff
		// correct, but it must not count as a change or queue a delivery. This
		// applies at both edges: a new far day at midnight, and an earlier day
		// when the window widens (a Monday-based school week, or Sunday on a
		// Monday).
		date := ""
		if len(r.Start) >= 10 {
			date = r.Start[:10]
		}
		horizon := !existed && date != "" &&
			((prevObservedStart != "" && date < prevObservedStart) ||
				(observedEnd != "" && prevObservedEnd != "" && date > prevObservedEnd))
		// A period that is back after a cancellation is a reinstatement, and
		// kind is deliberately not part of the comparison below. Without this
		// a lesson that was cancelled and then restored with byte-identical
		// data matches UNCHANGED, keeps the mod version it was removed at, and
		// is never announced — the lesson silently reappears on the timetable
		// and nobody is told.
		reinstated := existed && prev.Kind == "REMOVED"
		if horizon {
			cur.Kind = "UNCHANGED"
			cur.ModVer = prevVer
		} else if existed && !reinstated && prev.Start == r.Start && prev.End == r.End &&
			prev.Subject == r.Subject && prev.Room == r.Room && prev.Teacher == r.Teacher && prev.Description == r.Description {
			cur.Kind = "UNCHANGED"
			cur.ModVer = prev.ModVer
		} else {
			cur.ModVer = newVer
			switch {
			case reinstated:
				// ADDED rather than CHANGED: it is back on the timetable, and
				// the digest marks ADDED as "new". CHANGED carries no marker at
				// all, so subscribers would be told a lesson is back without
				// being told which lesson, or that it is back.
				cur.Kind = "ADDED"
			case existed:
				cur.Kind = "CHANGED"
			default:
				cur.Kind = "ADDED"
			}
			changed++
			changedRows = append(changedRows, cur)
		}
		oldByID[r.PeriodID] = cur
		if cur.Kind == "UNCHANGED" {
			// Keep the previous row's values for an unchanged period. A horizon
			// discovery has no previous row, so it keeps the fetched values.
			if !horizon {
				cur.Start, cur.End, cur.Subject, cur.Room, cur.Teacher, cur.Description = prev.Start, prev.End, prev.Subject, prev.Room, prev.Teacher, prev.Description
			}
			rows, err := tx.Exec(`INSERT INTO timetable_changes (school,class_id,period_id,kind,start,end,subject,room,teacher,description,mod_ver)
				VALUES (?,?,?,?,?,?,?,?,?,?,?)`, school, classID, r.PeriodID, cur.Kind, cur.Start, cur.End, cur.Subject, cur.Room, cur.Teacher, cur.Description, cur.ModVer)
			if err != nil {
				return 0, err
			}
			_ = rows
			continue
		}
		if _, err := tx.Exec(`INSERT INTO timetable_changes (school,class_id,period_id,kind,start,end,subject,room,teacher,description,mod_ver)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`, school, classID, cur.PeriodID, cur.Kind, cur.Start, cur.End, cur.Subject, cur.Room, cur.Teacher, cur.Description, cur.ModVer); err != nil {
			return 0, err
		}
	}
	// mark periods present in old but absent from new as REMOVED
	seen := map[int64]bool{}
	for _, r := range next {
		seen[r.PeriodID] = true
	}
	for pid, r := range oldByID {
		if seen[pid] {
			continue
		}
		// silently drop past periods that left the window
		if dropRemovedBefore != "" && len(r.Start) >= 10 && r.Start[:10] < dropRemovedBefore {
			continue
		}
		// A period already recorded as REMOVED is still missing upstream, so
		// there is nothing new to report. Re-insert it with its ORIGINAL mod
		// version so /api/timetable/changes can still see it, but do not stamp
		// the new version and do not count it as changed.
		//
		// Without this, every poll re-stamped the row with the current version
		// and returned changed>0, so one cancelled lesson that had not yet
		// happened re-notified forever: once a minute, all day, per matching
		// subscription. The dropRemovedBefore guard above does not save us,
		// because it only covers periods whose start is already past — and a
		// cancellation is exactly a period that is today or later.
		if r.Kind == "REMOVED" {
			if _, err := tx.Exec(`INSERT INTO timetable_changes (school,class_id,period_id,kind,start,end,subject,room,teacher,description,mod_ver)
				VALUES (?,?,?,?,?,?,?,?,?,?,?)`, school, classID, pid, r.Kind, r.Start, r.End, r.Subject, r.Room, r.Teacher, r.Description, r.ModVer); err != nil {
				return 0, err
			}
			continue
		}
		r.Kind = "REMOVED"
		r.ModVer = newVer
		if _, err := tx.Exec(`INSERT INTO timetable_changes (school,class_id,period_id,kind,start,end,subject,room,teacher,description,mod_ver)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`, school, classID, pid, r.Kind, r.Start, r.End, r.Subject, r.Room, r.Teacher, r.Description, r.ModVer); err != nil {
			return 0, err
		}
		changed++
		changedRows = append(changedRows, r)
	}
	if changed > 0 {
		if _, err := tx.Exec(`INSERT INTO timetable_versions (school,class_id,version,observed_start,observed_end) VALUES (?,?,?,?,?)
			ON CONFLICT(school,class_id) DO UPDATE SET version=excluded.version,
				observed_start=excluded.observed_start,
				observed_end=excluded.observed_end`,
			school, classID, newVer, newObservedStart, newObservedEnd); err != nil {
			return 0, err
		}
		if enqueue != nil {
			put := func(dest string, destID int64, payload []byte) error {
				return insertOutbox(tx, school, classID, newVer, dest, destID, payload, time.Now())
			}
			if err := enqueue(changedRows, put); err != nil {
				// The delivery could not be queued, so the change must not be
				// recorded: committing here would leave the new version in place
				// with nothing to send it, and the next poll would see no change.
				return 0, err
			}
		}
	} else if newObservedStart != prevObservedStart || newObservedEnd != prevObservedEnd {
		// Nothing to announce, but the window moved: remember its new edges so
		// the next poll treats those dates as already observed. Keep the current
		// version, because there is no change for a client to fetch. The markers
		// are monotone above, so a backwards clock cannot un-observe days.
		if _, err := tx.Exec(`INSERT INTO timetable_versions (school,class_id,version,observed_start,observed_end) VALUES (?,?,?,?,?)
			ON CONFLICT(school,class_id) DO UPDATE SET observed_start=excluded.observed_start, observed_end=excluded.observed_end`,
			school, classID, prevVer, newObservedStart, newObservedEnd); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return changed, nil
}

// outboxInserter is satisfied by both *sql.Tx and *sql.DB, so the queue insert
// can run inside the snapshot transaction or standalone.
type outboxInserter interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func insertOutbox(q outboxInserter, school string, classID, version int64, dest string, destID int64, payload []byte, now time.Time) error {
	_, err := q.Exec(`INSERT INTO notification_outbox
		(school,class_id,version,dest,dest_id,payload,state,attempts,last_error,created_at,next_attempt_at)
		VALUES (?,?,?,?,?,?,'pending',0,'',?,0)`,
		school, classID, version, dest, destID, string(payload), now.Unix())
	return err
}

// EnqueueOutbox queues one delivery outside a snapshot transaction. Delivery
// inside ApplyClassSnapshot uses that transaction instead; this exists for
// replaying a failed or dead delivery, and as the seam tests enqueue through.
func (s *Store) EnqueueOutbox(school string, classID, version int64, dest string, destID int64, payload []byte) error {
	return insertOutbox(s.db, school, classID, version, dest, destID, payload, time.Now())
}

// OutboxRow is one queued delivery to one destination.
type OutboxRow struct {
	ID       int64
	School   string
	ClassID  int64
	Version  int64
	Dest     string // "webhook" or "ntfy"
	DestID   int64
	Payload  []byte
	Attempts int
	LastErr  string
	Created  time.Time
}

// OutboxStats counts queued deliveries by state, for the dashboard.
type OutboxStats struct {
	Pending int
	Sending int
	Dead    int
	Sent    int
}

// DueOutbox returns up to limit deliveries that are ready to attempt: state
// pending, and either due now or left behind in 'sending' by a process that died
// mid-flight. Reclaiming 'sending' rows is what makes a crash mid-send
// recoverable rather than a silent loss.
func (s *Store) DueOutbox(now time.Time, limit int) ([]OutboxRow, error) {
	cutoff := now.Unix()
	rows, err := s.db.Query(`SELECT id, school, class_id, version, dest, dest_id, payload,
		attempts, last_error, created_at
		FROM notification_outbox
		WHERE (state='pending' AND next_attempt_at<=?) OR (state='sending')
		ORDER BY id LIMIT ?`, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRow
	for rows.Next() {
		var r OutboxRow
		var created int64
		if err := rows.Scan(&r.ID, &r.School, &r.ClassID, &r.Version, &r.Dest, &r.DestID,
			&r.Payload, &r.Attempts, &r.LastErr, &created); err != nil {
			return nil, err
		}
		r.Created = time.Unix(created, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClaimOutbox marks a row as in flight and returns false if someone else got
// there first.
func (s *Store) ClaimOutbox(id int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE notification_outbox SET state='sending' WHERE id=? AND state='pending'`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetClaimedOutboxPayload keeps the personal payload after timetable checks,
// so retries and delivery history retain the exact verified alert.
func (s *Store) SetClaimedOutboxPayload(id int64, payload []byte) error {
	_, err := s.db.Exec(`UPDATE notification_outbox SET payload=? WHERE id=? AND state='sending'`, string(payload), id)
	return err
}

// DiscardClaimedOutbox removes candidates that did not match a student's own
// timetable without reporting a successful delivery in the outbox history.
func (s *Store) DiscardClaimedOutbox(id int64) error {
	_, err := s.db.Exec(`DELETE FROM notification_outbox WHERE id=? AND state='sending'`, id)
	return err
}

// FinishOutbox records a successful delivery. The row is kept in the 'sent'
// state as delivery history and pruned by age, rather than deleted: an operator
// needs to be able to answer "did the notification actually go out?" without
// reading application logs. next_attempt_at doubles as the completion time.
func (s *Store) FinishOutbox(id int64) error {
	_, err := s.db.Exec(`UPDATE notification_outbox
		SET state='sent', last_error='', next_attempt_at=? WHERE id=? AND state='sending'`,
		time.Now().Unix(), id)
	return err
}

// FailOutbox records a failed attempt and schedules the retry. Once attempts
// reaches maxAttempts the row is marked dead instead, so an unreachable
// destination stops consuming a retry slot forever but stays visible for an
// operator to inspect.
func (s *Store) FailOutbox(id int64, attempts int, cause string, retryAt time.Time, maxAttempts int) error {
	state := "pending"
	if attempts >= maxAttempts {
		state = "dead"
	}
	if len(cause) > 500 {
		cause = cause[:500]
	}
	_, err := s.db.Exec(`UPDATE notification_outbox
		SET state=?, attempts=?, last_error=?, next_attempt_at=? WHERE id=?`,
		state, attempts, cause, retryAt.Unix(), id)
	return err
}

// ReleaseOutboxStale requeues every row abandoned in the 'sending' state.
//
// A worker that dies mid-request leaves its claimed rows behind, and those
// notifications would otherwise never be delivered. This is called once at
// startup, before the worker begins, so no delivery can be in flight and every
// 'sending' row is by definition abandoned. Requeued rows become due
// immediately: the alternative is to silently delay a notification by a stale
// window every restart.
//
// This assumes a single running process, which is how the proxy is deployed.
// With two workers sharing the database, the correct approach is a separate
// claimed_at column and a cutoff; that is not needed here.
func (s *Store) ReleaseOutboxStale() error {
	_, err := s.db.Exec(`UPDATE notification_outbox SET state='pending', next_attempt_at=?
		WHERE state='sending'`, time.Now().Unix())
	return err
}

// OutboxStats counts queued deliveries by state.
func (s *Store) OutboxStats() (OutboxStats, error) {
	var st OutboxStats
	rows, err := s.db.Query(`SELECT state, COUNT(*) FROM notification_outbox GROUP BY state`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return st, err
		}
		switch state {
		case "pending":
			st.Pending = n
		case "sending":
			st.Sending = n
		case "dead":
			st.Dead = n
		case "sent":
			st.Sent = n
		}
	}
	return st, rows.Err()
}

// PruneDeadOutbox deletes deliveries that were parked as dead before the given
// cutoff and returns how many rows went away. A dead row is never retried, so
// without a sweep it would sit in the table for the life of the deployment and
// the table would only grow. next_attempt_at is the closest thing to a death
// timestamp: FailOutbox sets it to the moment the last attempt gave up.
func (s *Store) PruneDeadOutbox(olderThan time.Time) (int64, error) {
	res, err := s.db.Exec(
		`DELETE FROM notification_outbox WHERE state='dead' AND next_attempt_at < ?`,
		olderThan.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RecentDeadOutbox returns the most recent exhausted deliveries, newest first,
// so a failed destination can be diagnosed without opening the database.
func (s *Store) RecentDeadOutbox(limit int) ([]OutboxRow, error) {
	rows, err := s.db.Query(`SELECT id, school, class_id, version, dest, dest_id, payload,
		attempts, last_error, created_at
		FROM notification_outbox WHERE state='dead' ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRow
	for rows.Next() {
		var r OutboxRow
		var created int64
		if err := rows.Scan(&r.ID, &r.School, &r.ClassID, &r.Version, &r.Dest, &r.DestID,
			&r.Payload, &r.Attempts, &r.LastErr, &created); err != nil {
			return nil, err
		}
		r.Created = time.Unix(created, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecentSentOutbox returns the most recent successful deliveries, newest first.
// It is the audit answer to "was this notification sent?", which used to require
// grepping the process log because FinishOutbox deleted the row.
func (s *Store) RecentSentOutbox(limit int) ([]OutboxRow, error) {
	rows, err := s.db.Query(`SELECT id, school, class_id, version, dest, dest_id, payload,
		attempts, last_error, created_at
		FROM notification_outbox WHERE state='sent' ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRow
	for rows.Next() {
		var r OutboxRow
		var created int64
		if err := rows.Scan(&r.ID, &r.School, &r.ClassID, &r.Version, &r.Dest, &r.DestID,
			&r.Payload, &r.Attempts, &r.LastErr, &created); err != nil {
			return nil, err
		}
		r.Created = time.Unix(created, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneSentOutbox deletes successful delivery history older than the cutoff.
// Sent rows are retained for a while so the dashboard can show recent deliveries,
// then swept so the table cannot grow for the life of the deployment.
func (s *Store) PruneSentOutbox(olderThan time.Time) (int64, error) {
	res, err := s.db.Exec(
		`DELETE FROM notification_outbox WHERE state='sent' AND next_attempt_at < ?`,
		olderThan.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SetHomeworkDone records that a student marked a piece of homework done, and
// returns when it happened.
//
// homeworkID is the upstream `homeWorks[].id`, which is stable for the life of
// the assignment. The viewer is the only identity accepted: callers must pass
// the resolved session user, never one taken from a request body.
func (s *Store) SetHomeworkDone(school, username string, homeworkID int64) (time.Time, error) {
	// Truncated to the second, because that is all the column keeps. The value
	// that is written and the value that is returned are the same one, so a client
	// sees the same doneAt right after writing as it does on any later read.
	now := time.Now().Truncate(time.Second)
	_, err := s.db.Exec(`INSERT INTO homework_done (school, username, hw_id, done_at) VALUES (?,?,?,?)
		ON CONFLICT(school, username, hw_id) DO UPDATE SET done_at=excluded.done_at`,
		school, norm(username), homeworkID, now.Unix())
	return now, err
}

// ClearHomeworkDone removes a student's done flag. Clearing an absent flag is
// not an error: the endpoint is idempotent, so a client that toggles twice or
// retries after a dropped response converges on the same state.
func (s *Store) ClearHomeworkDone(school, username string, homeworkID int64) error {
	_, err := s.db.Exec(`DELETE FROM homework_done WHERE school=? AND username=? AND hw_id=?`,
		school, norm(username), homeworkID)
	return err
}

// HomeworkDone returns the student's done flags keyed by homework id. A missing
// flag is simply absent from the map, so enrichment can treat absence as false
// without inventing a row per assignment.
func (s *Store) HomeworkDone(school, username string) (map[int64]time.Time, error) {
	rows, err := s.db.Query(`SELECT hw_id, done_at FROM homework_done WHERE school=? AND username=?`,
		school, norm(username))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]time.Time{}
	for rows.Next() {
		var id, at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = time.Unix(at, 0)
	}
	return out, rows.Err()
}

// HomeworkDoneCount reports how many flags a student has set. It exists so a
// caller can assert on the number of stored rows without enumerating them — the
// idempotency of SetHomeworkDone is a claim about rows, not about a filtered
// view, so a test that only checked HomeworkDone would pass even if a duplicate
// row had been written alongside the one it read back.
func (s *Store) HomeworkDoneCount(school, username string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM homework_done WHERE school=? AND username=?`,
		school, norm(username)).Scan(&n)
	return n, err
}

// PruneHomeworkDone deletes done flags last set before cutoff. It is opt-in
// housekeeping: a flag only matters while its assignment is still visible, but
// the proxy cannot know the upstream retention policy, so an operator decides
// how long to keep them.
func (s *Store) PruneHomeworkDone(cutoff time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM homework_done WHERE done_at < ?`, cutoff.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SetAbsenceNote records a student's private note on one absence and returns when
// it was written.
//
// absenceKey is the upstream absence `id`. The viewer is the only identity
// accepted: callers must pass the resolved session user, never one taken from a
// request body.
func (s *Store) SetAbsenceNote(school, username string, absenceKey int64, note string) (time.Time, error) {
	now := time.Now().Truncate(time.Second)
	_, err := s.db.Exec(`INSERT INTO absence_notes (school, username, absence_key, note, updated_at)
		VALUES (?,?,?,?,?)
		ON CONFLICT(school, username, absence_key) DO UPDATE SET
			note=excluded.note, updated_at=excluded.updated_at`,
		school, norm(username), absenceKey, note, now.Unix())
	return now, err
}

// ClearAbsenceNote removes a student's note. Clearing an absent note is not an
// error, so a repeated clear — or a client retrying after a dropped response —
// converges on the same state.
func (s *Store) ClearAbsenceNote(school, username string, absenceKey int64) error {
	_, err := s.db.Exec(`DELETE FROM absence_notes WHERE school=? AND username=? AND absence_key=?`,
		school, norm(username), absenceKey)
	return err
}

// AbsenceNote is one stored note and when it was last written.
type AbsenceNote struct {
	Key       int64
	Note      string
	UpdatedAt time.Time
}

// AbsenceNotes returns every note the student has written, keyed by absence id.
// An absence with no note is simply absent from the map, so enrichment does not
// have to invent an empty row per absence.
func (s *Store) AbsenceNotes(school, username string) (map[int64]AbsenceNote, error) {
	rows, err := s.db.Query(`SELECT absence_key, note, updated_at FROM absence_notes
		WHERE school=? AND username=?`, school, norm(username))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]AbsenceNote{}
	for rows.Next() {
		var key, at int64
		var note string
		if err := rows.Scan(&key, &note, &at); err != nil {
			return nil, err
		}
		out[key] = AbsenceNote{Key: key, Note: note, UpdatedAt: time.Unix(at, 0)}
	}
	return out, rows.Err()
}

// PruneAbsenceNotes deletes notes last updated before cutoff. It is opt-in
// housekeeping: a note is private to the student, but nothing in the proxy knows
// whether they still want a note for an absence from a previous term.
func (s *Store) PruneAbsenceNotes(cutoff time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM absence_notes WHERE updated_at < ?`, cutoff.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// StudentEvent is one hand-authored event on a student's own schedule.
type StudentEvent struct {
	ID          int64
	School      string
	Username    string
	Date        string // YYYY-MM-DD, the only date form stored
	StartTime   string // HH:MM
	EndTime     string // HH:MM
	Title       string
	Subject     string
	Room        string
	Teacher     string
	Description string
	CreatedBy   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Revision    int64
}

// NewStudentEvent is the writable subset of a StudentEvent. The caller supplies
// the student, and the store owns the identity, the timestamps and the revision.
type NewStudentEvent struct {
	Date        string
	StartTime   string
	EndTime     string
	Title       string
	Subject     string
	Room        string
	Teacher     string
	Description string
}

// CreateStudentEvent inserts an event for a student and returns it as stored,
// including the id and revision the caller did not know.
func (s *Store) CreateStudentEvent(school, username string, ev NewStudentEvent, createdBy string) (StudentEvent, error) {
	return s.createStudentEvent(s.db, school, username, ev, createdBy)
}

// ImportStudentEvent checks for an occupied slot and inserts within one write
// transaction, so concurrent imports cannot create the same event twice.
func (s *Store) ImportStudentEvent(school, username string, ev NewStudentEvent, actor string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Older entries may have an unpadded hour.
	var existing int
	err = tx.QueryRow(`SELECT 1 FROM student_events WHERE school=? AND username=? AND date=?
   AND start_time IN (?,?) AND end_time IN (?,?) LIMIT 1`, school, eventKey(username), ev.Date,
		ev.StartTime, strings.TrimPrefix(ev.StartTime, "0"), ev.EndTime, strings.TrimPrefix(ev.EndTime, "0")).Scan(&existing)
	if err == nil {
		return false, nil
	}
	if err != sql.ErrNoRows {
		return false, err
	}
	if _, err = s.createStudentEvent(tx, school, username, ev, actor); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) createStudentEvent(db outboxInserter, school, username string, ev NewStudentEvent, createdBy string) (StudentEvent, error) {
	now := time.Now().Truncate(time.Second)
	res, err := db.Exec(`INSERT INTO student_events
		(school, username, date, start_time, end_time, title, subject, room, teacher,
		 description, created_by, created_at, updated_at, revision)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,1)`,
		school, eventKey(username), ev.Date, ev.StartTime, ev.EndTime, ev.Title,
		ev.Subject, ev.Room, ev.Teacher, ev.Description, norm(createdBy),
		now.Unix(), now.Unix())
	if err != nil {
		return StudentEvent{}, err
	}
	if err := bumpStudentEventVersion(db, school, username); err != nil {
		return StudentEvent{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return StudentEvent{}, err
	}
	return StudentEvent{
		ID: id, School: school, Username: eventKey(username),
		Date: ev.Date, StartTime: ev.StartTime, EndTime: ev.EndTime, Title: ev.Title,
		Subject: ev.Subject, Room: ev.Room, Teacher: ev.Teacher, Description: ev.Description,
		CreatedBy: norm(createdBy), CreatedAt: now, UpdatedAt: now, Revision: 1,
	}, nil
}

// StudentEventPatch is a partial edit. A nil field is left alone, which is what
// makes "change only the room" possible without the caller reading the row first
// and racing another admin.
type StudentEventPatch struct {
	// Username moves the event to another student. A nil value leaves the owner
	// alone; the handler validates that the new owner is a student before it is
	// passed here.
	Username    *string
	Date        *string
	StartTime   *string
	EndTime     *string
	Title       *string
	Subject     *string
	Room        *string
	Teacher     *string
	Description *string
}

// UpdateStudentEvent applies a partial edit and bumps the revision, so a client
// holding the event can tell it changed even if both edits land in one second.
//
// It reports whether a row matched. A missing id is not an error: an admin
// deleting an event twice, or editing one another admin just deleted, converges
// on the same outcome as editing one that is there.
func (s *Store) UpdateStudentEvent(school string, id int64, patch StudentEventPatch) (StudentEvent, bool, error) {
	before, found, err := s.StudentEventByID(school, id)
	if err != nil || !found {
		return StudentEvent{}, found, err
	}
	// Applied by hand rather than built from a map so every column is named once
	// and a field absent from the patch cannot be overwritten with a zero value.
	username := before.Username
	date, start, end := before.Date, before.StartTime, before.EndTime
	title, subject, room := before.Title, before.Subject, before.Room
	teacher, description := before.Teacher, before.Description
	if patch.Username != nil {
		username = eventKey(*patch.Username)
	}
	if patch.Date != nil {
		date = *patch.Date
	}
	if patch.StartTime != nil {
		start = *patch.StartTime
	}
	if patch.EndTime != nil {
		end = *patch.EndTime
	}
	if patch.Title != nil {
		title = *patch.Title
	}
	if patch.Subject != nil {
		subject = *patch.Subject
	}
	if patch.Room != nil {
		room = *patch.Room
	}
	if patch.Teacher != nil {
		teacher = *patch.Teacher
	}
	if patch.Description != nil {
		description = *patch.Description
	}
	now := time.Now().Truncate(time.Second)
	_, err = s.db.Exec(`UPDATE student_events SET
			username=?, date=?, start_time=?, end_time=?, title=?, subject=?, room=?, teacher=?,
			description=?, updated_at=?, revision=revision+1
		WHERE school=? AND event_id=?`,
		username, date, start, end, title, subject, room, teacher, description, now.Unix(), school, id)
	if err != nil {
		return StudentEvent{}, false, err
	}
	// A move is a change for both students:
	// the old owner's client has to drop the event and the new owner's has to
	// pick it up, so both counters advance.
	if err := s.BumpStudentEventVersion(school, before.Username); err != nil {
		return StudentEvent{}, false, err
	}
	if username != before.Username {
		if err := s.BumpStudentEventVersion(school, username); err != nil {
			return StudentEvent{}, false, err
		}
	}
	before.Username = username
	before.Date, before.StartTime, before.EndTime = date, start, end
	before.Title, before.Subject, before.Room = title, subject, room
	before.Teacher, before.Description = teacher, description
	before.UpdatedAt = now
	before.Revision++
	return before, true, nil
}

// DeleteStudentEvent removes an event and reports whether a row was there.
// Deleting an absent event is not an error, so a retry after a lost response
// converges rather than failing.
func (s *Store) DeleteStudentEvent(school string, id int64) (bool, error) {
	// The username is read before the delete: afterwards the row that names the
	// student whose counter needs bumping is gone.
	var username string
	err := s.db.QueryRow(`SELECT username FROM student_events WHERE school=? AND event_id=?`, school, id).Scan(&username)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	res, err := s.db.Exec(`DELETE FROM student_events WHERE school=? AND event_id=?`, school, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return n > 0, err
	}
	if err := s.BumpStudentEventVersion(school, username); err != nil {
		return true, err
	}
	return true, nil
}

// BumpStudentEventVersion raises one student's event counter and returns the new
// value. Called on every admin edit so the student's connected clients can be told
// to refresh.
func (s *Store) BumpStudentEventVersion(school, username string) error {
	return bumpStudentEventVersion(s.db, school, username)
}

func bumpStudentEventVersion(db outboxInserter, school, username string) error {
	_, err := db.Exec(`INSERT INTO student_event_versions (school, username, version)
		VALUES (?,?,1)
		ON CONFLICT(school, username) DO UPDATE SET version=version+1`,
		school, eventKey(username))
	return err
}

// StudentEventVersion returns the student's current event counter. A student who
// has never had an event reports 0, which is the same value a client would have
// stored from an empty timeline, so no change looks like no change.
func (s *Store) StudentEventVersion(school, username string) (int64, error) {
	var v int64
	err := s.db.QueryRow(`SELECT version FROM student_event_versions WHERE school=? AND username=?`,
		school, eventKey(username)).Scan(&v)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return v, nil
}

// StudentEventByID returns one event scoped to a school. The school is part of
// the lookup rather than a returned field to check afterwards, so a caller cannot
// accidentally act on an id belonging to another school.
func (s *Store) StudentEventByID(school string, id int64) (StudentEvent, bool, error) {
	row := s.db.QueryRow(`SELECT `+studentEventCols+` FROM student_events WHERE school=? AND event_id=?`, school, id)
	ev, err := scanStudentEvent(row)
	if err == sql.ErrNoRows {
		return StudentEvent{}, false, nil
	}
	return ev, err == nil, err
}

const studentEventCols = `event_id, school, username, date, start_time, end_time, title,
	subject, room, teacher, description, created_by, created_at, updated_at, revision`

// scanner is satisfied by both *sql.Row and *sql.Rows.
type scanner interface{ Scan(dest ...any) error }

func scanStudentEvent(row scanner) (StudentEvent, error) {
	var ev StudentEvent
	var created, updated int64
	if err := row.Scan(&ev.ID, &ev.School, &ev.Username, &ev.Date, &ev.StartTime, &ev.EndTime,
		&ev.Title, &ev.Subject, &ev.Room, &ev.Teacher, &ev.Description, &ev.CreatedBy,
		&created, &updated, &ev.Revision); err != nil {
		return StudentEvent{}, err
	}
	ev.CreatedAt = time.Unix(created, 0)
	ev.UpdatedAt = time.Unix(updated, 0)
	return ev, nil
}

// StudentEventDuplicate returns an existing event for the same student at the
// same time, if one exists.
//
// The key is school + username + date + start + end, and deliberately ignores
// the title: a student cannot be in two places in one slot, so a second row for
// the same slot is the same appointment entered twice, whatever the admin typed
// the second time. The lowest event id wins so the report is stable across
// calls.
func (s *Store) StudentEventDuplicate(school, username, date, start, end string) (StudentEvent, bool, error) {
	row := s.db.QueryRow(`SELECT `+studentEventCols+` FROM student_events
		WHERE school=? AND username=? AND date=? AND start_time=? AND end_time=?
		ORDER BY event_id LIMIT 1`, school, eventKey(username), date, start, end)
	ev, err := scanStudentEvent(row)
	if err == sql.ErrNoRows {
		return StudentEvent{}, false, nil
	}
	return ev, err == nil, err
}

// StudentEventsForRange returns a student's events whose date lies in [from, to],
// both ends included.
//
// The bounds are inclusive because that is what every caller means: upstream's
// getTimetable2017 treats endDate as a day to include, the week view asks for a
// week, and the ICS feed asks for a horizon. A half-open upper bound silently
// dropped whatever happened on the last day of the window, which is exactly the
// day a calendar subscription is most likely to be looking at. A caller walking
// consecutive days therefore passes to = the day before the next one.
func (s *Store) StudentEventsForRange(school, username, from, to string) ([]StudentEvent, error) {
	rows, err := s.db.Query(`SELECT `+studentEventCols+` FROM student_events
		WHERE school=? AND username=? AND date>=? AND date<=?
		ORDER BY date, start_time, event_id`, school, eventKey(username), from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStudentEvents(rows)
}

// AllStudentEventsForRange returns every student's events whose date lies in
// [from, to], across the whole school. It backs the synthetic Technik aggregate
// class, which is served only to holders of the techniker permission; the
// per-viewer read StudentEventsForRange remains the path for a single student.
func (s *Store) AllStudentEventsForRange(school, from, to string) ([]StudentEvent, error) {
	rows, err := s.db.Query(`SELECT `+studentEventCols+` FROM student_events
		WHERE school=? AND date>=? AND date<=?
		ORDER BY date, start_time, event_id`, school, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStudentEvents(rows)
}

// AllStudentEvents returns every stored event for a school, across all dates.
// It backs the opt-in full-history mode of the synthetic Technik aggregate; the
// range read remains the default so a normal request stays bounded.
func (s *Store) AllStudentEvents(school string) ([]StudentEvent, error) {
	rows, err := s.db.Query(`SELECT `+studentEventCols+` FROM student_events
		WHERE school=? ORDER BY date, start_time, event_id`, school)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStudentEvents(rows)
}

// EventRoomTexts returns the distinct non-empty room strings carried by a
// school's events. They feed the admin room-map editor, which needs the room text
// as it actually appears on an imported appointment ("Aula", "Sporthalle") so it
// can be pinned to the Untis room id the real lessons use. A single field may hold
// several names ("Aula, Turnhalle"); the caller splits them.
func (s *Store) EventRoomTexts(school string) ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT room FROM student_events
		WHERE school=? AND room<>'' ORDER BY room`, school)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var room string
		if err := rows.Scan(&room); err != nil {
			return nil, err
		}
		out = append(out, room)
	}
	return out, rows.Err()
}

// StudentEvents returns every event for a student, for the admin listing. Unlike
// the range read this is not bounded, so it is only for administration.
func (s *Store) StudentEvents(school, username string) ([]StudentEvent, error) {
	rows, err := s.db.Query(`SELECT `+studentEventCols+` FROM student_events
		WHERE school=? AND username=? ORDER BY date, start_time, event_id`, school, eventKey(username))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStudentEvents(rows)
}

func scanStudentEvents(rows *sql.Rows) ([]StudentEvent, error) {
	out := []StudentEvent{}
	for rows.Next() {
		ev, err := scanStudentEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// StudentEventRange is the widest window StudentEventsForRange will serve in one
// call. An admin-authored event is a scheduled appointment, so it lives on a
// specific date rather than a term, but the ICS feed still asks for a rolling
// lookahead of months.
const StudentEventRange = 400

// ClassPeriodsOnDate returns the periods a class has on one date, for matching an
// absence to the lesson it displaced.
//
// Only the current snapshot is searched, and periods that fall out of the polling
// window are deleted, so a date further back than the horizon returns nothing.
// Callers must therefore treat an empty result as "unknown", never as "no lesson".
func (s *Store) ClassPeriodsOnDate(school string, classID int64, date string) ([]PeriodRow, error) {
	rows, err := s.db.Query(`SELECT period_id, kind, start, end, subject, room, teacher, description, mod_ver
		FROM timetable_changes WHERE school=? AND class_id=? AND substr(start,1,10)=?
		ORDER BY start`, school, classID, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PeriodRow
	for rows.Next() {
		var r PeriodRow
		if err := rows.Scan(&r.PeriodID, &r.Kind, &r.Start, &r.End, &r.Subject, &r.Room, &r.Teacher, &r.Description, &r.ModVer); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClassPeriodsBetween returns a class's periods for every date in
// [from,to] inclusive. It is the batched form of ClassPeriodsOnDate: absence
// enrichment resolves a whole response's absences with one query per class
// instead of one query per (class, date).
func (s *Store) ClassPeriodsBetween(school string, classID int64, from, to string) ([]PeriodRow, error) {
	t, err := time.Parse("2006-01-02", to)
	if err != nil {
		return nil, err
	}
	endExclusive := t.AddDate(0, 0, 1).Format("2006-01-02")
	// The comparison is lexicographic on the date prefix. Both timestamp shapes
	// the upstream uses ("YYYY-MM-DDTHH:MM" and "YYYY-MM-DD HH:MM") sort inside
	// [from, endExclusive), and this predicate can use timetable_changes_range.
	rows, err := s.db.Query(`SELECT period_id, kind, start, end, subject, room, teacher, description, mod_ver
		FROM timetable_changes WHERE school=? AND class_id=? AND start>=? AND start<?
		ORDER BY start`, school, classID, from, endExclusive)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PeriodRow
	for rows.Next() {
		var r PeriodRow
		if err := rows.Scan(&r.PeriodID, &r.Kind, &r.Start, &r.End, &r.Subject, &r.Room, &r.Teacher, &r.Description, &r.ModVer); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PendingChanges returns the periods modified after the given version, plus the
// current class version.
func (s *Store) PendingChanges(school string, classID int64, since int64) ([]PeriodRow, int64, error) {
	// since=0 means "the full snapshot", not "rows newer than version zero":
	// baseline rows discovered at the edge of the poll window keep the previous
	// version, which can legitimately be 0 for a class whose first observation
	// was empty. The initial stream/change payload must still contain them.
	// SQL statements each read a consistent snapshot. Read version and rows in
	// one statement so a concurrent poll cannot advance a client's cursor past
	// a change it never received. The outer join still returns an empty class's
	// version if nothing matched the cursor.
	rows, err := s.db.Query(`SELECT state.version, c.period_id, COALESCE(c.kind,''),
		COALESCE(c.start,''), COALESCE(c.end,''), COALESCE(c.subject,''),
		COALESCE(c.room,''), COALESCE(c.teacher,''), COALESCE(c.description,''), COALESCE(c.mod_ver,0)
		FROM (SELECT COALESCE((SELECT version FROM timetable_versions WHERE school=? AND class_id=?),0) AS version) state
		LEFT JOIN timetable_changes c ON c.school=? AND c.class_id=? AND (?=0 OR c.mod_ver>?)
		ORDER BY c.period_id`, school, classID, school, classID, since, since)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []PeriodRow
	var current int64
	for rows.Next() {
		var r PeriodRow
		var periodID sql.NullInt64
		if err := rows.Scan(&current, &periodID, &r.Kind, &r.Start, &r.End, &r.Subject, &r.Room, &r.Teacher, &r.Description, &r.ModVer); err != nil {
			return nil, 0, err
		}
		if periodID.Valid {
			r.PeriodID = periodID.Int64
			out = append(out, r)
		}
	}
	return out, current, rows.Err()
}
