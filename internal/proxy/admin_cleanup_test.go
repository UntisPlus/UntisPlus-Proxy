package proxy

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"untis-proxy/internal/store"
)

func TestAdminClearUserDataAndRepairIncomplete(t *testing.T) {
	p, st := newTestProxy(t)
	const messy = "messy-user"
	if err := st.UpsertUser(&store.User{
		Username: messy, School: "testschool", Admin: true, Method: "key",
		Password: "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP",
		PersonID: 7, PersonType: 5, ClassID: 5000, ClassName: "10a",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertSecret(messy, "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPerm(messy, store.FeatureRecon, true); err != nil {
		t.Fatal(err)
	}
	s := p.sessions.New(messy, 5000)
	if err := st.SaveSession(s.ID, messy, 5000, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddWebhook(&store.Webhook{School: "testschool", URL: "https://example.invalid/hook", CreatedBy: messy}); err != nil {
		t.Fatal(err)
	}

	rec := adminRequest(t, p, "bob", http.MethodPost, "/admin/users/"+messy+"/clear", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("clear status = %d, body %s", rec.Code, rec.Body.String())
	}
	var cleared map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &cleared); err != nil || cleared["cleared"] != true {
		t.Fatalf("clear response = %s (%v)", rec.Body.String(), err)
	}
	u, err := st.GetUser(messy)
	if err != nil || u == nil {
		t.Fatalf("clear removed the account: %v %v", u, err)
	}
	if !u.Admin || u.Password != "" || u.PersonID != 0 || u.ClassID != 0 {
		t.Fatalf("clear left stale account state: %+v", u)
	}
	if p.sessions.Get(s.ID) != nil {
		t.Fatal("clear did not revoke the user's session")
	}
	if key, _, _ := st.GetCredential(messy); key != "" {
		t.Fatal("clear did not remove the stored credential")
	}

	// An incomplete account with an identity but no reusable credential is
	// repaired in bulk; complete accounts are left alone.
	if err := st.UpsertUser(&store.User{Username: "broken", School: "testschool", PersonType: 5, PersonID: 8, ClassID: 5001}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPerm("broken", store.FeatureRecon, true); err != nil {
		t.Fatal(err)
	}
	brokenSession := p.sessions.New("broken", 5001)
	if err := st.SaveSession(brokenSession.ID, "broken", 5001, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUser(&store.User{Username: "healthy", School: "testschool", Password: "key", Method: "key", PersonID: 9, ClassID: 5002}); err != nil {
		t.Fatal(err)
	}
	rec = adminRequest(t, p, "bob", http.MethodPost, "/admin/users/repair-incomplete", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("repair status = %d, body %s", rec.Code, rec.Body.String())
	}
	var repaired struct {
		Repaired []string `json:"repaired"`
		Count    int      `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &repaired); err != nil {
		t.Fatalf("bad repair response: %v (%s)", err, rec.Body.String())
	}
	if repaired.Count != 1 || len(repaired.Repaired) != 1 || repaired.Repaired[0] != "broken" {
		t.Fatalf("repair response = %+v, want [broken]", repaired)
	}
	if b, _ := st.GetUser("broken"); b == nil || b.PersonID != 8 || b.PersonType != 5 || b.ClassID != 0 {
		t.Fatalf("broken account was not repaired cleanly: %+v", b)
	}
	if allowed, err := st.HasPerm("broken", store.FeatureRecon); err != nil || !allowed {
		t.Fatalf("repair wiped the user's permissions: %v %v", allowed, err)
	}
	if p.sessions.Get(brokenSession.ID) != nil {
		t.Fatal("repair did not revoke the incomplete account's session")
	}
	if h, _ := st.GetUser("healthy"); h == nil || h.Password != "key" || h.ClassID != 5002 {
		t.Fatalf("healthy account was disturbed: %+v", h)
	}
	if list, err := st.IncompleteAccounts(); err != nil || len(list) != 0 {
		t.Fatalf("IncompleteAccounts after repair = %v (%v)", list, err)
	}

	// Non-admins cannot invoke either cleanup route.
	rec = adminRequest(t, p, "healthy", http.MethodPost, "/admin/users/"+messy+"/clear", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin clear status = %d, want 403", rec.Code)
	}
	rec = adminRequest(t, p, "healthy", http.MethodPost, "/admin/users/repair-incomplete", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin repair status = %d, want 403", rec.Code)
	}
}
