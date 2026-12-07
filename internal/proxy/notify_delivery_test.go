package proxy

// Outbound delivery (webhook + ntfy) and the change-detection poll loop.
// The receivers here are httptest servers, so the whole fan-out path —
// element matching, headers, HMAC signature, ntfy payload — is asserted
// end-to-end without touching the network.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"untis-proxy/internal/store"
)

type received struct {
	Path   string
	Header http.Header
	Body   []byte
}

func receiver(t *testing.T, ch chan received) *httptest.Server {
	allowTestNotificationTargets(t)
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 0, 512)
		buf := make([]byte, 512)
		for {
			n, err := r.Body.Read(buf)
			body = append(body, buf[:n]...)
			if err != nil {
				break
			}
		}
		select {
		case ch <- received{Path: r.URL.Path, Header: r.Header.Clone(), Body: body}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func awaitRecv(t *testing.T, ch chan received) received {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(3 * time.Second):
		t.Fatal("no delivery within 3s")
		return received{}
	}
}

func expectNoRecv(t *testing.T, ch chan received, what string) {
	t.Helper()
	select {
	case r := <-ch:
		t.Errorf("%s received a delivery it should not match: path=%s body=%s", what, r.Path, r.Body)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestPostWebhookSetsHeadersAndSignature(t *testing.T) {
	ch := make(chan received, 4)
	srv := receiver(t, ch)
	p, _ := newTestProxy(t)

	body := []byte(`{"event":"change","school":"testschool","classId":5000,"version":4}`)
	if err := p.postWebhookOnce(&store.Webhook{URL: srv.URL, Secret: "s3cret"}, body, "1 change(s): 1 added"); err != nil {
		t.Fatalf("postWebhookOnce: %v", err)
	}

	r := awaitRecv(t, ch)
	if r.Path != "/" {
		t.Errorf("path = %q, want /", r.Path)
	}
	if got := r.Header.Get("X-Untis-Event"); got != "timetable-change" {
		t.Errorf("X-Untis-Event = %q, want timetable-change", got)
	}
	if got := r.Header.Get("X-Untis-Summary"); got != "1 change(s): 1 added" {
		t.Errorf("X-Untis-Summary = %q", got)
	}
	if got := r.Header.Get("X-Untis-Signature"); got == "" {
		t.Error("X-Untis-Signature missing for a secret-bearing webhook")
	} else {
		mac := hmac.New(sha256.New, []byte("s3cret"))
		mac.Write(body)
		if want := "sha256=" + hex.EncodeToString(mac.Sum(nil)); got != want {
			t.Errorf("signature = %q, want %q", got, want)
		}
	}
	if string(r.Body) != string(body) {
		t.Errorf("body = %s, want the change payload %s", r.Body, body)
	}
}

func TestPostWebhookWithoutSecretOmitstSignature(t *testing.T) {
	ch := make(chan received, 4)
	srv := receiver(t, ch)
	p, _ := newTestProxy(t)
	if err := p.postWebhookOnce(&store.Webhook{URL: srv.URL}, []byte(`{"event":"change"}`), "1 change(s)"); err != nil {
		t.Fatalf("postWebhookOnce: %v", err)
	}
	if got := awaitRecv(t, ch).Header.Get("X-Untis-Signature"); got != "" {
		t.Errorf("X-Untis-Signature = %q, want empty without a shared secret", got)
	}
}

func TestPublishNtfyPayload(t *testing.T) {
	ch := make(chan received, 4)
	srv := receiver(t, ch)
	p, _ := newTestProxy(t)

	if err := p.publishNtfyOnce(&store.NtfyTopic{Topic: "klass5000", BaseURL: srv.URL + "/"}, "testschool", 5000,
		changeDigest{Title: "class 5000 · 2 changes", Summary: "2 changes", Lines: []string{"new: Tue 29.09. 08:00–08:45 · Mathe · R204"}}); err != nil {
		t.Fatalf("publishNtfyOnce: %v", err)
	}

	r := awaitRecv(t, ch)
	// The JSON envelope goes to the server ROOT; the topic travels in the body.
	// Posting it to /<topic> is accepted with 200 but stored as plain text, so
	// the notification would show the raw JSON instead of the digest.
	if r.Path != "/" {
		t.Errorf("path = %q, want the server root \"/\" with the topic in the body", r.Path)
	}
	var payload struct {
		Topic   string `json:"topic"`
		Title   string `json:"title"`
		Message string `json:"message"`
		Click   string `json:"click"`
		Tags    []string
	}
	if err := json.Unmarshal(r.Body, &payload); err != nil {
		t.Fatalf("bad ntfy json: %v (body=%s)", err, r.Body)
	}
	if payload.Topic != "klass5000" {
		t.Errorf("topic = %q", payload.Topic)
	}
	if payload.Title != "Timetable change — class 5000 · 2 changes" {
		t.Errorf("title = %q, want the digest title", payload.Title)
	}
	if payload.Message != "new: Tue 29.09. 08:00–08:45 · Mathe · R204" {
		t.Errorf("message = %q, want the digest body", payload.Message)
	}
	if payload.Click == "" {
		t.Error("click (deep link back into the app) missing")
	}
}

func TestPublishNtfyTitleNamesTheElement(t *testing.T) {
	ch := make(chan received, 4)
	srv := receiver(t, ch)
	p, st := newTestProxy(t)
	if err := st.SaveMasterNames("testschool", "TEACHER", map[int64]string{5009: "A. Hartley"}); err != nil {
		t.Fatalf("seed teacher name: %v", err)
	}
	if err := p.publishNtfyOnce(&store.NtfyTopic{Topic: "teacher1", BaseURL: srv.URL, ElementType: "TEACHER", ElementID: 5009},
		"testschool", 5000, changeDigest{Title: "class 5000 · 1 change", Summary: "1 change", Lines: []string{"new: Mathe"}}); err != nil {
		t.Fatalf("publishNtfyOnce: %v", err)
	}

	var payload struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(awaitRecv(t, ch).Body, &payload); err != nil {
		t.Fatalf("bad ntfy json: %v", err)
	}
	if payload.Title != "Timetable change — teacher A. Hartley" {
		t.Errorf("title = %q, want the teacher-named title", payload.Title)
	}
}

func TestTestWebhookAndTestNtfyReportReceiverStatus(t *testing.T) {
	ch := make(chan received, 4)
	srv := receiver(t, ch)
	p, _ := newTestProxy(t)

	code, err := p.testWebhook(&store.Webhook{URL: srv.URL, Secret: "x"})
	if err != nil || code != 200 {
		t.Fatalf("testWebhook = (%d, %v), want (200, nil)", code, err)
	}
	hook := awaitRecv(t, ch)
	if got := hook.Header.Get("X-Untis-Event"); got != "test" {
		t.Errorf("test delivery event header = %q, want test", got)
	}
	// The button must prove what a real notification looks like, so the body
	// carries the sample digest rather than a placeholder string.
	want := sampleTestDigest()
	var payload struct {
		Summary string       `json:"summary"`
		Digest  changeDigest `json:"digest"`
	}
	if err := json.Unmarshal(hook.Body, &payload); err != nil {
		t.Fatalf("bad test webhook json: %v (%s)", err, hook.Body)
	}
	if payload.Summary != want.Summary {
		t.Errorf("test webhook summary = %q, want %q", payload.Summary, want.Summary)
	}
	if len(payload.Digest.Lines) != len(want.Lines) || payload.Digest.Lines[0] != want.Lines[0] {
		t.Errorf("test webhook digest = %+v, want the sample digest %+v", payload.Digest, want)
	}

	code, err = p.testNtfy(&store.NtfyTopic{Topic: "probe", BaseURL: srv.URL})
	if err != nil || code != 200 {
		t.Fatalf("testNtfy = (%d, %v), want (200, nil)", code, err)
	}
	ntfy := awaitRecv(t, ch)
	if got := ntfy.Path; got != "/" {
		t.Errorf("test ntfy path = %q, want the server root \"/\" with the topic in the body", got)
	}
	var envelope struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(ntfy.Body, &envelope); err != nil {
		t.Fatalf("bad test ntfy json: %v (%s)", err, ntfy.Body)
	}
	if !strings.Contains(envelope.Message, want.Lines[0]) {
		t.Errorf("test ntfy message does not carry the sample digest:\n%s", envelope.Message)
	}
}

func TestDeliverChangeFansOutOnlyToMatchingTargets(t *testing.T) {
	hookCh := make(chan received, 4)
	roomCh := make(chan received, 4)
	offCh := make(chan received, 4)
	ntfyCh := make(chan received, 4)
	hookSrv := receiver(t, hookCh)
	roomSrv := receiver(t, roomCh)
	offSrv := receiver(t, offCh)
	ntfySrv := receiver(t, ntfyCh)

	p, st := newTestProxy(t)
	if err := st.SaveMasterNames("testschool", "TEACHER", map[int64]string{5009: "A. Hartley"}); err != nil {
		t.Fatalf("seed teacher name: %v", err)
	}
	if _, err := st.AddWebhook(&store.Webhook{School: "testschool", ElementType: "TEACHER", ElementID: 5009,
		URL: hookSrv.URL, Enabled: true}); err != nil {
		t.Fatalf("add teacher webhook: %v", err)
	}
	if _, err := st.AddWebhook(&store.Webhook{School: "testschool", ElementType: "ROOM", ElementID: 169,
		URL: roomSrv.URL, Enabled: true}); err != nil {
		t.Fatalf("add room webhook: %v", err)
	}
	// a disabled subscription must never fire, even though it matches
	if _, err := st.AddWebhook(&store.Webhook{School: "testschool", ElementType: "TEACHER", ElementID: 5009,
		URL: offSrv.URL, Enabled: false}); err != nil {
		t.Fatalf("add disabled webhook: %v", err)
	}
	if _, err := st.AddNtfyTopic(&store.NtfyTopic{School: "testschool", Topic: "changes",
		BaseURL: ntfySrv.URL, Enabled: true}); err != nil {
		t.Fatalf("add ntfy topic: %v", err)
	}

	if err := p.deliverChange("testschool", 5000, 7, []store.PeriodRow{
		{PeriodID: 10, Kind: "REMOVED", Teacher: "A. Hartley", Subject: "MATH"},
		{PeriodID: 11, Kind: "ADDED", Teacher: "A. Hartley", Subject: "MATH"},
	}, []store.PeriodRow{
		{PeriodID: 10, Teacher: "A. Hartley", Subject: "MATH"},
	}); err != nil {
		t.Fatalf("deliverChange: %v", err)
	}
	// Delivery is queued durably and performed by the outbox worker, so drain it
	// explicitly rather than relying on a background goroutine.
	p.drainOutbox()

	hook := awaitRecv(t, hookCh)
	var payload struct {
		Event   string `json:"event"`
		School  string `json:"school"`
		ClassID int64  `json:"classId"`
		Version int64  `json:"version"`
		Changes []store.PeriodRow
	}
	if err := json.Unmarshal(hook.Body, &payload); err != nil {
		t.Fatalf("bad webhook json: %v (body=%s)", err, hook.Body)
	}
	if payload.Event != "change" || payload.School != "testschool" || payload.ClassID != 5000 || payload.Version != 7 {
		t.Errorf("payload header = %+v, want change/testschool/5000/7", payload)
	}
	if len(payload.Changes) != 2 {
		t.Errorf("changes = %d, want 2", len(payload.Changes))
	}
	hdr := hook.Header.Get("X-Untis-Summary")
	if !strings.Contains(hdr, "1 added") || !strings.Contains(hdr, "1 removed") {
		t.Errorf("summary header = %q, want it to name both kinds of change", hdr)
	}
	if strings.ContainsAny(hdr, "\r\n") {
		t.Errorf("summary header must stay single-line, got %q", hdr)
	}

	// The ntfy envelope is posted to the receiver's root (see ntfyPost); the
	// target matching is asserted by the channels that must stay silent below.
	if r := awaitRecv(t, ntfyCh); r.Path != "/" {
		t.Errorf("ntfy path = %q, want the server root \"/\"", r.Path)
	}
	expectNoRecv(t, roomCh, "room 169 webhook (the changed lessons had no room 169)")
	expectNoRecv(t, offCh, "disabled teacher webhook")
}

func TestPersonalDeliveriesExcludeOtherElectiveGroups(t *testing.T) {
	const school, date = "testschool", "2026-12-08"
	f := &fakeUpstream{}
	math := reconPeriod(10, date, "12:30", "13:15", 1, 2, 3)
	delete(math, "elements")
	math["text"] = map[string]any{"subject": "Mathe"}
	f.setTimetable(t, []map[string]any{math})
	p, st := newFakeProxyUpstream(t, f)
	seedClassOwner(t, st, "student", 7, 5000)
	changes := []store.PeriodRow{
		{PeriodID: 10, Kind: "CHANGED", Start: date + "T12:30Z", Subject: "Mathe"},
		{PeriodID: 11, Kind: "CHANGED", Start: date + "T14:10Z", Subject: "Wahlpflichtunterricht"},
	}
	mixed := make(chan received, 4)
	server := receiver(t, mixed)
	for _, topic := range []*store.NtfyTopic{
		{School: school, ElementType: "STUDENT", ElementID: 7, Topic: "personal", BaseURL: server.URL, Enabled: true},
		{School: school, ElementType: "CLASS", ElementID: 5000, Topic: "class", BaseURL: server.URL, Enabled: true},
	} {
		if _, err := st.AddNtfyTopic(topic); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.AddWebhook(&store.Webhook{School: school, ElementType: "STUDENT", ElementID: 7,
		URL: server.URL + "/personal-hook", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := p.deliverChange(school, 5000, 1, changes, nil); err != nil {
		t.Fatal(err)
	}
	p.drainOutbox()
	var gotClass, gotPersonal, gotWebhook bool
	for i := 0; i < 3; i++ {
		got := awaitRecv(t, mixed)
		if got.Path == "/personal-hook" {
			gotWebhook = true
			var payload struct{ Changes []store.PeriodRow }
			if err := json.Unmarshal(got.Body, &payload); err != nil || len(payload.Changes) != 1 || payload.Changes[0].PeriodID != 10 {
				t.Fatalf("unexpected personal webhook payload: %s (%v)", got.Body, err)
			}
			continue
		}
		var push struct{ Topic, Message string }
		if err := json.Unmarshal(got.Body, &push); err != nil {
			t.Fatal(err)
		}
		switch push.Topic {
		case "personal":
			gotPersonal = strings.Contains(push.Message, "Mathe") && !strings.Contains(push.Message, "Wahlpflichtunterricht")
			if !gotPersonal {
				t.Errorf("unexpected personal push: %s", push.Message)
			}
		case "class":
			gotClass = strings.Contains(push.Message, "Wahlpflichtunterricht")
		}
	}
	if !gotClass || !gotPersonal || !gotWebhook {
		t.Fatalf("delivery scopes: class=%v personal=%v webhook=%v", gotClass, gotPersonal, gotWebhook)
	}
	for _, req := range f.Forwards() {
		if req.Method != "getTimetable2017" {
			continue
		}
		var call struct {
			Params []struct {
				TimetableTimestamps *[]int `json:"timetableTimestamps"`
				Auth                struct{ OTP *int }
			}
		}
		if err := json.Unmarshal(req.Body, &call); err != nil || len(call.Params) != 1 || call.Params[0].TimetableTimestamps == nil || len(*call.Params[0].TimetableTimestamps) != 0 || call.Params[0].Auth.OTP == nil {
			t.Fatal("personal request must use a numeric OTP and an empty timestamp array")
		}
	}
	if err := p.deliverChange(school, 5000, 2, changes[1:], nil); err != nil {
		t.Fatal(err)
	}
	p.drainOutbox()
	if got := awaitRecv(t, mixed); !strings.Contains(string(got.Body), `"topic":"class"`) {
		t.Fatalf("only the class topic should receive the other elective: %s", got.Body)
	}
	select {
	case got := <-mixed:
		t.Fatalf("unexpected additional delivery: %s", got.Body)
	default:
	}
	sent, err := st.RecentSentOutbox(10)
	if err != nil || len(sent) != 4 {
		t.Fatalf("history should report only the four actual deliveries: %d, %v", len(sent), err)
	}
	for _, r := range sent {
		if strings.Contains(string(r.Payload), `"elementType":"STUDENT"`) && strings.Contains(string(r.Payload), "Wahlpflichtunterricht") {
			t.Fatal("personal delivery history retained other groups' lessons")
		}
	}
}

func TestPersonalChangesSkipUnverifiedRemovalAndRetryUpstreamError(t *testing.T) {
	const school, date = "testschool", "2026-12-08"
	f := &fakeUpstream{}
	p, st := newFakeProxyUpstream(t, f)
	seedClassOwner(t, st, "student", 7, 5000)
	student, err := st.StudentByPersonID(school, 7)
	if err != nil || student == nil {
		t.Fatalf("student: %v, %v", student != nil, err)
	}
	removed := []store.PeriodRow{
		{PeriodID: 10, Kind: "REMOVED", Start: date + "T12:30Z"},
		{PeriodID: 11, Kind: "REMOVED", Start: date + "T14:10Z"},
	}
	period := reconPeriod(10, date, "12:30", "13:15", 1, 2, 3)
	p.ownStudentDays.putWindow(school, 7, date, date, []map[string]any{period}, time.Now())
	p.stateFor(school).markTimetableChange(5000)
	f.setTimetableBody(`{"error":{"code":-8998}}`)
	if _, err := p.personalChangeRows(school, student, removed); err == nil {
		t.Fatal("an upstream error cannot establish that the lesson was removed")
	}
	f.setTimetable(t, []map[string]any{})
	rows, err := p.personalChangeRows(school, student, removed)
	if err != nil || len(rows) != 1 || rows[0].PeriodID != 10 || rows[0].Kind != "REMOVED" {
		t.Fatalf("removed personal lesson = %v, %v", rows, err)
	}
}

func TestPollDiscoversClassChangeAndBumpsVersion(t *testing.T) {
	f := &fakeUpstream{}
	f.setTimetable(t, []map[string]any{{
		"id": 10, "startDateTime": "2026-09-27 08:00:00", "endDateTime": "2026-09-27 08:45:00",
		"subject": "MATH", "elements": []any{map[string]any{"id": 5009, "type": "TEACHER"}},
	}})
	p, st := newFakeProxyUpstream(t, f)
	if err := st.UpsertUser(&store.User{Username: "owen", School: "testschool", Method: "key",
		PersonType: 5, PersonID: 7, ClassID: 5000, ClassName: "10b", Password: "replayable"}); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	p.pollOnce("testschool")
	p.drainOutbox()

	if v := st.ClassVersion("testschool", 5000); v != 1 {
		t.Errorf("ClassVersion = %d, want 1 after the first snapshot", v)
	}
	rows, ver, err := st.PendingChanges("testschool", 5000, 0)
	if err != nil {
		t.Fatalf("PendingChanges: %v", err)
	}
	if ver != 1 {
		t.Errorf("PendingChanges version = %d, want 1", ver)
	}
	if len(rows) != 1 || rows[0].Kind != "ADDED" || rows[0].PeriodID != 10 {
		t.Errorf("snapshot rows = %+v, want one ADDED row for period 10", rows)
	}
	// the poll must actually reach upstream (fresh fetch, not a cached answer)
	found := false
	for _, fw := range f.Forwards() {
		if fw.Method == "getTimetable2017" {
			found = true
		}
	}
	if !found {
		t.Errorf("no getTimetable2017 forward recorded, forwards = %d", len(f.Forwards()))
	}

	// polling again with unchanged data must not create a new version
	p.pollOnce("testschool")
	p.drainOutbox()
	if v := st.ClassVersion("testschool", 5000); v != 1 {
		t.Errorf("ClassVersion = %d after an unchanged poll, want 1", v)
	}
}

func TestPollInvalidatesPersonalWindowsBeforeDelivery(t *testing.T) {
	now := time.Now()
	start, end := pollWindow(now)
	today := now.Format("2006-01-02")
	period := map[string]any{"id": 10, "startDateTime": today + " 08:00:00", "endDateTime": today + " 08:45:00"}
	f := &fakeUpstream{}
	f.setTimetable(t, []map[string]any{period})
	p, st := newFakeProxyUpstream(t, f)
	if err := st.UpsertUser(&store.User{Username: "test-owner", School: "testschool", Method: "key",
		PersonType: 5, PersonID: 7, ClassID: 5000, Password: "replayable"}); err != nil {
		t.Fatal(err)
	}
	p.cacheRawMasterData("testschool", []byte(`{"result":{"masterData":{"teachers":[]}}}`))
	state := p.stateFor("testschool")
	oldStart := time.Now()
	oldClassKey := p.classResponseKey("testschool", 5000, start, end)
	otherClassKey := p.classResponseKey("testschool", 5001, start, end)
	oldPersonalKey := studentTimetableCacheKey("testschool", 7, start, end)
	p.tt.Put(oldPersonalKey, []byte(`{"result":{"previous":true}}`))
	p.rememberStudentPeriods("testschool", 7, start, end, []map[string]any{period}, oldStart)
	if _, ok := p.cachedStudentBody("testschool", 7, start, end); !ok {
		t.Fatal("personal cache was not warm before the poll")
	}
	changed, err := p.checkClassErr("testschool", 5000)
	if err != nil || !changed {
		t.Fatalf("poll did not detect a change: %v %v", changed, err)
	}
	select {
	case <-p.outboxWake:
	default:
		t.Fatal("change did not wake the delivery worker")
	}
	// A slower request that started before the poll may finish afterward.
	// Neither its exact response nor its overlapping personal days may satisfy
	// a request opened after the notification.
	p.tt.Put(oldClassKey, []byte(`{"result":{"previous":true}}`))
	p.tt.Put(oldPersonalKey, []byte(`{"result":{"previous":true}}`))
	p.rememberStudentPeriods("testschool", 7, start, end, []map[string]any{period}, oldStart)
	if _, ok := p.cachedStudentBody("testschool", 7, start, end); ok {
		t.Fatal("pre-alert personal data was still usable")
	}
	if p.classResponseKey("testschool", 5000, start, end) == oldClassKey ||
		p.classResponseKey("testschool", 5001, start, end) != otherClassKey {
		t.Fatal("class response cache was not invalidated for the changed class only")
	}
	fresh := time.Now()
	p.rememberStudentPeriods("testschool", 7, start, end, nil, fresh)
	p.rememberStudentPeriods("testschool", 7, start, end, []map[string]any{period}, oldStart)
	body, ok := p.cachedStudentBody("testschool", 7, start, end)
	if !ok || len(periodsFromBody(body)) != 0 || state.timetableChangedAt(0).IsZero() {
		t.Fatal("an older inflight response replaced the new personal timetable")
	}
}

// TestCancelledLessonNotifiesOnce is the end-to-end version of the store-level
// regression: poll repeatedly with the lesson absent upstream and count the
// ntfy posts that actually leave the process. Before the fix this grew by one
// per poll for as long as the lesson was still in the future.
func TestCancelledLessonNotifiesOnce(t *testing.T) {
	allowTestNotificationTargets(t)
	var mu sync.Mutex
	var posts []string
	ntfySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		posts = append(posts, fmt.Sprint(body["message"]))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer ntfySrv.Close()

	// the lesson is four days out, so it is well inside the fetch window
	// and therefore on the path that used to re-notify forever
	future := time.Now().AddDate(0, 0, 4)
	f := &fakeUpstream{}
	f.setTimetable(t, []map[string]any{{
		"id":            10,
		"startDateTime": future.Format("2006-01-02") + " 08:00:00",
		"endDateTime":   future.Format("2006-01-02") + " 08:45:00",
		"subject":       "MATH",
		"elements":      []any{map[string]any{"id": 5009, "type": "TEACHER"}},
	}})

	p, st := newFakeProxyUpstream(t, f)
	if err := st.UpsertUser(&store.User{Username: "owen", School: "testschool", Method: "key",
		PersonType: 5, PersonID: 7, ClassID: 5000, Password: "replayable"}); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := st.AddNtfyTopic(&store.NtfyTopic{School: "testschool", Topic: "changes",
		BaseURL: ntfySrv.URL, Enabled: true}); err != nil {
		t.Fatalf("add ntfy topic: %v", err)
	}

	p.pollOnce("testschool")
	p.drainOutbox() // the lesson is present
	// upstream cancels it
	f.setTimetable(t, nil)

	p.pollOnce("testschool")
	p.drainOutbox() // the cancellation: one notification
	time.Sleep(50 * time.Millisecond)

	// Count from here: the ADDED notification above is correct and expected.
	// What must not happen is a second one for the same cancellation.
	mu.Lock()
	atCancel := len(posts)
	cancelMsg := ""
	if atCancel > 0 {
		cancelMsg = posts[atCancel-1]
	}
	mu.Unlock()

	for i := 0; i < 5; i++ {
		p.pollOnce("testschool")
		p.drainOutbox()                   // unchanged: must be silent
		time.Sleep(20 * time.Millisecond) // let any goroutine finish
	}

	mu.Lock()
	got := len(posts)
	mu.Unlock()

	if got != atCancel {
		t.Errorf("ntfy posts grew from %d to %d across 5 unchanged polls — the same cancellation is being re-sent. Messages: %q",
			atCancel, got, posts)
	}
	if !strings.Contains(cancelMsg, "removed") {
		t.Errorf("notification does not look like a cancellation: %q", cancelMsg)
	}
	if v := st.ClassVersion("testschool", 5000); v != 2 {
		t.Errorf("ClassVersion = %d, want 2 (add + cancel, then steady)", v)
	}
}

// TestReinstatedLessonSendsNotification is the user-visible half of the
// reinstatement fix: a lesson that is cancelled and then restored must reach the
// subscriber, and must read as a lesson that is back rather than as a silent
// no-op. The digest marks ADDED as "new" and CHANGED with nothing at all, so
// this also pins which of the two a reinstatement reports as.
func TestReinstatedLessonSendsNotification(t *testing.T) {
	allowTestNotificationTargets(t)
	var mu sync.Mutex
	var posts []string
	ntfySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		posts = append(posts, fmt.Sprint(body["message"]))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer ntfySrv.Close()

	// far enough ahead that the window guard cannot drop it. Shaped like the
	// real API response: RFC3339 timestamps and a nested text object, because
	// textField and parsePeriodTime only understand those. A bare "subject" key
	// and a space-separated timestamp leave the digest with nothing to render,
	// which would test the fixture rather than the code.
	day := time.Now().AddDate(0, 0, 4)
	lesson := []map[string]any{{
		"id":            10,
		"startDateTime": day.Format(time.RFC3339),
		"endDateTime":   day.Add(45 * time.Minute).Format(time.RFC3339),
		"text":          map[string]any{"subject": "Mathe"},
		"elements": []any{
			map[string]any{"id": 5009, "type": "TEACHER"},
			map[string]any{"id": 169, "type": "ROOM"},
		},
	}}
	f := &fakeUpstream{}
	f.setTimetable(t, lesson)

	p, st := newFakeProxyUpstream(t, f)
	if err := st.UpsertUser(&store.User{Username: "owen", School: "testschool", Method: "key",
		PersonType: 5, PersonID: 7, ClassID: 5000, Password: "replayable"}); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := st.AddNtfyTopic(&store.NtfyTopic{School: "testschool", Topic: "changes",
		BaseURL: ntfySrv.URL, Enabled: true}); err != nil {
		t.Fatalf("add ntfy topic: %v", err)
	}
	if err := st.SaveMasterNames("testschool", "TEACHER", map[int64]string{5009: "A. Hartley"}); err != nil {
		t.Fatalf("seed teacher name: %v", err)
	}
	if err := st.SaveMasterNames("testschool", "ROOM", map[int64]string{169: "R204"}); err != nil {
		t.Fatalf("seed room name: %v", err)
	}

	p.pollOnce("testschool")
	p.drainOutbox()        // present
	f.setTimetable(t, nil) // cancelled
	p.pollOnce("testschool")
	p.drainOutbox()
	p.pollOnce("testschool")
	p.drainOutbox() // still cancelled: quiet
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	before := len(posts)
	mu.Unlock()

	f.setTimetable(t, lesson) // restored, byte-identical
	p.pollOnce("testschool")
	p.drainOutbox()
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	got := len(posts)
	msg := ""
	if got > before {
		msg = posts[got-1]
	}
	all := append([]string(nil), posts...)
	mu.Unlock()

	if got != before+1 {
		t.Fatalf("ntfy posts = %d, want %d — a reinstated lesson must notify. All messages: %q", got, before+1, all)
	}
	if !strings.Contains(msg, "new") {
		t.Errorf("reinstatement message lacks the %q marker, so a subscriber cannot tell the lesson is back: %q", "new", msg)
	}
	// The subject resolves because the fixture now matches the real response
	// shape, so the line is a real lesson rather than a bare "new lesson". The
	// room is left out deliberately: it resolves through the masterdata cache,
	// which this fake upstream does not serve, so asserting it would be
	// asserting the fixture.
	for _, want := range []string{"new", "Mathe", day.Format("02.01.")} {
		if !strings.Contains(msg, want) {
			t.Errorf("reinstatement message missing %q, so the subscriber cannot tell which lesson is back: %q", want, msg)
		}
	}
	if strings.TrimSpace(msg) == "new lesson" {
		t.Errorf("reinstatement rendered as a bare marker with no lesson detail: %q", msg)
	}
	if v := st.ClassVersion("testschool", 5000); v != 3 {
		t.Errorf("ClassVersion = %d, want 3 (add, cancel, reinstate)", v)
	}
}

func TestStartPollLoopRunsImmediatePassAndStops(t *testing.T) {
	f := &fakeUpstream{}
	f.setTimetable(t, []map[string]any{{
		"id": 11, "startDateTime": "2026-09-28 09:00:00", "endDateTime": "2026-09-28 09:45:00",
		"subject": "BIO",
	}})
	p, st := newFakeProxyUpstream(t, f)
	if err := st.UpsertUser(&store.User{Username: "owen", School: "testschool", Method: "key",
		PersonType: 5, PersonID: 7, ClassID: 5000, Password: "replayable"}); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		p.StartPollLoop("testschool", time.Hour, done)
		close(stopped)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for st.ClassVersion("testschool", 5000) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("StartPollLoop did not run its immediate pass")
		}
		time.Sleep(5 * time.Millisecond)
	}

	close(done)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("StartPollLoop did not return after done was closed")
	}
}

func TestCheckClassWithoutOwnerSkips(t *testing.T) {
	f := &fakeUpstream{}
	p, st := newFakeProxyUpstream(t, f)
	// a session-only account (no replayable credential) can never own a class
	if err := st.UpsertUser(&store.User{Username: "evan", School: "testschool", Method: "session",
		PersonType: 5, PersonID: 9, ClassID: 4421}); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if p.checkClass("testschool", 4421) {
		t.Error("checkClass reported a change for a class with no replayable owner")
	}
	if v := st.ClassVersion("testschool", 4421); v != 0 {
		t.Errorf("ClassVersion = %d, want 0 (nothing was stored)", v)
	}
	if n := len(f.Forwards()); n != 0 {
		t.Errorf("upstream forwards = %d, want 0 (no owner -> no fetch)", n)
	}
}

// TestCheckClassRecordsObservedWindowEnd is the wiring half of the daily-horizon
// fix: the poller must pass the end of its fetch window to the snapshot so the
// next poll can tell a newly visible day from a real change.
func TestCheckClassRecordsObservedWindowEnd(t *testing.T) {
	f := &fakeUpstream{}
	future := time.Now().AddDate(0, 0, 4)
	f.setTimetable(t, []map[string]any{{
		"id":            10,
		"startDateTime": future.Format("2006-01-02") + "T08:00",
		"endDateTime":   future.Format("2006-01-02") + "T08:45",
		"elements":      []any{},
	}})
	p, st := newFakeProxyUpstream(t, f)
	seedClassOwner(t, st, "owen", 100, 5000)

	if !p.checkClass("testschool", 5000) {
		t.Fatal("first poll should store the initial snapshot")
	}
	_, want := pollWindow(time.Now())
	if got := st.ObservedWindowEnd("testschool", 5000); got != want {
		t.Errorf("ObservedWindowEnd = %q, want the fetch-window end %q", got, want)
	}
}

func TestSetNtfyBaseOverridesDefaultServer(t *testing.T) {
	old := ntfyBase
	defer SetNtfyBase(old)
	SetNtfyBase("https://ntfy.example.org/")
	if ntfyBase != "https://ntfy.example.org" {
		t.Errorf("ntfyBase = %q, want the trimmed override", ntfyBase)
	}
	if got := ntfyBaseURL(&store.NtfyTopic{Topic: "t"}); got != "https://ntfy.example.org" {
		t.Errorf("default topic base = %q, want the global override", got)
	}
	if got := ntfyBaseURL(&store.NtfyTopic{Topic: "t", BaseURL: "https://own.example.org/"}); got != "https://own.example.org" {
		t.Errorf("per-topic base = %q, want the topic override (trailing slash trimmed)", got)
	}
}

func TestKlassesExpired(t *testing.T) {
	p, _ := newTestProxy(t)
	if p.klassesExpired(time.Now()) {
		t.Error("klasses fetched just now must not be expired")
	}
	if !p.klassesExpired(time.Now().Add(-2 * time.Hour)) {
		t.Error("klasses fetched 2h ago must be expired (TTL is one hour)")
	}
	if !p.klassesExpired(time.Now().Add(-61 * time.Minute)) {
		t.Error("klasses fetched 61min ago must be expired")
	}
	if p.klassesExpired(time.Now().Add(-59 * time.Minute)) {
		t.Error("klasses fetched 59min ago must still be fresh")
	}
}

func TestEnsureReconScanIsNoopWithoutPool(t *testing.T) {
	p, st := newTestProxy(t)
	p.ensureReconScan("zweitschule") // empty pool: nothing to reconstruct
	p.schoolsMu.Lock()
	active := p.reconActive
	p.schoolsMu.Unlock()
	if len(active) != 0 {
		t.Errorf("reconActive = %v, want no scan for an empty school", active)
	}
	// the default school's recon is owned by StartRecon at boot
	if err := st.UpsertUser(&store.User{Username: "dee", ClassID: 5000, Password: "pw"}); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	p.ensureReconScan(p.opts.School)
	p.schoolsMu.Lock()
	active = p.reconActive
	p.schoolsMu.Unlock()
	if len(active) != 0 {
		t.Errorf("reconActive = %v, want the default school left to StartRecon", active)
	}
}

func TestHandleAdminLoginRedirectsAdmins(t *testing.T) {
	p, st := newTestProxy(t)
	if err := st.UpsertUser(&store.User{Username: "bob", Admin: true}); err != nil {
		t.Fatalf("seed admin: %v", err)
	}

	// anonymous -> the OTP login page
	req := httptest.NewRequest(http.MethodGet, "/admin/login", nil)
	rec := httptest.NewRecorder()
	p.handleAdminLogin(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("anonymous status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("content-type = %q, want the login page html", ct)
	}
	if len(rec.Body.Bytes()) == 0 {
		t.Error("admin login page is empty")
	}

	// logged-in admin -> straight to the dashboard
	req = httptest.NewRequest(http.MethodGet, "/admin/login", nil)
	req.AddCookie(&http.Cookie{Name: "JSESSIONID", Value: p.sessions.New("bob", 0).ID})
	rec = httptest.NewRecorder()
	p.handleAdminLogin(rec, req)
	if rec.Code != http.StatusFound {
		t.Errorf("admin status = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/admin" {
		t.Errorf("Location = %q, want /admin", loc)
	}

	// logged-in non-admin -> the page again (the JSON-RPC login decides)
	if err := st.UpsertUser(&store.User{Username: "dee"}); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/admin/login", nil)
	req.AddCookie(&http.Cookie{Name: "JSESSIONID", Value: p.sessions.New("dee", 0).ID})
	rec = httptest.NewRecorder()
	p.handleAdminLogin(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("non-admin status = %d, want 200 (login page, not a redirect)", rec.Code)
	}
}

// Local-only receiver permission is scoped to each test; production defaults stay strict.
func allowTestNotificationTargets(t *testing.T) {
	t.Helper()
	previous := allowPrivateTargets
	allowPrivateTargets = true
	t.Cleanup(func() { notificationHTTPClient.CloseIdleConnections(); allowPrivateTargets = previous })
}
