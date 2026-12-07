package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"untis-proxy/internal/store"
)

var errNoPersonalChange = errors.New("no verified personal timetable changes")

// Personal notifications use the class poll as a change signal. Verify which
// changed periods belong to the student's own upstream timetable before
// exposing any lesson details. In particular, a class can contain several
// parallel elective groups which appear only on some students' timetables.
func (p *Proxy) personalChangeRows(school string, u *store.User, rows []store.PeriodRow) ([]store.PeriodRow, error) {
	filtered := make([]store.PeriodRow, 0, len(rows))
	if u == nil || u.PersonType != 5 || u.PersonID <= 0 {
		return filtered, nil
	}
	dates := make(map[string]struct{})
	for _, row := range rows {
		if len(row.Start) < 10 || row.PeriodID <= 0 {
			continue
		}
		date := row.Start[:10]
		if _, ok := parseYMD(date); ok {
			dates[date] = struct{}{}
		}
	}
	if len(dates) == 0 {
		return filtered, nil
	}

	oldest := time.Now().Add(-p.opts.TTL)
	if change := p.stateFor(school).timetableChangedAt(u.ClassID); change.After(oldest) {
		oldest = change
	}
	current := make(map[int64]map[string]any)
	previous := make(map[int64]map[string]any)
	var from, to string
	for date := range dates {
		periods, fresh := p.ownStudentDays.lookup(school, u.PersonID, date, date, oldest)
		if fresh {
			indexPersonalPeriods(current, periods)
			continue
		}
		cached, _ := p.ownStudentDays.lookup(school, u.PersonID, date, date, time.Time{})
		indexPersonalPeriods(previous, cached)
		if from == "" || date < from {
			from = date
		}
		if date > to {
			to = date
		}
	}
	if from != "" {
		if u.Password == "" {
			key, password, err := p.store.SchoolCredential(school, u.Username)
			if err != nil {
				return nil, err
			}
			if key == "" && password == "" {
				return filtered, nil
			}
			account := *u
			account.Method, account.Password = "key", key
			if key == "" {
				account.Method, account.Password = "password", password
			}
			u = &account
		}
		if from == to {
			// The upstream mobile endpoint can reject a single-day range.
			end, _ := parseYMD(to)
			to = end.AddDate(0, 0, 1).Format(time.DateOnly)
		}
		chunks, err := chunkDates(from, to)
		if err != nil {
			return nil, err
		}
		for _, chunk := range chunks {
			periods, err := p.fetchStudentChunk(school, u, u.PersonID, chunk[0], chunk[1])
			if err != nil {
				return nil, fmt.Errorf("could not verify the student's timetable for %s to %s", chunk[0], chunk[1])
			}
			indexPersonalPeriods(current, periods)
		}
	}

	md := p.masterData(school)
	for _, row := range rows {
		period := current[row.PeriodID]
		if row.Kind == "REMOVED" {
			// A removed class period may still be on this student's schedule.
			// If upstream dropped it entirely, prior personal data is required.
			if period == nil {
				period = previous[row.PeriodID]
			} else if !personalPeriodCancelled(period) {
				continue
			}
		}
		if period == nil {
			continue
		}
		personal := periodRow(period, md)
		if personal.Start != "" {
			personal.Kind, personal.ModVer = row.Kind, row.ModVer
			filtered = append(filtered, personal)
		}
	}
	return filtered, nil
}

func indexPersonalPeriods(byID map[int64]map[string]any, periods []map[string]any) {
	for _, period := range periods {
		if id, ok := jsonID(period["id"]); ok && id > 0 {
			byID[id] = period
		}
	}
}

func personalPeriodCancelled(period map[string]any) bool {
	flags, _ := period["is"].([]any)
	for _, flag := range flags {
		if name, ok := flag.(string); ok && strings.EqualFold(name, "cancelled") {
			return true
		}
	}
	code, _ := period["code"].(string)
	return strings.EqualFold(code, "cancelled")
}

// studentOutboxPayload also scopes deliveries queued by previous versions.
// Rebuild the digest from the verified rows so the alert text and webhook body
// describe the same personal lessons.
func (p *Proxy) studentOutboxPayload(row store.OutboxRow, personID int64) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		return nil, err
	}
	var rows []store.PeriodRow
	if err := json.Unmarshal(payload["changes"], &rows); err != nil {
		return nil, err
	}
	u, err := p.store.StudentByPersonID(row.School, personID)
	if err != nil {
		return nil, err
	}
	if u == nil || u.ClassID != row.ClassID {
		return nil, errNoPersonalChange
	}
	var targetType string
	var targetID int64
	_ = json.Unmarshal(payload["elementType"], &targetType)
	_ = json.Unmarshal(payload["elementId"], &targetID)
	if targetType == "STUDENT" && targetID == personID {
		return row.Payload, nil
	}
	rows, err = p.personalChangeRows(row.School, u, rows)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errNoPersonalChange
	}
	digest := p.buildDigest(row.School, row.ClassID, nil, rows)
	payload["changes"], _ = json.Marshal(rows)
	payload["digest"], _ = json.Marshal(digest)
	payload["summary"], _ = json.Marshal(digest.Summary)
	payload["elementType"] = json.RawMessage(`"STUDENT"`)
	payload["elementId"], _ = json.Marshal(personID)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	// Keep the verified content in delivery history and across retries.
	if err := p.store.SetClaimedOutboxPayload(row.ID, body); err != nil {
		return nil, err
	}
	return body, nil
}
