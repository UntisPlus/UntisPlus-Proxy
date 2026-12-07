package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTimetableChangesV1Contract(t *testing.T) {
	f := &fakeUpstream{}
	p, st := newFakeProxyUpstream(t, f)
	seedClassOwner(t, st, "student", 7, 5000)
	session := p.sessions.New("student", 0)
	handler := p.Handler()
	request := func(query, cookie string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, timetableChangesV1Path+query, nil)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: "JSESSIONID", Value: cookie})
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	wantProblem := func(w *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		var problem apiProblem
		err := json.Unmarshal(w.Body.Bytes(), &problem)
		if w.Code != status || err != nil || problem.Code != code || problem.Message == "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("wanted HTTP %d %q, got HTTP %d %s", status, code, w.Code, w.Body)
		}
	}
	wantProblem(request("", ""), 401, "authentication_required")
	wantProblem(request("", "expired"), 401, "authentication_required")
	wantProblem(request("?classId=5001", session.ID), 403, "permission_denied")
	if err := st.UpsertSchool("another-school"); err != nil {
		t.Fatal(err)
	}
	wantProblem(request("?school=another-school", session.ID), 403, "permission_denied")
	if err := st.SetSchoolBlocked("another-school", true); err != nil {
		t.Fatal(err)
	}
	wantProblem(request("?school=another-school", session.ID), 403, "school_not_allowed")
	if err := st.SetFeatureEnabled("testschool", "changes", false); err != nil {
		t.Fatal(err)
	}
	wantProblem(request("", session.ID), 403, "feature_disabled")
	if err := st.SetFeatureEnabled("testschool", "changes", true); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"?classId=0", "?classId=5000&classId=5001", "?since=-1", "?sinceEvents="} {
		wantProblem(request(q, session.ID), 400, "invalid_query")
	}
	wantProblem(request("", session.ID), 503, "timetable_not_ready")

	f.setTimetable(t, nil)
	if changed, err := p.checkClassErr("testschool", 5000); err != nil || changed {
		t.Fatalf("empty poll: %v, %v", changed, err)
	}
	w := request("", session.ID)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"changes":[]`) {
		t.Fatalf("empty snapshot: HTTP %d %s", w.Code, w.Body)
	}
	if w := request("?since=0", session.ID); w.Code != 304 || w.Body.Len() != 0 {
		t.Fatalf("conditional read: HTTP %d %s", w.Code, w.Body)
	}

	day := time.Now().Format(time.DateOnly)
	f.setTimetable(t, []map[string]any{reconPeriod(10, day, "12:30", "13:15", 1, 2, 3)})
	if changed, err := p.checkClassErr("testschool", 5000); err != nil || !changed {
		t.Fatalf("nonempty poll: %v, %v", changed, err)
	}
	for _, tc := range []struct {
		body     string
		upstream int
		status   int
		code     string
	}{
		{`{"result":{}}`, 0, 502, "invalid_upstream_response"},
		{`{"result":{"timetable":{"periods":null}}}`, 0, 502, "invalid_upstream_response"},
		{`{"result":{"timetable":{"periods":[null]}}}`, 0, 502, "invalid_upstream_response"},
		{`{"error":{"code":-8520,"message":"private upstream detail"}}`, 0, 502, "upstream_auth_failed"},
		{`{"error":{"code":-8998}}`, 0, 502, "upstream_rejected"},
		{`{}`, 401, 502, "upstream_auth_failed"},
		{`{}`, 403, 502, "upstream_access_denied"},
		{`{}`, 503, 503, "upstream_unavailable"},
	} {
		t.Run(tc.code+tc.body, func(t *testing.T) {
			f.setTimetableBody(tc.body)
			f.setTimetableStatus(tc.upstream)
			if changed, err := p.checkClassErr("testschool", 5000); err == nil || changed {
				t.Fatalf("failed poll: %v, %v", changed, err)
			}
			w := request("?since=1", session.ID)
			wantProblem(w, tc.status, tc.code)
			if strings.Contains(w.Body.String(), "private upstream detail") {
				t.Fatal("upstream message leaked")
			}
			rows, err := st.LoadClassSnapshot("testschool", 5000)
			if err != nil || len(rows) != 1 || rows[0].PeriodID != 10 || rows[0].Kind == "REMOVED" {
				t.Fatalf("poll failure changed the snapshot: %v, %v", rows, err)
			}
		})
	}
	f.setTimetableStatus(0)
	f.setTimetable(t, []map[string]any{reconPeriod(10, day, "12:30", "13:15", 1, 2, 3)})
	if changed, err := p.checkClassErr("testschool", 5000); err != nil || changed {
		t.Fatalf("recovery poll: %v, %v", changed, err)
	}
	if w := request("?since=1", session.ID); w.Code != 304 {
		t.Fatalf("recovered response: HTTP %d %s", w.Code, w.Body)
	}
	state := p.stateFor("testschool")
	state.pollMu.Lock()
	state.classPolls[5000] = classPollResult{checkedAt: time.Now().Add(-2 * healthPollStaleAfter)}
	state.pollMu.Unlock()
	wantProblem(request("?since=1", session.ID), 503, "timetable_stale")
}

func TestOpenAPIV1IsServedWithTimetableContract(t *testing.T) {
	p, _ := newTestProxy(t)
	w := httptest.NewRecorder()
	p.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, openAPIV1Path, nil))
	var spec struct {
		OpenAPI string
		Paths   map[string]map[string]struct{ Responses map[string]json.RawMessage }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &spec); w.Code != 200 || err != nil || spec.OpenAPI != "3.1.1" {
		t.Fatalf("OpenAPI: HTTP %d, version %q, error %v", w.Code, spec.OpenAPI, err)
	}
	for _, code := range []string{"200", "304", "400", "401", "403", "500", "502", "503"} {
		if spec.Paths[timetableChangesV1Path]["get"].Responses[code] == nil {
			t.Errorf("response %s missing from the OpenAPI contract", code)
		}
	}
}
