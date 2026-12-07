package store

import (
	"path/filepath"
	"strconv"
	"testing"
)

func TestPendingChangesReadsOneSnapshot(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	update := func(version int64) error {
		_, err := st.ReplaceClassSnapshot("school", 1, []PeriodRow{{PeriodID: 1, Room: strconv.FormatInt(version, 10)}}, version, "")
		return err
	}
	if err := update(1); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		for version := int64(2); version <= 75; version++ {
			if err := update(version); err != nil {
				finished <- err
				return
			}
		}
		finished <- nil
	}()
	for i := 0; i < 150; i++ {
		rows, current, err := st.PendingChanges("school", 1, 0)
		if err != nil || len(rows) != 1 || rows[0].ModVer != current {
			t.Errorf("inconsistent timetable snapshot at version %d: %+v (%v)", current, rows, err)
			break
		}
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	rows, current, err := st.PendingChanges("school", 1, 75)
	if err != nil || len(rows) != 0 || current != 75 {
		t.Fatalf("current cursor returned version %d and rows %+v (%v)", current, rows, err)
	}
}

func TestReplaceClassSnapshotDiff(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if got := st.ClassVersion("s", 1); got != 0 {
		t.Fatalf("initial version = %d, want 0", got)
	}

	// initial snapshot: 2 periods
	v1 := []PeriodRow{
		{PeriodID: 100, Start: "a1", End: "b1", Subject: "S1"},
		{PeriodID: 200, Start: "a2", End: "b2", Subject: "S2"},
	}
	changed, err := st.ReplaceClassSnapshot("s", 1, v1, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if changed != 2 {
		t.Fatalf("first write changed=%d, want 2", changed)
	}
	if got := st.ClassVersion("s", 1); got != 1 {
		t.Fatalf("version after first write = %d, want 1", got)
	}

	// unchanged snapshot: no change
	changed, err = st.ReplaceClassSnapshot("s", 1, v1, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if changed != 0 {
		t.Fatalf("unchanged write changed=%d, want 0", changed)
	}
	if got := st.ClassVersion("s", 1); got != 1 {
		t.Fatalf("version after unchanged write = %d, want 1", got)
	}

	// one CHANGED, one REMOVED, one ADDED
	second := []PeriodRow{
		{PeriodID: 100, Start: "a1", End: "b1", Subject: "S1-NEW"}, // changed
		{PeriodID: 300, Start: "a3", End: "b3", Subject: "S3"},     // added
	}
	changed, err = st.ReplaceClassSnapshot("s", 1, second, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if changed != 3 {
		t.Fatalf("diff write changed=%d, want 3 (1 changed + 1 added + 1 removed)", changed)
	}
	if got := st.ClassVersion("s", 1); got != 2 {
		t.Fatalf("version after diff write = %d, want 2", got)
	}

	pending, cur, err := st.PendingChanges("s", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if cur != 2 {
		t.Fatalf("pending current = %d, want 2", cur)
	}
	kinds := map[int64]string{}
	for _, r := range pending {
		kinds[r.PeriodID] = r.Kind
	}
	if kinds[100] != "CHANGED" {
		t.Fatalf("period 100 kind = %q, want CHANGED", kinds[100])
	}
	if kinds[300] != "ADDED" {
		t.Fatalf("period 300 kind = %q, want ADDED", kinds[300])
	}
	if _, ok := kinds[200]; !ok {
		t.Fatalf("period 200 (removed) missing from pending: %+v", kinds)
	}
	// after consuming up to 2, nothing pending
	pending2, cur2, err := st.PendingChanges("s", 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if cur2 != 2 {
		t.Fatalf("current after consume = %d, want 2", cur2)
	}
	if len(pending2) != 0 {
		t.Fatalf("pending after consume = %d, want 0", len(pending2))
	}
}

func TestDropRemovedBefore(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// snapshot with one past period (started yesterday) and one today
	v1 := []PeriodRow{
		{PeriodID: 1, Start: "2026-08-28T10:00Z", End: "2026-08-28T10:45Z", Subject: "A"},
		{PeriodID: 2, Start: "2026-08-29T10:00Z", End: "2026-08-29T10:45Z", Subject: "B"},
	}
	if _, err := st.ReplaceClassSnapshot("s", 2, v1, 1, ""); err != nil {
		t.Fatal(err)
	}
	// next poll: no periods (both left the window); drop before today (2026-08-29).
	// Period 1 (2026-08-28) should silently disappear; period 2 (2026-08-29) removed+reported.
	changed, err := st.ReplaceClassSnapshot("s", 2, nil, 2, "2026-08-29")
	if err != nil {
		t.Fatal(err)
	}
	if changed != 1 {
		t.Fatalf("changed = %d, want 1 (only the today period reported as removed)", changed)
	}
	pending, _, _ := st.PendingChanges("s", 2, 1)
	if len(pending) != 1 || pending[0].PeriodID != 2 || pending[0].Kind != "REMOVED" {
		t.Fatalf("pending = %+v, want only period 2 REMOVED", pending)
	}
}

// TestRemovedIsReportedOnce covers a cancellation that has not happened yet.
// The removal loop must not re-report it on every later poll, or a single
// cancelled lesson sends one notification per poll until its start date passes.
func TestRemovedIsReportedOnce(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// today is 2026-08-29. A lesson four days out is the furthest a period can
	// be in the fetch window, so it is the longest this can repeat for.
	const today = "2026-08-29"
	future := []PeriodRow{
		{PeriodID: 7, Start: "2026-09-02T08:00Z", End: "2026-09-02T08:45Z", Subject: "Mathe", Room: "R204"},
	}
	if _, err := st.ReplaceClassSnapshot("s", 2, future, 1, ""); err != nil {
		t.Fatal(err)
	}

	// The cancellation. This is the one and only time it may be reported.
	changed, err := st.ReplaceClassSnapshot("s", 2, nil, 2, today)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 1 {
		t.Fatalf("cancellation: changed = %d, want 1", changed)
	}
	pending, ver, err := st.PendingChanges("s", 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].PeriodID != 7 || pending[0].Kind != "REMOVED" {
		t.Fatalf("cancellation: pending = %+v, want period 7 REMOVED", pending)
	}
	if ver != 2 {
		t.Fatalf("version = %d, want 2", ver)
	}

	// Every later poll sees the same thing: still absent upstream. Nothing changed.
	for i := int64(3); i <= 8; i++ {
		changed, err := st.ReplaceClassSnapshot("s", 2, nil, i, today)
		if err != nil {
			t.Fatal(err)
		}
		if changed != 0 {
			pending, _, _ := st.PendingChanges("s", 2, i-1)
			t.Fatalf("poll %d: changed = %d and %d rows pending, want 0/0 — the same cancellation is being re-reported",
				i, changed, len(pending))
		}
		if ver := st.ClassVersion("s", 2); ver != 2 {
			t.Fatalf("poll %d: version = %d, want 2 (must not advance)", i, ver)
		}
	}

	// The record itself must survive, so clients asking for the full history
	// still learn the lesson was cancelled. It is hidden from PendingChanges
	// only because its mod version is no longer current.
	all, _, err := st.PendingChanges("s", 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].Kind != "REMOVED" {
		t.Fatalf("full history = %+v, want the REMOVED row to still be readable", all)
	}
	if all[0].ModVer != 2 {
		t.Errorf("REMOVED row mod version = %d, want 2 (the version it was first reported at)", all[0].ModVer)
	}
}

// TestReinstatedLessonIsAnnounced covers a lesson that is cancelled and then
// restored upstream with byte-identical data. kind is not part of the field
// comparison, so this must not collapse into UNCHANGED — otherwise the lesson
// reappears on the timetable and no subscriber is ever told.
func TestReinstatedLessonIsAnnounced(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const today = "2026-08-29"
	lesson := []PeriodRow{
		{PeriodID: 7, Start: "2026-09-02T08:00Z", End: "2026-09-02T08:45Z",
			Subject: "Mathe", Room: "R204", Teacher: "Müller"},
	}
	if _, err := st.ReplaceClassSnapshot("s", 2, lesson, 1, ""); err != nil {
		t.Fatal(err)
	}
	// cancelled
	if changed, err := st.ReplaceClassSnapshot("s", 2, nil, 2, today); err != nil {
		t.Fatal(err)
	} else if changed != 1 {
		t.Fatalf("cancellation: changed = %d, want 1", changed)
	}
	// still cancelled: quiet
	if changed, err := st.ReplaceClassSnapshot("s", 2, nil, 3, today); err != nil {
		t.Fatal(err)
	} else if changed != 0 {
		t.Fatalf("steady poll after cancellation: changed = %d, want 0", changed)
	}

	// restored, with data identical to before the cancellation
	changed, err := st.ReplaceClassSnapshot("s", 2, lesson, 4, today)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 1 {
		t.Fatalf("reinstatement: changed = %d, want 1 — the lesson came back and must be announced", changed)
	}
	pending, ver, err := st.PendingChanges("s", 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("reinstatement: pending = %+v, want exactly 1 row", pending)
	}
	if pending[0].Kind != "ADDED" {
		t.Errorf("reinstatement kind = %q, want ADDED (CHANGED carries no marker in the digest, so a reinstatement would be silent about what happened)", pending[0].Kind)
	}
	if pending[0].ModVer != 4 {
		t.Errorf("reinstatement mod version = %d, want 4", pending[0].ModVer)
	}
	if ver != 4 {
		t.Errorf("version = %d, want 4", ver)
	}
	// the payload must be the real lesson, not a stub
	if pending[0].Subject != "Mathe" || pending[0].Room != "R204" || pending[0].Start != lesson[0].Start {
		t.Errorf("reinstatement row = %+v, want the restored lesson data", pending[0])
	}
}

// TestRemovedAgedOutIsStillDropped guards the interaction with the window: a
// removal whose start date has passed should still disappear rather than linger.
func TestRemovedAgedOutIsStillDropped(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.ReplaceClassSnapshot("s", 2, []PeriodRow{
		{PeriodID: 7, Start: "2026-08-28T08:00Z", End: "2026-08-28T08:45Z", Subject: "Mathe"},
	}, 1, ""); err != nil {
		t.Fatal(err)
	}
	// cancelled, and it started yesterday
	if changed, err := st.ReplaceClassSnapshot("s", 2, nil, 2, "2026-08-29"); err != nil {
		t.Fatal(err)
	} else if changed != 0 {
		t.Fatalf("yesterday's removal should not be reported, changed = %d", changed)
	}
	if all, _, _ := st.PendingChanges("s", 2, 0); len(all) != 0 {
		t.Fatalf("full history = %+v, want empty", all)
	}
}

func TestClassTokenCreatedByRoundTrip(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	tok := &ClassToken{
		Token: "abc123", School: "testschool", ClassID: 5000,
		ElementType: "TEACHER", ElementID: 112, Timezone: "Europe/Berlin",
		Days: 30, CreatedAt: 12345, CreatedBy: "jdoe",
	}
	if err := st.CreateClassToken(tok); err != nil {
		t.Fatalf("create token: %v", err)
	}
	tokens, err := st.ListClassTokens()
	if err != nil {
		t.Fatalf("list tokens: %v", err)
	}
	found := false
	for _, x := range tokens {
		if x.Token != "abc123" {
			continue
		}
		found = true
		if x.CreatedBy != "jdoe" || x.ElementType != "TEACHER" {
			t.Errorf("createdBy=%q elementType=%q, want jdoe/TEACHER", x.CreatedBy, x.ElementType)
		}
	}
	if !found {
		t.Fatal("token not found after round-trip")
	}
}

func TestNtfyBaseOverrideRoundTrip(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	id, err := st.AddNtfyTopic(&NtfyTopic{
		School: "testschool", ClassID: 5000, Topic: "myschool",
		BaseURL: "https://ntfy.example.org", Enabled: true, CreatedBy: "bschneider",
	})
	if err != nil {
		t.Fatalf("add topic: %v", err)
	}
	topics, err := st.ListNtfyTopics("")
	if err != nil {
		t.Fatalf("list topics: %v", err)
	}
	if len(topics) != 1 || topics[0].ID != id {
		t.Fatalf("unexpected topics: %+v", topics)
	}
	if topics[0].BaseURL != "https://ntfy.example.org" {
		t.Errorf("baseUrl = %q, want https://ntfy.example.org", topics[0].BaseURL)
	}
	if topics[0].CreatedBy != "bschneider" {
		t.Errorf("createdBy = %q, want bschneider", topics[0].CreatedBy)
	}
}

func TestElementTargetRoundTripAndBackfill(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// legacy class-targeted rows are backfilled to CLASS/class_id on open
	if _, err := st.db.Exec(`INSERT INTO ntfy_topics (school, class_id, topic, enabled, created_by, created_at) VALUES ('s',5000,'legacy',1,'x',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO webhooks (school, class_id, url, enabled, created_by, created_at) VALUES ('s',5000,'https://l',1,'x',1)`); err != nil {
		t.Fatal(err)
	}
	topics, err := st.ListNtfyTopics("")
	if err != nil {
		t.Fatal(err)
	}
	if et, eid := topics[0].Target(); et != "CLASS" || eid != 5000 {
		t.Errorf("legacy topic Target() = %q/%d, want CLASS/5000", et, eid)
	}
	hooks, err := st.ListWebhooks("")
	if err != nil {
		t.Fatal(err)
	}
	if et, eid := hooks[0].Target(); et != "CLASS" || eid != 5000 {
		t.Errorf("legacy hook Target() = %q/%d, want CLASS/5000", et, eid)
	}

	// modern element targets round-trip
	if _, err := st.AddNtfyTopic(&NtfyTopic{School: "s", ElementType: "ROOM", ElementID: 169, Topic: "rooms", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddWebhook(&Webhook{School: "s", ElementType: "STUDENT", ElementID: 5005, URL: "https://st", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	topics, _ = st.ListNtfyTopics("")
	hooks, _ = st.ListWebhooks("")
	foundRoom, foundStudent := false, false
	for _, t := range topics {
		if et, eid := t.Target(); et == "ROOM" && eid == 169 {
			foundRoom = true
		}
	}
	for _, h := range hooks {
		if et, eid := h.Target(); et == "STUDENT" && eid == 5005 {
			foundStudent = true
		}
	}
	if !foundRoom || !foundStudent {
		t.Errorf("element targets not round-tripped: topics=%+v hooks=%+v", topics, hooks)
	}

	// ClassForPerson resolves a student's class for matching
	if err := st.UpsertUser(&User{Username: "dee", PersonID: 5005, PersonType: 5, ClassID: 5000}); err != nil {
		t.Fatal(err)
	}
	if cid, err := st.ClassForPerson("s", 5005); err != nil || cid != 5000 {
		t.Errorf("ClassForPerson = %d/%v, want 5000/nil", cid, err)
	}
	if _, err := st.ClassForPerson("s", 999); err == nil {
		t.Error("ClassForPerson for unknown person should error")
	}
}

func TestAddSubscriptionsIsIdempotent(t *testing.T) {
	st := openTestStore(t)

	first, err := st.AddWebhook(&Webhook{School: "testschool", ElementType: "TEACHER", ElementID: 5009,
		URL: "https://hooks.example/abc", Secret: "s3cret", Enabled: true, CreatedBy: "bob"})
	if err != nil {
		t.Fatalf("add webhook: %v", err)
	}
	second, err := st.AddWebhook(&Webhook{School: "testschool", ElementType: "TEACHER", ElementID: 5009,
		URL: "https://hooks.example/abc", Secret: "s3cret", Enabled: true, CreatedBy: "bob"})
	if err != nil {
		t.Fatalf("re-add webhook: %v", err)
	}
	if first != second {
		t.Errorf("webhook ids differ: %d vs %d, want the existing row", first, second)
	}
	// Rotating the secret must update the existing destination, not add a second
	// hook that double-delivers to the same receiver.
	third, err := st.AddWebhook(&Webhook{School: "testschool", ElementType: "TEACHER", ElementID: 5009,
		URL: "https://hooks.example/abc", Secret: "rotated", Enabled: true, CreatedBy: "bob"})
	if err != nil {
		t.Fatalf("rotate webhook secret: %v", err)
	}
	if third != first {
		t.Errorf("rotated secret created id %d, want the existing %d", third, first)
	}
	hooks, err := st.ListWebhooks("testschool")
	if err != nil {
		t.Fatalf("list webhooks: %v", err)
	}
	if len(hooks) != 1 {
		t.Fatalf("webhooks = %d, want 1", len(hooks))
	}
	if hooks[0].Secret != "rotated" {
		t.Errorf("secret = %q, want the rotated value", hooks[0].Secret)
	}

	one, err := st.AddNtfyTopic(&NtfyTopic{School: "testschool", ElementType: "ROOM", ElementID: 169,
		Topic: "room-169", BaseURL: "https://ntfy.example", Enabled: true, CreatedBy: "bob"})
	if err != nil {
		t.Fatalf("add topic: %v", err)
	}
	two, err := st.AddNtfyTopic(&NtfyTopic{School: "testschool", ElementType: "ROOM", ElementID: 169,
		Topic: "room-169", BaseURL: "https://ntfy.example", Enabled: true, CreatedBy: "bob"})
	if err != nil {
		t.Fatalf("re-add topic: %v", err)
	}
	if one != two {
		t.Errorf("topic ids differ: %d vs %d, want the existing row", one, two)
	}
	if topics, _ := st.ListNtfyTopics("testschool"); len(topics) != 1 {
		t.Errorf("topics = %d, want 1", len(topics))
	}
}

// TestOpenCollapsesDuplicateSubscriptions pins the migration: an older database
// can already contain several rows for the same destination, even with
// different secrets, so the identity index cannot simply be created. The newest
// row survives (a rotated secret wins), the duplicates and their queued
// deliveries are dropped, and reopening is idempotent.
func TestOpenCollapsesDuplicateSubscriptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := st.db.Exec(`DROP INDEX webhooks_identity`); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	for i, secret := range []string{"old", "rotated"} {
		if _, err := st.db.Exec(`INSERT INTO webhooks (school, element_type, element_id, class_id, url, secret, enabled, created_by, created_at)
			VALUES ('testschool','TEACHER',5009,0,'https://hooks.example/abc',?,1,'bob',?)`, secret, i+1); err != nil {
			t.Fatalf("seed duplicate: %v", err)
		}
	}
	// The queued delivery belongs to the duplicate that is about to disappear.
	if _, err := st.db.Exec(`INSERT INTO notification_outbox (school, class_id, version, dest, dest_id, payload, state)
		VALUES ('testschool',5000,1,'webhook',1,'{}','pending')`); err != nil {
		t.Fatalf("seed outbox: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st.Close()
	hooks, err := st.ListWebhooks("testschool")
	if err != nil {
		t.Fatalf("list after migration: %v", err)
	}
	if len(hooks) != 1 {
		t.Errorf("webhooks after migration = %d, want 1", len(hooks))
	} else if hooks[0].Secret != "rotated" {
		t.Errorf("surviving secret = %q, want the newest value", hooks[0].Secret)
	}
	var outbox int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM notification_outbox`).Scan(&outbox); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if outbox != 0 {
		t.Errorf("outbox rows for dropped duplicates = %d, want 0", outbox)
	}
	// Re-adding the surviving identity still returns one row.
	if _, err := st.AddWebhook(&Webhook{School: "testschool", ElementType: "TEACHER", ElementID: 5009,
		URL: "https://hooks.example/abc", Secret: "s3cret", Enabled: true, CreatedBy: "bob"}); err != nil {
		t.Fatalf("add after migration: %v", err)
	}
	if hooks, _ := st.ListWebhooks("testschool"); len(hooks) != 1 {
		t.Errorf("webhooks after re-add = %d, want 1", len(hooks))
	}
}

func TestSnapshotTeacherColumn(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.ReplaceClassSnapshot("s", 1, []PeriodRow{
		{PeriodID: 7, Subject: "M", Room: "Aula", Teacher: "Müller", Start: "2026-09-07 08:00"},
	}, 1, "2026-09-07"); err != nil {
		t.Fatal(err)
	}
	rows, err := st.LoadClassSnapshot("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Teacher != "Müller" || rows[0].Room != "Aula" {
		t.Errorf("snapshot row = %+v, want teacher Müller/room Aula", rows)
	}
	pending, _, err := st.PendingChanges("s", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Teacher != "Müller" {
		t.Errorf("pending row = %+v, want teacher Müller", pending)
	}
}
