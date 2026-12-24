package proxy

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestAdminUsersLastLoginAndLastPull(t *testing.T) {
	p, st := newTestProxy(t)
	if err := st.SetDefaultSchool("testschool"); err != nil {
		t.Fatal(err)
	}
	owner := storeUserSample()
	if err := st.UpsertUser(owner); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertSecret(owner.Username, "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"); err != nil {
		t.Fatal(err)
	}
	if err := st.Touch(owner.Username); err != nil {
		t.Fatal(err)
	}

	// A credential-backed upstream pull stamps last_pull without changing last_seen.
	firstSeen, err := st.GetUser(owner.Username)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.rewriteAuthForOwner("testschool", []byte(`{"params":[{"id":5000,"type":"CLASS"}]}`), owner); err != nil {
		t.Fatalf("rewrite key owner: %v", err)
	}
	pulls, err := st.LastPulls()
	if err != nil || pulls[owner.Username] <= 0 {
		t.Fatalf("LastPulls = %v (%v), want a positive timestamp", pulls, err)
	}
	after, err := st.GetUser(owner.Username)
	if err != nil || !after.LastSeen.Equal(firstSeen.LastSeen) {
		t.Fatalf("pull changed last_seen: %v -> %v (%v)", firstSeen.LastSeen, after.LastSeen, err)
	}

	rec := adminRequest(t, p, "bob", http.MethodGet, "/admin/users", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("users status = %d, body %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Users []map[string]any `json:"users"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, u := range payload.Users {
		if u["username"] != owner.Username {
			continue
		}
		found = true
		if ts, ok := u["lastSeen"].(float64); !ok || int64(ts) <= 0 {
			t.Fatalf("lastSeen missing in /admin/users: %v", u["lastSeen"])
		}
		if ts, ok := u["lastPull"].(float64); !ok || int64(ts) != pulls[owner.Username] {
			t.Fatalf("lastPull = %v, want %d", u["lastPull"], pulls[owner.Username])
		}
	}
	if !found {
		t.Fatalf("owner %s missing from /admin/users", owner.Username)
	}

	// Clearing data resets both activity timestamps.
	rec = adminRequest(t, p, "bob", http.MethodPost, "/admin/users/"+owner.Username+"/clear", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("clear status = %d, body %s", rec.Code, rec.Body.String())
	}
	pulls, err = st.LastPulls()
	if err != nil || pulls[owner.Username] != 0 {
		t.Fatalf("LastPulls after clear = %v (%v), want 0", pulls, err)
	}
	u, err := st.GetUser(owner.Username)
	if err != nil || u == nil || u.LastSeen.Unix() != 0 {
		t.Fatalf("last_seen after clear = %+v (%v), want 0", u, err)
	}
}
