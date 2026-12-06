package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"untis-proxy/internal/access"
	"untis-proxy/internal/store"
)

func TestGroupCombinationPreview(t *testing.T) {
	p, st := newTestProxy(t)
	makeGroup := func(school, name string, rules map[string]int) int64 {
		t.Helper()
		id, err := st.SavePermissionGroup(0, school, name, "", rules, "")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	ntfy, webhook := string(access.CapNotifyNtfyCreate), string(access.CapNotifyWebhookCreate)
	allow := makeGroup("", "Notify", map[string]int{ntfy: 1, webhook: 1})
	block := makeGroup("testschool", "Block ntfy", map[string]int{ntfy: -1})
	foreign := makeGroup("other-school", "Foreign", nil)
	const endpoint = "/admin/access/group-combination"
	request := func(first, second int64) *httptest.ResponseRecorder {
		return adminRequest(t, p, "bob", http.MethodPost, endpoint,
			fmt.Sprintf(`{"school":"testschool","groupIds":[%d,%d]}`, first, second))
	}
	for _, pair := range [][2]int64{{allow, block}, {block, allow}} {
		w := request(pair[0], pair[1])
		var got store.PermissionGroupCombination
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil ||
			len(got.Grants) != 2 || got.Grants[ntfy] != -1 || got.Grants[webhook] != 1 ||
			len(got.Conflicts) != 1 || got.Conflicts[0] != ntfy {
			t.Fatalf("unexpected combination: HTTP %d %s", w.Code, w.Body.String())
		}
	}
	for _, second := range []int64{allow, foreign, -1} {
		if w := request(allow, second); w.Code != http.StatusBadRequest {
			t.Fatalf("accepted invalid combination: HTTP %d %s", w.Code, w.Body.String())
		}
	}
	_, grants, err := st.GetCapGroup(allow)
	if err != nil || len(grants) != 2 || grants[0].Effect != 1 || grants[1].Effect != 1 {
		t.Fatalf("preview changed a source group: %v %v", grants, err)
	}
}

func TestGroupEditorRejectsUnknownCapability(t *testing.T) {
	p, _ := newTestProxy(t)
	rec := adminRequest(t, p, "bob", http.MethodPost, "/admin/access/group-editor", `{"school":"testschool","name":"Broken","grants":{"made.up":1}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
}

func TestNtfyCreateAndManagementAreIndependent(t *testing.T) {
	p, st := newTestProxy(t)
	u := &store.User{Username: "student", School: "testschool", PersonType: 5, PersonID: 7, ClassID: 5000}
	if err := st.UpsertUser(u); err != nil {
		t.Fatal(err)
	}
	id, err := st.SavePermissionGroup(0, "testschool", "Create only", "", map[string]int{string(access.CapNotifyNtfyCreate): 1, string(access.CapNotifyNtfyManageOwn): -1}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = st.AssignUserCapGroup("testschool", u.Username, id); err != nil {
		t.Fatal(err)
	}
	request := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/ntfy", strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: "JSESSIONID", Value: p.sessions.New(u.Username, u.ClassID).ID})
		rec := httptest.NewRecorder()
		p.handleSubsNtfy(rec, req)
		return rec
	}
	if rec := request(http.MethodPost, `{"classId":5000,"topic":"class-news"}`); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"error"`) {
		t.Fatalf("create failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := request(http.MethodGet, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("management should be blocked: %d %s", rec.Code, rec.Body.String())
	}
}
