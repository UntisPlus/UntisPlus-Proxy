package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"untis-proxy/internal/access"
	"untis-proxy/internal/store"
	"untis-proxy/internal/untis"
)

func TestBetterUntisKeyLoginThenPersonalTimetable(t *testing.T) {
	const secret = "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"
	code := untis.TOTPAt(secret, time.Now())
	for _, account := range []struct {
		name, kind string
		personType int
	}{
		{"student", "STUDENT", 5},
		{"teacher", "TEACHER", 2},
	} {
		for _, sendCookie := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cookie=%t", account.name, sendCookie), func(t *testing.T) {
				f := &fakeUpstream{
					restBody:  fmt.Sprintf(`{"data":{"klasseId":5000,"loginServiceConfig":{"user":{"personId":7,"isAdmin":false,"persons":[{"id":7,"type":%d}]}}}}`, account.personType),
					timetable: `{"result":{"timetable":{"periods":[{"id":84,"date":20260921}]}}}`,
				}
				p, st := newFakeProxyUpstream(t, f)
				handler := p.Handler()
				post := func(method, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
					r := httptest.NewRequest(http.MethodPost, "https://proxy.test/WebUntis/jsonrpc_intern.do?school=testschool&m="+method, strings.NewReader(body))
					r.Header.Set("Content-Type", "application/json")
					if cookie != nil {
						r.AddCookie(cookie)
					}
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					return w
				}
				auth := map[string]any{"user": account.name, "otp": code, "clientTime": 1790000000000}
				// First app login carrying only a one-time code is refused with
				// -8520 until a reusable credential is enrolled.
				blocked := post("getUserData2017", internBody("getUserData2017", map[string]any{"auth": auth}), nil)
				if findCookie(blocked, "JSESSIONID") != "" || errCode(t, blocked) != -8520 {
					t.Fatalf("OTP-only login should be refused with -8520: %s", blocked.Body.String())
				}
				if err := st.UpsertSecret(account.name, secret); err != nil {
					t.Fatal(err)
				}
				login := post("getUserData2017", internBody("getUserData2017", map[string]any{"auth": auth}), nil)
				sid := findCookie(login, "JSESSIONID")
				u, err := st.GetUserInSchool("testschool", account.name)
				if sid == "" || err != nil || u == nil || u.PersonType != int64(account.personType) || u.PersonID != 7 || u.Password != secret {
					t.Fatalf("key login did not register the expected identity: %s", login.Body.String())
				}
				var cookie *http.Cookie
				if sendCookie {
					cookie = &http.Cookie{Name: "JSESSIONID", Value: sid}
				}
				params := ttParam(7, account.kind, "2026-09-21", "2026-09-27", "")
				params["auth"] = auth
				timetable := post("getTimetable2017", internBody("getTimetable2017", params), cookie)
				if timetable.Code != http.StatusOK || !strings.Contains(timetable.Body.String(), `"id":84`) {
					t.Fatalf("first personal timetable failed: HTTP %d %s", timetable.Code, timetable.Body.String())
				}
				calls := f.Forwards()
				if len(calls) != 1 || !strings.Contains(string(calls[0].Body), `"otp":"`+code+`"`) {
					t.Fatal("personal timetable did not use the app's current upstream code")
				}
				if account.personType == 5 && strings.Contains(calls[0].Cookie, "JSESSIONID") {
					t.Fatal("student personal timetable should not reuse the upstream session cookie")
				}
			})
		}
	}
}

func basicFixture(t *testing.T) (*Proxy, *store.Store, *fakeUpstream) {
	t.Helper()
	f := &fakeUpstream{timetable: `{"result":{"periods":[],"stock":true}}`}
	p, st := newFakeProxyUpstream(t, f)
	seedClassOwner(t, st, "student", 7, 5000)
	seedTeacherSource(t, st, "staff", 42)
	if err := st.ApplyUpstreamBasic("testschool", "student"); err != nil {
		t.Fatal(err)
	}
	return p, st, f
}
func TestBasicUsesOwnUpstreamAndPreservesCatalog(t *testing.T) {
	p, _, f := basicFixture(t)
	body := internBody("getTimetable2017", ttParam(42, "TEACHER", "2026-09-21", "2026-09-27", "student"))
	rec := internReq(t, p, "getTimetable2017", "student", body)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"stock":true`) {
		t.Fatalf("stock timetable failed: %s", rec.Body.String())
	}
	for _, call := range f.Forwards() {
		if call.Method == "getTimetable2017" && (!strings.Contains(string(call.Body), `"user":"student"`) || strings.Contains(string(call.Body), `"user":"staff"`)) {
			t.Fatal("Basic borrowed teacher identity")
		}
	}
	raw := []byte(`{"result":{"masterData":{"teachers":[{"id":42,"displayAllowed":true}],"klassen":[{"id":9,"displayable":true}]}}}`)
	if string(p.markPooledElementsDisplayable("testschool", raw, "student")) != string(raw) {
		t.Fatal("Basic changed upstream catalog")
	}
}
func TestBasicLocalFeaturesRequireExplicitGrants(t *testing.T) {
	p, st, _ := basicFixture(t)
	if string(p.enrichHomeWorkResponse([]byte(`{"result":{"homeWorks":[{"id":1}]}}`), "testschool", "student")) != `{"result":{"homeWorks":[{"id":1}]}}` {
		t.Fatal("Basic enriched homework")
	}
	u, _ := st.GetUser("student")
	if p.canViewPersonalBoosted(u, "testschool") || p.canViewPool(u, "testschool") {
		t.Fatal("Basic grants proxy supplements")
	}
	for _, path := range []string{"/api/homework/flags", "/api/absence/notes"} {
		w := sessionedRequest(t, p, "student", http.MethodGet, path, "")
		if w.Code != 403 {
			t.Fatalf("Basic local feature status %d %s", w.Code, w.Body.String())
		}
	}
	st.SetUserCapGrant("testschool", "student", string(access.CapHomeworkOwnManage), 1)
	w := sessionedRequest(t, p, "student", http.MethodGet, "/api/homework/flags", "")
	if w.Code != 200 {
		t.Fatal("explicit private feature grant ignored")
	}
}

func TestStudentWithoutSavedKeyUsesLiveOTPOnlyForOwnUpstreamTimetable(t *testing.T) {
	f := &fakeUpstream{timetable: `{"result":{"periods":[],"stock":true}}`}
	p, st := newFakeProxyUpstream(t, f)
	if err := st.UpsertUser(&store.User{Username: "student", School: "testschool", Method: "key", PersonType: 5, PersonID: 7, ClassID: 5000}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		kind string
		id   int64
	}{
		{"STUDENT", 7},
		{"CLASS", 5000},
		{"STUDENT", 99},
		{"CLASS", 6000},
	} {
		params := ttParam(tc.id, tc.kind, "2026-09-21", "2026-09-27", "student")
		params["auth"] = map[string]any{"user": "student", "otp": 123456, "key": "do-not-forward"}
		params["timetableTimestamps"] = []int64{42, 48}
		body := internBody("getTimetable2017", params)
		before := len(f.Forwards())
		rec := internReq(t, p, "getTimetable2017", "", body)
		calls := f.Forwards()[before:]
		if tc.id != 7 && tc.id != 5000 {
			if len(calls) != 0 || errCode(t, rec) != -8520 {
				t.Fatalf("foreign target reached upstream: %s", rec.Body.String())
			}
			continue
		}
		if !strings.Contains(rec.Body.String(), `"stock":true`) || len(calls) != 1 ||
			!strings.Contains(string(calls[0].Body), `"otp":123456`) ||
			!strings.Contains(string(calls[0].Body), `"timetableTimestamps":[42,48]`) ||
			strings.Contains(string(calls[0].Body), `"key"`) || !strings.HasPrefix(calls[0].Cookie, "schoolname=") ||
			strings.Contains(calls[0].Cookie, "JSESSIONID") {
			t.Fatalf("expected a self-authenticated read without reusable credentials: %s", rec.Body.String())
		}
	}
	if err := st.SetUserCapGrant("testschool", "student", string(access.CapTimetableStudentPersonalUpstreamView), -1); err != nil {
		t.Fatal(err)
	}
	body := internBody("getTimetable2017", ttParam(7, "STUDENT", "2026-09-21", "2026-09-27", "student"))
	before := len(f.Forwards())
	if rec := internReq(t, p, "getTimetable2017", "", body); errCode(t, rec) != -8509 || len(f.Forwards()) != before {
		t.Fatalf("blocked personal timetable reached upstream: %s", rec.Body.String())
	}
}

func TestCompatibilityRoutesAreBoundedPrivateAndDoNotWriteUpstream(t *testing.T) {
	f := &fakeUpstream{timetable: `{"result":{"periods":[]}}`, restBody: `{"data":{"loginServiceConfig":{"user":{"personId":7,"persons":[{"id":7,"type":5}]}}}}`}
	p, st := newFakeProxyUpstream(t, f)
	seedClassOwner(t, st, "student", 7, 5000)
	st.SetAdmin("bob", true)
	before := len(f.Forwards())
	w := adminRequest(t, p, "bob", "GET", "/admin/access/compatibility?school=testschool&user=student", "")
	if w.Code != 200 || strings.Contains(w.Body.String(), "replayable") || len(f.Forwards()) != before {
		t.Fatalf("stored diagnostics fetched upstream or leaked credentials %s", w.Body.String())
	}
	if denied := adminRequest(t, p, "student", "GET", "/admin/access/compatibility?school=testschool&user=student", ""); denied.Code != 403 {
		t.Fatal("non-admin diagnostics accepted")
	}
	for _, body := range []string{`{"from":"bad","to":"2026-09-21"}`, `{"from":"2025-01-01","to":"2026-01-01"}`} {
		w = adminRequest(t, p, "bob", "POST", "/admin/access/compatibility-probe?school=testschool&user=student", body)
		if w.Code != 400 {
			t.Fatal("unbounded probe accepted")
		}
	}
	w = adminRequest(t, p, "bob", "POST", "/admin/access/compatibility-probe?school=testschool&user=student", `{"from":"2026-09-21","to":"2026-09-22"}`)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var probe compatibilityProbe
	json.Unmarshal(w.Body.Bytes(), &probe)
	if probe.Status != "empty_or_unavailable" || probe.UpstreamAdmin != nil {
		t.Fatalf("empty/unknown probe claimed support: %s", w.Body.String())
	}
	for _, call := range f.Forwards() {
		if call.Method != "getTimetable2017" {
			t.Fatalf("unexpected upstream method: %s", call.Method)
		}
	}
	raw, found, _ := st.CompatibilityResult("testschool", "student")
	if !found || strings.Contains(string(raw), "replayable") {
		t.Fatal("unsafe or missing diagnostic cache")
	}
}

func TestCompatibilityNeverProbesArbitraryPersonOrForeignSchool(t *testing.T) {
	f := &fakeUpstream{restBody: `{"data":{"loginServiceConfig":{"user":{"personId":7,"persons":[{"id":7,"type":5}]}}}}`}
	p, st := newFakeProxyUpstream(t, f)
	seedClassOwner(t, st, "student", 7, 5000)
	st.SetAdmin("bob", true)
	body := `{"from":"2026-09-21","to":"2026-09-21","personId":9999}`
	w := adminRequest(t, p, "bob", "POST", "/admin/access/compatibility-probe?school=testschool&user=student", body)
	var result compatibilityProbe
	json.Unmarshal(w.Body.Bytes(), &result)
	if w.Code != 200 || result.Status != "identity_selection_required" || len(f.Forwards()) != 0 {
		t.Fatalf("foreign person fetched: %s", w.Body.String())
	}
	before := len(f.Rests())
	w = adminRequest(t, p, "bob", "POST", "/admin/access/compatibility-probe?school=foreign&user=student", body)
	if w.Code != 400 || len(f.Rests()) != before {
		t.Fatal("foreign-school probe reached upstream")
	}
}
func TestBasicBlocksSyntheticTechniqueButAllowsAnExplicitExtra(t *testing.T) {
	p, st, _ := basicFixture(t)
	w := internReq(t, p, "getTimetable2017", "student", internBody("getTimetable2017", ttParam(technikClassID, "CLASS", "2026-09-21", "2026-09-21", "student")))
	if errCode(t, w) != -8509 {
		t.Fatalf("Basic accessed synthetic aggregate: %s", w.Body.String())
	}
	st.SetUserCapGrant("testschool", "student", string(access.CapEventsPersonalView), 1)
	if !p.proxyLocalAllowed("testschool", "student", access.CapEventsPersonalView) || p.proxyLocalAllowed("foreign", "student", access.CapEventsPersonalView) {
		t.Fatal("personal extra scope not enforced")
	}
}

func TestCompatibilityDoesNotCountMalformedLessonsAsObserved(t *testing.T) {
	f := &fakeUpstream{timetable: `{"result":{"periods":[{}]}}`, restBody: `{"data":{"loginServiceConfig":{"user":{"personId":7,"persons":[{"id":7,"type":5}]}}}}`}
	p, st := newFakeProxyUpstream(t, f)
	seedClassOwner(t, st, "student", 7, 5000)
	st.SetAdmin("bob", true)
	w := adminRequest(t, p, "bob", "POST", "/admin/access/compatibility-probe?school=testschool&user=student", `{"from":"2026-09-21","to":"2026-09-21"}`)
	var report compatibilityProbe
	json.Unmarshal(w.Body.Bytes(), &report)
	if w.Code != 200 || report.Status != "unavailable" || report.PeriodCount != 0 {
		t.Fatalf("malformed data claimed compatibility: %s", w.Body.String())
	}
}
