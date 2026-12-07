package proxy

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestTimetableToolsShowStatsAndRejectDuplicateJobs(t *testing.T) {
	p, st := newTestProxy(t)
	const school = "testschool"
	const path = "/admin/timetable-tools?school=" + school
	if err := st.EnqueueOutbox(school, 1, 1, "ntfy", 1, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	rows, err := st.DueOutbox(time.Now(), 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("queued outbox: %v %v", rows, err)
	}
	if claimed, err := st.ClaimOutbox(rows[0].ID); err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	if err := st.FinishOutbox(rows[0].ID); err != nil {
		t.Fatal(err)
	}
	state := p.stateFor(school)
	state.pollRunning.Store(true)
	state.reconRunning.Store(true)
	w := adminRequest(t, p, "bob", http.MethodGet, path, "")
	var got struct {
		Poll          struct{ Running bool }
		ReconRunning  bool
		Notifications struct {
			Queued, Sent int
			MeanSeconds  *float64
		}
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil ||
		!got.Poll.Running || !got.ReconRunning || got.Notifications.Queued != 1 ||
		got.Notifications.Sent != 1 || got.Notifications.MeanSeconds == nil {
		t.Fatalf("unexpected statistics: HTTP %d %s", w.Code, w.Body)
	}
	for _, action := range []string{"poll", "recon", "rebuild"} {
		w := adminRequest(t, p, "bob", http.MethodPost, path, `{"action":"`+action+`"}`)
		if w.Code != http.StatusConflict {
			t.Fatalf("duplicate %s: HTTP %d %s", action, w.Code, w.Body)
		}
	}
}
