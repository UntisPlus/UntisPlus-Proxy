package proxy

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"untis-proxy/internal/store"
)

func TestSchoolBoundTimetableAndSubscriptions(t *testing.T) {
	p, st := newTestProxy(t)
	seedClassOwner(t, st, "student", 7, 5000)
	if err := st.UpsertSchool("other-school"); err != nil {
		t.Fatal(err)
	}
	session := p.sessions.New("student", 0)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/timetable/changes?school=other-school", ""},
		{http.MethodGet, "/api/timetable/stream?school=other-school&classId=5000", ""},
		{http.MethodGet, "/api/webhooks?school=other-school", ""},
		{http.MethodGet, "/api/ntfy?school=other-school", ""},
		{http.MethodGet, "/api/calendar/options?school=other-school", ""},
		{http.MethodPost, "/api/calendar/token", `{"school":"other-school","classId":5000}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)).WithContext(ctx)
			req.AddCookie(&http.Cookie{Name: "JSESSIONID", Value: session.ID})
			w := httptest.NewRecorder()
			p.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("%s %s returned HTTP %d", tc.method, tc.path, w.Code)
			}
		})
	}
	if p.calendarTokenAuthorized(&store.ClassToken{School: "other-school", CreatedBy: "student", ElementType: "CLASS", ElementID: 5000}) {
		t.Fatal("foreign-school calendar token retained access")
	}
}

func TestTimetableStreamStopsAfterSessionRevocation(t *testing.T) {
	p, st := newTestProxy(t)
	seedClassOwner(t, st, "student", 7, 5000)
	session := p.sessions.New("student", 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/timetable/stream?classId=5000", nil).WithContext(ctx)
	req.AddCookie(&http.Cookie{Name: "JSESSIONID", Value: session.ID})
	w := newLockedWriter()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Handler().ServeHTTP(w, req)
	}()
	if got := waitForBytes(t, w, []byte("event: snapshot")); !bytes.Contains(got, []byte("event: snapshot")) {
		t.Fatalf("missing snapshot: %s", got)
	}
	p.sessions.Delete(session.ID)
	p.hub.publish("testschool", 5000, notifyMsg{School: "testschool", ClassID: 5000, Version: 1})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("revoked session kept streaming")
	}
	if bytes.Contains(w.Bytes(), []byte("event: change")) {
		t.Fatal("the stream delivered a change after the session was revoked")
	}
}
