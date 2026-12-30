package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"untis-proxy/internal/store"
)

const liveTestSecret = "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"

func liveTestBody(t *testing.T, rec interface{}) map[string]any {
	t.Helper()
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLiveAccessChecksAndIdentityRepair(t *testing.T) {
	f := &fakeUpstream{
		restBody: `{"data":{"klasseId":-1,"loginServiceConfig":{"user":{"personId":900,"persons":[{"id":700,"type":5,"classId":5000,"displayName":"Child"}]}}}}`,
	}
	f.setTimetable(t, []map[string]any{{"id": 84, "startDateTime": "2026-12-29T08:00:00"}})
	p, st := newFakeProxyUpstream(t, f)
	if err := st.SetAdmin("bob", true); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUser(&store.User{
		Username: "guardian", School: "testschool", Method: "key", Password: liveTestSecret,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertElementNames("testschool", "ROOM", map[int64]string{169: "R12"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertElementNames("testschool", "TEACHER", map[int64]string{42: "A. Hartley"}); err != nil {
		t.Fatal(err)
	}

	rec := adminRequest(t, p, "bob", http.MethodPost, "/admin/users/check-access", `{"users":["guardian"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("check-access status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var check struct {
		Checked int `json:"checked"`
		Valid   int `json:"valid"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &check); err != nil {
		t.Fatal(err)
	}
	if check.Checked != 1 || check.Valid != 1 {
		t.Fatalf("check-access = %+v, want 1 valid", check)
	}
	live, found, err := st.LiveAccessResult("testschool", "guardian")
	if err != nil || !found {
		t.Fatalf("live access not persisted: found=%v err=%v", found, err)
	}
	if live.CredentialStatus != "valid" || live.PersonalStatus != "observed_nonempty" || live.PersonalPeriods != 1 ||
		live.RoomsStatus != "observed_nonempty" || live.TeachersStatus != "observed_nonempty" {
		t.Fatalf("unexpected live access result: %+v", live)
	}
	forwards := f.Forwards()
	if len(forwards) != 3 {
		t.Fatalf("expected personal, room and teacher probes, got %d forwards", len(forwards))
	}
	if !strings.Contains(string(forwards[0].Body), `"id":700`) || !strings.Contains(string(forwards[1].Body), `"type":"ROOM"`) ||
		!strings.Contains(string(forwards[2].Body), `"type":"TEACHER"`) {
		t.Fatalf("unexpected probe targets: %s | %s | %s", forwards[0].Body, forwards[1].Body, forwards[2].Body)
	}

	usersRec := adminRequest(t, p, "bob", http.MethodGet, "/admin/users", "")
	var usersOut struct {
		Users []map[string]any `json:"users"`
	}
	if err := json.Unmarshal(usersRec.Body.Bytes(), &usersOut); err != nil {
		t.Fatal(err)
	}
	var guardianRow map[string]any
	for _, row := range usersOut.Users {
		if row["username"] == "guardian" {
			guardianRow = row
		}
	}
	if guardianRow == nil || liveTestBody(t, guardianRow["liveAccess"])["personalStatus"] != "observed_nonempty" {
		t.Fatalf("GET /admin/users did not expose live access: %s", usersRec.Body.String())
	}

	repair := adminRequest(t, p, "bob", http.MethodPost, "/admin/users/repair-identity", `{"users":["guardian"]}`)
	if repair.Code != http.StatusOK {
		t.Fatalf("repair-identity status = %d (%s)", repair.Code, repair.Body.String())
	}
	u, err := st.GetUser("guardian")
	if err != nil || u == nil || u.PersonID != 900 || u.PersonType != 0 {
		t.Fatalf("guardian identity not repaired: %+v %v", u, err)
	}
	links, err := st.AccountLinks("testschool", "guardian")
	if err != nil || !links.Guardian || len(links.Persons) != 1 || links.Persons[0].ID != 700 {
		t.Fatalf("linked child not saved: %+v %v", links, err)
	}
}

func TestLiveAccessReportsDenialsAndRejections(t *testing.T) {
	f := &fakeUpstream{
		restBody:        `{"data":{"klasseId":5000,"loginServiceConfig":{"user":{"personId":7,"persons":[{"id":7,"type":5,"displayName":"Learner"}]}}}}`,
		timetableStatus: http.StatusForbidden,
	}
	p, st := newFakeProxyUpstream(t, f)
	if err := st.SetAdmin("bob", true); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUser(&store.User{
		Username: "learner", School: "testschool", Method: "key", Password: liveTestSecret,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertElementNames("testschool", "ROOM", map[int64]string{169: "R12"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertElementNames("testschool", "TEACHER", map[int64]string{42: "A. Hartley"}); err != nil {
		t.Fatal(err)
	}
	rec := adminRequest(t, p, "bob", http.MethodPost, "/admin/users/check-access", `{"users":["learner"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("check-access status = %d (%s)", rec.Code, rec.Body.String())
	}
	live, found, err := st.LiveAccessResult("testschool", "learner")
	if err != nil || !found {
		t.Fatalf("live access not persisted: found=%v err=%v", found, err)
	}
	if live.CredentialStatus != "valid" || live.PersonalStatus != "upstream_access_denied" ||
		live.RoomsStatus != "upstream_access_denied" || live.TeachersStatus != "upstream_access_denied" {
		t.Fatalf("access denial should not be reported as a dead credential: %+v", live)
	}

	bad := &fakeUpstream{authenticateBody: `{"jsonrpc":"2.0","id":"1","error":{"code":-8504,"message":"bad credentials"}}`}
	p2, st2 := newFakeProxyUpstream(t, bad)
	if err := st2.SetAdmin("bob", true); err != nil {
		t.Fatal(err)
	}
	if err := st2.UpsertUser(&store.User{
		Username: "stale", School: "testschool", Method: "password", Password: "not-the-password",
	}); err != nil {
		t.Fatal(err)
	}
	rec = adminRequest(t, p2, "bob", http.MethodPost, "/admin/users/check-access", `{"users":["stale"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("check-access status = %d (%s)", rec.Code, rec.Body.String())
	}
	live, found, err = st2.LiveAccessResult("testschool", "stale")
	if err != nil || !found || live.CredentialStatus != "bad_credentials" {
		t.Fatalf("expected bad_credentials live status, got %+v %v %v", live, found, err)
	}
}

func TestRepairIdentityDropsNonPositivePersonAndReviewClearsWarnings(t *testing.T) {
	f := &fakeUpstream{
		restBody: `{"data":{"klasseId":-1,"loginServiceConfig":{"user":{"personId":-1,"persons":[{"id":-1,"type":16,"displayName":""}]}}}}`,
	}
	p, st := newFakeProxyUpstream(t, f)
	if err := st.SetAdmin("bob", true); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUser(&store.User{
		Username: "generic", School: "testschool", Method: "key", Password: liveTestSecret,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAccountLinks("testschool", "generic", -1, []byte(`[{"id":-1,"type":16}]`)); err != nil {
		t.Fatal(err)
	}
	rec := adminRequest(t, p, "bob", http.MethodPost, "/admin/users/repair-identity", `{"users":["generic"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("repair-identity status = %d (%s)", rec.Code, rec.Body.String())
	}
	u, err := st.GetUser("generic")
	if err != nil || u == nil || u.PersonID != 0 {
		t.Fatalf("negative person id should not be persisted: %+v %v", u, err)
	}
	links, err := st.AccountLinks("testschool", "generic")
	if err != nil || links.ActivePersonID < 0 || len(links.Persons) != 0 {
		t.Fatalf("non-positive linked persons not pruned: %+v %v", links, err)
	}
	rec = adminRequest(t, p, "bob", http.MethodPost, "/admin/users/review", `{"users":["generic"],"note":"No school person upstream"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("review status = %d (%s)", rec.Code, rec.Body.String())
	}
	review, found, err := st.AccountReview("testschool", "generic")
	if err != nil || !found || review.Note != "No school person upstream" {
		t.Fatalf("review not persisted: %+v %v %v", review, found, err)
	}
	rec = adminRequest(t, p, "bob", http.MethodPost, "/admin/users/clear-review", `{"users":["generic"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear-review status = %d (%s)", rec.Code, rec.Body.String())
	}
	if _, found, _ := st.AccountReview("testschool", "generic"); found {
		t.Fatal("review was not cleared")
	}
}
