package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"untis-proxy/internal/store"
	"untis-proxy/internal/untis"
)

const liveAccessWorkers = 4

type liveCredentialOutcome struct {
	cookie string
	status string // valid | bad_credentials | inconclusive | no_credential
}

// liveLogin replays an account's own saved credential against its saved school.
// It is shared by the dead-login cleanup and the live access check so both
// agree on whether a credential is actually usable right now.
func (p *Proxy) liveLogin(u *store.User) liveCredentialOutcome {
	secret, password, err := p.store.GetCredential(u.Username)
	if err != nil {
		return liveCredentialOutcome{status: "inconclusive"}
	}
	if u.Method == "key" && secret == "" {
		secret = u.Password
	}
	if u.Method == "password" && password == "" {
		password = u.Password
	}
	school := p.userSchool(u, p.opts.School)
	if school == "" || (u.Method == "key" && secret == "") || (u.Method == "password" && password == "") || (u.Method != "key" && u.Method != "password") {
		return liveCredentialOutcome{status: "no_credential"}
	}
	var cookie string
	if u.Method == "key" {
		cookie, _, err = p.untis.KeyLogin(school, u.Username, untis.TOTP(secret), time.Now().UnixMilli(), nil)
	} else {
		cookie, _, err = p.untis.PasswordLogin(school, u.Username, password, "UntisPlus live access check")
	}
	if err == nil && cookie != "" {
		return liveCredentialOutcome{cookie: cookie, status: "valid"}
	}
	var upstreamErr *untis.UpstreamError
	if errors.As(err, &upstreamErr) && upstreamErr.Code == -8504 {
		return liveCredentialOutcome{status: "bad_credentials"}
	}
	if errors.Is(err, untis.ErrBadCreds) {
		return liveCredentialOutcome{status: "bad_credentials"}
	}
	return liveCredentialOutcome{status: "inconclusive"}
}

func isGuardianInfo(info *untis.PersonInfo) bool {
	if info == nil || info.PersonID <= 0 || len(info.LinkedPersons) == 0 {
		return false
	}
	for _, person := range info.LinkedPersons {
		if person.ID == info.PersonID || person.Type != 5 {
			return false
		}
	}
	return true
}

func livePersonalTarget(info *untis.PersonInfo) (int64, string) {
	if info == nil || info.PersonID <= 0 {
		return 0, ""
	}
	if isGuardianInfo(info) {
		for _, person := range info.LinkedPersons {
			if person.Type == 5 && person.ID > 0 {
				return person.ID, "STUDENT"
			}
		}
	}
	kind := "STUDENT"
	if info.PersonType == 1 || info.PersonType == 2 {
		kind = "TEACHER"
	}
	return info.PersonID, kind
}

// schoolProbeElements picks one known room and one known teacher ID so a live
// check can ask upstream whether this account can open those timetable views.
func (p *Proxy) schoolProbeElements(school string) (int64, int64) {
	candidates := map[string]map[int64]bool{"ROOM": {}, "TEACHER": {}}
	if elems, err := p.store.LoadReconElements(school); err == nil {
		for _, kind := range []string{"ROOM", "TEACHER"} {
			for _, id := range elems[kind] {
				if id > 0 {
					candidates[kind][id] = true
				}
			}
		}
	}
	if names, err := p.store.ListElementsWithNames(school); err == nil {
		for _, kind := range []string{"ROOM", "TEACHER"} {
			for id := range names[kind] {
				if id > 0 {
					candidates[kind][id] = true
				}
			}
		}
	}
	pick := func(kind string) int64 {
		ids := make([]int64, 0, len(candidates[kind]))
		for id := range candidates[kind] {
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			return 0
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		return ids[0]
	}
	return pick("ROOM"), pick("TEACHER")
}

func (p *Proxy) liveTimetableProbe(school string, u *store.User, cookie string, id int64, kind, from, to string) (string, int) {
	secret, password, _ := p.store.GetCredential(u.Username)
	owner := *u
	switch {
	case secret != "":
		owner.Method = "key"
		owner.Password = secret
	case password != "":
		owner.Method = "password"
		owner.Password = password
	case u.Method == "key":
		owner.Password = u.Password
	case u.Method == "password":
		owner.Password = u.Password
	}
	body, err := json.Marshal(map[string]any{
		"id": "live-access", "method": "getTimetable2017", "jsonrpc": "2.0",
		"params": []any{map[string]any{
			"id": id, "type": kind, "startDate": from, "endDate": to,
			"auth": map[string]any{},
		}},
	})
	if err != nil {
		return "inconclusive", 0
	}
	if rewritten, rewriteErr := p.rewriteAuthForOwner(school, body, &owner); rewriteErr == nil {
		body = rewritten
	}
	data, status, _, err := p.untis.RawIntern(school, cookie, "getTimetable2017", body)
	if err != nil {
		return string(pollUnavailable), 0
	}
	periods, decodeErr := decodeClassTimetable(status, data)
	if decodeErr != nil {
		if failure, ok := decodeErr.(timetablePollFailure); ok {
			return string(failure), 0
		}
		return string(pollRejected), 0
	}
	if len(periods) > 0 {
		return "observed_nonempty", len(periods)
	}
	return "empty_in_window", 0
}

// liveCheckUser runs every live check for one account: credential replay,
// personal timetable read, and room/teacher timetable reads.
func (p *Proxy) liveCheckUser(u *store.User, roomID, teacherID int64, from, to string) store.LiveAccessResult {
	school := p.userSchool(u, p.opts.School)
	now := time.Now().UTC().Format(time.RFC3339)
	result := store.LiveAccessResult{}
	credential := p.liveLogin(u)
	result.CredentialStatus = credential.status
	result.CredentialCheckedAt = now
	if credential.status != "valid" {
		switch credential.status {
		case "bad_credentials":
			result.PersonalStatus = "upstream_auth_failed"
			result.RoomsStatus = "upstream_auth_failed"
			result.TeachersStatus = "upstream_auth_failed"
		case "no_credential":
			result.PersonalStatus = "no_credential"
			result.RoomsStatus = "no_credential"
			result.TeachersStatus = "no_credential"
		default:
			result.PersonalStatus = "inconclusive"
			result.RoomsStatus = "inconclusive"
			result.TeachersStatus = "inconclusive"
		}
		result.ViewsCheckedAt = now
		return result
	}
	defer p.untis.Logout(school, credential.cookie)

	info, infoErr := p.untis.PersonInfo(school, credential.cookie)
	if id, kind := livePersonalTarget(info); id > 0 && infoErr == nil && info != nil {
		result.PersonalStatus, result.PersonalPeriods = p.liveTimetableProbe(school, u, credential.cookie, id, kind, from, to)
	} else {
		result.PersonalStatus = "identity_unavailable"
	}
	result.PersonalCheckedAt = now
	if roomID > 0 {
		result.RoomsStatus, result.RoomsPeriods = p.liveTimetableProbe(school, u, credential.cookie, roomID, "ROOM", from, to)
	} else {
		result.RoomsStatus = "no_element_known"
	}
	if teacherID > 0 {
		result.TeachersStatus, result.TeachersPeriods = p.liveTimetableProbe(school, u, credential.cookie, teacherID, "TEACHER", from, to)
	} else {
		result.TeachersStatus = "no_element_known"
	}
	result.ViewsCheckedAt = now
	return result
}

// POST /admin/users/check-access runs live upstream checks for the selected
// accounts (or every account when none are specified) and persists the results.
func (p *Proxy) runLiveAccessChecks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Users []string `json:"users"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	selected := map[string]bool{}
	for _, name := range req.Users {
		if name != "" {
			selected[strings.ToLower(strings.TrimSpace(name))] = true
		}
	}
	users, err := p.store.ListUsers()
	if err != nil {
		p.writeJSON(w, map[string]any{"error": "store error"})
		return
	}
	targets := make([]*store.User, 0, len(users))
	for _, u := range users {
		if len(selected) == 0 || selected[strings.ToLower(u.Username)] {
			targets = append(targets, u)
		}
	}
	now := time.Now()
	from, to := now.Format(time.DateOnly), now.AddDate(0, 0, 7).Format(time.DateOnly)
	var elementsMu sync.Mutex
	elements := map[string][2]int64{}
	jobs := make(chan *store.User)
	type outcome struct {
		school   string
		username string
		result   store.LiveAccessResult
	}
	results := make(chan outcome, len(targets))
	var workers sync.WaitGroup
	for i := 0; i < liveAccessWorkers; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for u := range jobs {
				school := p.userSchool(u, p.opts.School)
				elementsMu.Lock()
				pair, found := elements[school]
				if !found {
					pair = [2]int64{}
					pair[0], pair[1] = p.schoolProbeElements(school)
					elements[school] = pair
				}
				elementsMu.Unlock()
				results <- outcome{school, u.Username, p.liveCheckUser(u, pair[0], pair[1], from, to)}
			}
		}()
	}
	go func() {
		for _, u := range targets {
			jobs <- u
		}
		close(jobs)
		workers.Wait()
		close(results)
	}()
	checked, valid, rejected, inconclusive, skipped := 0, 0, 0, 0, 0
	for item := range results {
		if saveErr := p.store.SaveLiveAccessResult(item.school, item.username, item.result); saveErr != nil {
			p.writeJSON(w, map[string]any{"error": "could not save live access result"})
			return
		}
		switch item.result.CredentialStatus {
		case "valid":
			checked++
			valid++
		case "bad_credentials":
			checked++
			rejected++
		case "no_credential":
			skipped++
		default:
			checked++
			inconclusive++
		}
	}
	p.audit(r, p.opts.School, "user.check-live-access", "", "checked="+strconv.Itoa(checked)+" rejected="+strconv.Itoa(rejected))
	p.writeJSON(w, map[string]any{
		"checked": checked, "valid": valid, "rejected": rejected,
		"inconclusive": inconclusive, "skipped": skipped,
	})
}

// POST /admin/users/review acknowledges registration warnings for accounts whose
// upstream setup an administrator has checked; clear-review reopens them.
func (p *Proxy) adminAccountReview(w http.ResponseWriter, r *http.Request, save bool) {
	var req struct {
		Users []string `json:"users"`
		Note  string   `json:"note"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	selected := map[string]bool{}
	for _, name := range req.Users {
		if name != "" {
			selected[strings.ToLower(strings.TrimSpace(name))] = true
		}
	}
	users, err := p.store.ListUsers()
	if err != nil {
		p.writeJSON(w, map[string]any{"error": "store error"})
		return
	}
	note := strings.TrimSpace(req.Note)
	if save && note == "" {
		note = "Checked upstream; account kept as-is"
	}
	count := 0
	for _, u := range users {
		if len(selected) > 0 && !selected[strings.ToLower(u.Username)] {
			continue
		}
		school := p.userSchool(u, p.opts.School)
		if save {
			if e := p.store.SaveAccountReview(school, u.Username, store.AccountReview{Note: note, ReviewedAt: time.Now().UTC().Format(time.RFC3339)}); e != nil {
				p.writeJSON(w, map[string]any{"error": "store error"})
				return
			}
		} else {
			if e := p.store.ClearAccountReview(school, u.Username); e != nil {
				p.writeJSON(w, map[string]any{"error": "store error"})
				return
			}
		}
		count++
	}
	p.audit(r, p.opts.School, "user.review", "", strconv.Itoa(count)+" "+note)
	p.writeJSON(w, map[string]any{"count": count, "note": note})
}

// POST /admin/users/repair-identity refreshes saved person, type, class and
// linked-person metadata from a live upstream login. Positive upstream facts
// replace missing or stale values; a failed login leaves the account alone.
func (p *Proxy) repairUpstreamIdentity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Users []string `json:"users"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	selected := map[string]bool{}
	for _, name := range req.Users {
		if name != "" {
			selected[strings.ToLower(strings.TrimSpace(name))] = true
		}
	}
	users, err := p.store.ListUsers()
	if err != nil {
		p.writeJSON(w, map[string]any{"error": "store error"})
		return
	}
	checked, updated, rejected, inconclusive := 0, 0, 0, 0
	updatedNames := []string{}
	for _, u := range users {
		if len(selected) > 0 && !selected[strings.ToLower(u.Username)] {
			continue
		}
		school := p.userSchool(u, p.opts.School)
		if school == "" {
			continue
		}
		credential := p.liveLogin(u)
		if credential.status != "valid" {
			if credential.status == "bad_credentials" {
				rejected++
			} else if credential.status != "no_credential" || len(selected) > 0 {
				inconclusive++
			}
			continue
		}
		checked++
		info, infoErr := p.untis.PersonInfo(school, credential.cookie)
		if infoErr != nil || info == nil {
			inconclusive++
			p.untis.Logout(school, credential.cookie)
			continue
		}
		next := *u
		next.School = school
		p.preserveUserIdentity(&next)
		changed := false
		if next.PersonID < 0 {
			next.PersonID = 0
			changed = true
		}
		guardian := isGuardianInfo(info)
		// WebUntis uses -1/0 for "no school person" on generic or degraded
		// logins. A non-positive ID is never a real identity and must not be
		// persisted as a linked person.
		if info.PersonID > 0 && next.PersonID != info.PersonID {
			next.PersonID = info.PersonID
			changed = true
		}
		if guardian {
			if next.PersonType != 0 {
				next.PersonType = 0
				changed = true
			}
		} else if info.PersonType > 0 && next.PersonType != info.PersonType {
			next.PersonType = info.PersonType
			changed = true
		}
		if !guardian && info.ClassID > 0 && next.ClassID != info.ClassID {
			next.ClassID = info.ClassID
			next.ClassName = p.classNameFor(school, credential.cookie, info.ClassID)
			changed = true
		}
		if info.DisplayName != "" && next.DisplayName != info.DisplayName {
			next.DisplayName = info.DisplayName
			changed = true
		}
		if info.Email != "" && next.Email != info.Email {
			next.Email = info.Email
			changed = true
		}
		persons := make([]untis.LinkedPerson, 0, len(info.LinkedPersons))
		for _, person := range info.LinkedPersons {
			if person.ID > 0 {
				persons = append(persons, person)
			}
		}
		if info.LinkedPersons != nil {
			activeID := info.PersonID
			if activeID < 0 {
				activeID = 0
			}
			if links, e := json.Marshal(persons); e == nil {
				if e := p.store.SaveAccountLinks(school, u.Username, activeID, links); e == nil {
					changed = true
				}
			}
		}
		if changed {
			if e := p.store.UpsertUser(&next); e == nil {
				updated++
				updatedNames = append(updatedNames, u.Username)
			}
		}
		p.untis.Logout(school, credential.cookie)
	}
	sort.Strings(updatedNames)
	p.audit(r, p.opts.School, "user.repair-identity", "", strings.Join(updatedNames, ","))
	p.writeJSON(w, map[string]any{
		"checked": checked, "updated": updated, "updatedUsers": updatedNames,
		"loginRejected": rejected, "inconclusive": inconclusive,
	})
}
