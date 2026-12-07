package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"untis-proxy/internal/access"
)

func TestAdminIPAllowlistUsesTrustedChainAndLiveDatabasePolicy(t *testing.T) {
	p, st := newTestProxy(t)
	if err := p.SetTrustedProxies("10.0.0.0/24"); err != nil {
		t.Fatal(err)
	}
	handler := p.Handler()
	adminSession := p.sessions.New("bob", 0)
	request := func(method, path, peer string, chain ...string) int {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.RemoteAddr = peer
		if path == "/admin/status" || path == "/api/admin/events" {
			r.AddCookie(&http.Cookie{Name: "JSESSIONID", Value: adminSession.ID})
		}
		for _, line := range chain {
			r.Header.Add("X-Forwarded-For", line)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	const login = "/admin/login"
	const untrusted = "198.51.100.15:8080"
	const trusted = "10.0.0.5:8080"
	if got := request("GET", login, untrusted); got != http.StatusOK {
		t.Fatalf("default policy gave %d", got)
	}
	if _, err := st.SetAdminIPAllowlist("192.0.2.8,10.0.0.0/24"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		peer  string
		chain []string
		want  int
	}{
		{"192.0.2.8:8080", nil, http.StatusOK},
		{untrusted, []string{"192.0.2.8"}, http.StatusForbidden},
		{trusted, []string{"192.0.2.8, 10.0.0.6"}, http.StatusOK},
		{trusted, []string{"192.0.2.8", "198.51.100.15, 10.0.0.6"}, http.StatusForbidden},
		{trusted, []string{"192.0.2.8, invalid"}, http.StatusForbidden},
		{trusted, []string{"10.0.0.6"}, http.StatusForbidden},
		{trusted, nil, http.StatusForbidden},
	} {
		if got := request("GET", login, tc.peer, tc.chain...); got != tc.want {
			t.Errorf("%s with %v gave %d, want %d", tc.peer, tc.chain, got, tc.want)
		}
	}
	for _, path := range []string{"/admin", "/admin/status", "/api/admin/events"} {
		if got := request("GET", path, untrusted); got != http.StatusForbidden {
			t.Errorf("%s gave %d", path, got)
		}
	}
	if got := request("GET", "/admin/status", "192.0.2.8:8080"); got != http.StatusOK {
		t.Fatalf("allowed admin session gave %d", got)
	}
	if _, err := st.SetAdminIPAllowlist("all,192.0.2.8"); err == nil {
		t.Fatal("accepted an invalid policy update")
	}
	if got := request("GET", login, untrusted); got != http.StatusForbidden {
		t.Fatalf("invalid update changed the active policy: %d", got)
	}
	if got := request("GET", "/status", untrusted); got != http.StatusOK {
		t.Fatalf("public endpoint gave %d", got)
	}
	all, err := access.ParseIPAllowlist("all")
	if err != nil {
		t.Fatal(err)
	}
	p.opts.AdminIPAllowlist = &all
	if got := request("GET", login, untrusted); got != http.StatusOK {
		t.Fatalf("startup override did not take precedence: %d", got)
	}
}
