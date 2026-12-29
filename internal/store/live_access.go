package store

import "encoding/json"

// LiveAccessResult records the outcome of an explicit live check against the
// account's own upstream school. Unlike saved enrolment metadata, these fields
// only contain what a real login and timetable read observed.
type LiveAccessResult struct {
	CredentialStatus    string `json:"credentialStatus,omitempty"` // valid | bad_credentials | inconclusive | no_credential
	CredentialCheckedAt string `json:"credentialCheckedAt,omitempty"`
	PersonalStatus      string `json:"personalStatus,omitempty"` // observed_nonempty | empty_in_window | upstream_access_denied | ...
	PersonalPeriods     int    `json:"personalPeriods,omitempty"`
	PersonalCheckedAt   string `json:"personalCheckedAt,omitempty"`
	RoomsStatus         string `json:"roomsStatus,omitempty"`
	RoomsPeriods        int    `json:"roomsPeriods,omitempty"`
	TeachersStatus      string `json:"teachersStatus,omitempty"`
	TeachersPeriods     int    `json:"teachersPeriods,omitempty"`
	ViewsCheckedAt      string `json:"viewsCheckedAt,omitempty"`
}

func (s *Store) LiveAccessResult(school, user string) (LiveAccessResult, bool, error) {
	var out LiveAccessResult
	raw, found, err := s.GetSetting(controlKey("live-access", school, norm(user)))
	if err != nil || !found {
		return out, found, err
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return LiveAccessResult{}, false, err
	}
	return out, true, nil
}

func (s *Store) SaveLiveAccessResult(school, user string, result LiveAccessResult) error {
	encoded, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return s.SetSetting(controlKey("live-access", school, norm(user)), string(encoded))
}
