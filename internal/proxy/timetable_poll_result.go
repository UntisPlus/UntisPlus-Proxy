package proxy

import (
	"encoding/json"
	"net/http"
	"time"
)

type timetablePollFailure string

const (
	pollUnavailable     timetablePollFailure = "upstream_unavailable"
	pollAuthFailed      timetablePollFailure = "upstream_auth_failed"
	pollAccessDenied    timetablePollFailure = "upstream_access_denied"
	pollRejected        timetablePollFailure = "upstream_rejected"
	pollInvalidResponse timetablePollFailure = "invalid_upstream_response"
	pollStoreFailed     timetablePollFailure = "internal_error"
)

func (f timetablePollFailure) Error() string { return string(f) }

type classPollResult struct {
	checkedAt time.Time
	failure   timetablePollFailure
}

func (s *schoolState) recordClassPoll(classID int64, failure timetablePollFailure) {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	if s.classPolls == nil {
		s.classPolls = make(map[int64]classPollResult)
	}
	s.classPolls[classID] = classPollResult{checkedAt: time.Now(), failure: failure}
}

func (s *schoolState) classPoll(classID int64) classPollResult {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	return s.classPolls[classID]
}

// Only an explicit array represents a successful timetable, including [].
// A response without the expected payload must leave the saved snapshot intact.
func decodeClassTimetable(status int, body []byte) ([]map[string]any, error) {
	switch {
	case status == http.StatusUnauthorized:
		return nil, pollAuthFailed
	case status == http.StatusForbidden:
		return nil, pollAccessDenied
	case status == http.StatusTooManyRequests || status >= 500:
		return nil, pollUnavailable
	case status != http.StatusOK:
		return nil, pollRejected
	}
	var response struct {
		Error  *struct{ Code int }
		Result struct {
			Timetable struct{ Periods []map[string]any }
		}
	}
	if json.Unmarshal(body, &response) != nil {
		return nil, pollInvalidResponse
	}
	if response.Error != nil {
		switch response.Error.Code {
		case -8504, -8520:
			return nil, pollAuthFailed
		case -8509:
			return nil, pollAccessDenied
		default:
			return nil, pollRejected
		}
	}
	periods := response.Result.Timetable.Periods
	if periods == nil {
		return nil, pollInvalidResponse
	}
	for _, period := range periods {
		id, _ := jsonID(period["id"])
		start, _ := period["startDateTime"].(string)
		if id <= 0 || len(start) < len(time.DateOnly) {
			return nil, pollInvalidResponse
		}
		if _, ok := parseYMD(start[:len(time.DateOnly)]); !ok {
			return nil, pollInvalidResponse
		}
	}
	return periods, nil
}
