package proxy

import (
	"net/http"
	"strings"
	"time"
)

func (p *Proxy) adminTimetableTools(w http.ResponseWriter, r *http.Request) {
	school := strings.TrimSpace(r.URL.Query().Get("school"))
	if school == "" {
		school = p.opts.School
	}
	info, err := p.store.SchoolInfo(school)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not load school")
		return
	}
	if school == "" || (info == nil && school != p.opts.School) {
		writeJSONError(w, http.StatusNotFound, "unknown school")
		return
	}
	if r.Method == http.MethodPost && info != nil && info.Blocked {
		p.forbidden(w)
		return
	}
	st := p.stateFor(school)
	switch r.Method {
	case http.MethodGet:
		notifications, err := p.store.NotificationTiming(school, time.Now().Add(-24*time.Hour))
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "could not load notification timing")
			return
		}
		st.pollMu.Lock()
		poll := map[string]any{
			"attempts": st.pollRuns, "changes": st.pollChanges, "failures": st.pollFails,
			"lastAttemptAt": st.lastPoll, "lastSuccessAt": st.lastPollOK,
			"running": st.pollRunning.Load(),
		}
		st.pollMu.Unlock()
		p.writeJSON(w, map[string]any{
			"school": school, "blocked": info != nil && info.Blocked, "poll": poll, "notifications": notifications,
			"recon": p.reconProgress(school), "reconRunning": st.reconRunning.Load(), "elements": st.recon.counts(),
		})
	case http.MethodPost:
		var req struct {
			Action string `json:"action"`
		}
		if err := decodeJSONBody(r, &req); err != nil {
			badRequest(w, "choose a timetable action")
			return
		}
		switch req.Action {
		case "poll":
			if !st.pollRunning.CompareAndSwap(false, true) {
				writeJSONError(w, http.StatusConflict, "a timetable poll is already running")
				return
			}
			go p.runSchoolPoll(st)
		case "recon", "rebuild":
			start, end := schoolYearRange(time.Now())
			if !p.startSchoolRecon(school, start, end, req.Action == "rebuild") {
				writeJSONError(w, http.StatusConflict, "a reconstruction scan is already running")
				return
			}
		default:
			badRequest(w, "unknown timetable action")
			return
		}
		p.audit(r, school, "timetable."+req.Action, school, "")
		p.writeJSON(w, map[string]any{"started": true, "school": school})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
