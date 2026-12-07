package proxy

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	timetableChangesV1Path = "/api/v1/timetable/changes"
	openAPIV1Path          = "/api/openapi/v1.json"
)

//go:embed static/openapi-v1.json
var openAPIV1 []byte

func serveOpenAPIV1(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(openAPIV1)
}

type apiProblem struct {
	Code    string `json:"code"`
	Message string `json:"error"`
}

func writeAPIProblem(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(apiProblem{Code: code, Message: message})
}

func queryInteger(q url.Values, key string, min int64) (*int64, bool) {
	values, present := q[key]
	if !present {
		return nil, true
	}
	if len(values) != 1 {
		return nil, false
	}
	v, err := strconv.ParseInt(values[0], 10, 64)
	return &v, err == nil && v >= min
}

func (p *Proxy) handleTimetableChangesV1(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u, err := p.sessionAccount(r)
	if err != nil {
		writeAPIProblem(w, http.StatusInternalServerError, "internal_error", "Could not verify the session.")
		return
	}
	school := p.requestSchool(r)
	if u != nil && r.URL.Query().Get("school") == "" {
		school = p.userSchool(u, p.opts.School)
	}
	if u == nil {
		u = p.anonymousSessionUser(r, school)
		if u == nil {
			writeAPIProblem(w, http.StatusUnauthorized, "authentication_required", "Sign in to the proxy before requesting timetable changes.")
			return
		}
	}
	if !p.schoolAdmitted(school) {
		writeAPIProblem(w, http.StatusForbidden, "school_not_allowed", "The proxy does not allow this school.")
		return
	}
	if u.Username != "#anonymous#" && (p.userSchool(u, p.opts.School) != school || !p.store.UserAdmissionAllowed(school, u)) {
		writeAPIProblem(w, http.StatusForbidden, "permission_denied", "The proxy does not allow this account to access timetable changes.")
		return
	}
	if !p.store.FeatureEnabled(school, "changes") {
		writeAPIProblem(w, http.StatusForbidden, "feature_disabled", "Timetable change tracking is disabled.")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	class, classOK := queryInteger(q, "classId", 1)
	since, sinceOK := queryInteger(q, "since", 0)
	sinceEvents, eventsOK := queryInteger(q, "sinceEvents", 0)
	if err != nil || len(q["school"]) > 1 || !classOK || !sinceOK || !eventsOK {
		writeAPIProblem(w, http.StatusBadRequest, "invalid_query", "Supply a positive classId and non-negative version numbers, with one value per parameter.")
		return
	}
	classID := u.ClassID
	if class != nil {
		classID = *class
	}
	if classID <= 0 || !p.canWatchChangesTarget(u, school, "CLASS", classID, false) {
		writeAPIProblem(w, http.StatusForbidden, "permission_denied", "This account cannot view changes for the requested class.")
		return
	}
	poll := p.stateFor(school).classPoll(classID)
	switch poll.failure {
	case pollAuthFailed:
		writeAPIProblem(w, http.StatusBadGateway, string(poll.failure), "WebUntis rejected the timetable source credentials.")
	case pollAccessDenied:
		writeAPIProblem(w, http.StatusBadGateway, string(poll.failure), "WebUntis denied timetable access for the configured source account.")
	case pollRejected:
		writeAPIProblem(w, http.StatusBadGateway, string(poll.failure), "WebUntis rejected the timetable request.")
	case pollInvalidResponse:
		writeAPIProblem(w, http.StatusBadGateway, string(poll.failure), "WebUntis returned an invalid timetable payload.")
	case pollStoreFailed:
		writeAPIProblem(w, http.StatusInternalServerError, string(poll.failure), "Could not record timetable changes.")
	case pollUnavailable:
		writeAPIProblem(w, http.StatusServiceUnavailable, string(poll.failure), "The proxy could not refresh the timetable from WebUntis.")
	default:
		if poll.checkedAt.IsZero() {
			writeAPIProblem(w, http.StatusServiceUnavailable, "timetable_not_ready", "Waiting for the first successful timetable poll.")
			return
		}
		if time.Since(poll.checkedAt) > healthPollStaleAfter {
			writeAPIProblem(w, http.StatusServiceUnavailable, "timetable_stale", "The timetable has not been refreshed recently.")
			return
		}
		p.writeTimetableChanges(w, school, classID, u.Username, changeVersions{since, sinceEvents})
	}
}
