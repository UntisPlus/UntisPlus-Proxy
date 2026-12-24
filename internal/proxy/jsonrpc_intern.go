package proxy

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"untis-proxy/internal/access"
	"untis-proxy/internal/store"
	"untis-proxy/internal/untis"
)

func (p *Proxy) handleJSONRPCIntern(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		p.writeJSONRPCError(w, nil, "invalid request", -32600)
		return
	}
	if queryMethod := r.URL.Query().Get("m"); queryMethod != "" && queryMethod != req.Method {
		p.writeJSONRPCError(w, req.ID, "method mismatch", -32600)
		return
	}
	if req.Method == "getUserData2017" && (r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "") && !sameOriginBrowserRequest(p, r) {
		http.Error(w, "cross-origin login refused", http.StatusForbidden)
		return
	}
	log.Printf("[intern] %s?%s body=%s", r.URL.Path, r.URL.RawQuery, redactBody(body))
	school := r.URL.Query().Get("school")
	if school == "" {
		school = p.opts.School
	}

	if req.Method != "getUserData2017" && req.Method != "getAppSharedSecret" && p.store.HasAdmissionRestrictions(school) {
		name := extractAuthUser(body)
		u := p.sessionUser(r)
		if name != "" {
			u, _ = p.store.GetUser(name)
		}
		if u == nil || p.userSchool(u, p.opts.School) != school || !p.store.UserAdmissionAllowed(school, u) {
			p.writeJSONRPCError(w, req.ID, "account type is not admitted", -8504)
			return
		}
	}

	switch req.Method {
	case "getUserData2017":
		p.keyLogin(w, r, school, body)
	case "getTimetable2017":
		p.getTimetable2017(w, r, school, req.ID, body)
	case "getAppSharedSecret":
		var enrollment struct {
			Params []struct {
				UserName string `json:"userName"`
				Password string `json:"password"`
			} `json:"params"`
		}
		if json.Unmarshal(body, &enrollment) != nil || len(enrollment.Params) != 1 || strings.TrimSpace(enrollment.Params[0].UserName) == "" {
			p.writeJSONRPCError(w, req.ID, "invalid enrollment request", -32600)
			return
		}
		username := enrollment.Params[0].UserName
		if p.loginRateLimited(w, r, school, username) {
			p.writeJSONRPCError(w, req.ID, "too many login attempts, try again later", -8504)
			return
		}
		b, status, _, err := p.untis.RawIntern(school, "", "getAppSharedSecret", body)
		if err != nil {
			http.Error(w, "upstream error", http.StatusBadGateway)
			return
		}
		var response struct {
			Result string `json:"result"`
			Error  *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		parsed := json.Unmarshal(b, &response) == nil
		valid := parsed && status >= 200 && status < 300 && response.Error == nil && isBase32Secret(response.Result)
		supplied := enrollment.Params[0].Password
		// BetterUntis may put a reusable app key in this password field.
		// Upstream rejects it as a password. Verify it with a separate app
		// login before returning or persisting it as a reusable key.
		if !valid && parsed && status >= 200 && status < 300 && response.Result == "" && response.Error != nil &&
			(response.Error.Code == -8504 || response.Error.Code == -8998) &&
			p.enrolAppKey(w, school, req.ID, username, supplied) {
			return
		}
		if valid {
			password := supplied
			if isBase32Secret(password) {
				password = ""
			}
			if err := p.store.SaveLoginCredential(school, username, response.Result, password); err != nil {
				p.writeJSONRPCError(w, req.ID, "account unavailable", -8504)
				return
			}
			p.recordLoginSuccess(school, username)
		} else if status >= 200 && status < 500 {
			p.recordLoginFailure(r, school, username)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(b)
	default:
		// Info-center style methods (absences, events, messages, ...) are
		// self-authenticating: BetterUntis includes an auth block per request.
		// Forward as-is so the real server validates the OTP and returns only
		// that user's own data (info center always uses the user's own account,
		// never a teacher account).
		if hasAuthBlock(body) {
			m := r.URL.Query().Get("m")
			if m == "" {
				m = req.Method
			}
			// Write methods are gated by fine-grained v2 capabilities; reading your
			// own absences is always allowed.
			username := extractAuthUser(body)
			// Local event data and edits never rely on a caller-supplied name.
			if p.hasTechniker(username) {
				var call struct {
					Params []timetableParams `json:"params"`
				}
				_ = json.Unmarshal(body, &call)
				if len(call.Params) == 0 || p.authenticatedUpstreamRequester(r, school, username, normalizedOTP(call.Params[0].Auth.OTP), call.Params[0].Auth.ClientTime) == nil {
					p.writeJSONRPCError(w, req.ID, "not logged in", -8520)
					return
				}
			}
			// A techniker's absence register on a proxy event is answered here,
			// before the write gate, because it writes a local note rather than an
			// Untis record. A call for a real period falls through unchanged.
			if p.handleEventAbsenceCall(w, req.ID, school, m, username, body) {
				return
			}
			if username != "" && isWriteMethod(m) && !p.hasWriteCapability(username, school, m) {
				p.writeJSONRPCError(w, req.ID, "method not allowed", -32601)
				return
			}
			// Class-scoped editor data exists upstream only for a teacher
			// identity, so editors run those requests as the boosted teacher
			// and keep everything else on their own account.
			out := body
			// Once the credentials have been swapped, the response is the
			// teacher's data rather than the requester's, so it must not be
			// decorated with the requester's personal fields. Homework flags are
			// exactly that kind of field.
			rewritten := false
			if owner := p.classScopedOwner(school, username, m); owner != nil {
				var authRequest struct {
					Params []timetableParams `json:"params"`
				}
				_ = json.Unmarshal(body, &authRequest)
				if len(authRequest.Params) == 0 {
					p.writeJSONRPCError(w, req.ID, "not logged in", -8520)
					return
				}
				auth := authRequest.Params[0].Auth
				if p.authenticatedUpstreamRequester(r, school, auth.User, normalizedOTP(auth.OTP), auth.ClientTime) == nil {
					p.writeJSONRPCError(w, req.ID, "not logged in", -8520)
					return
				}
				if p.sourceAccountWriteDenied(school, owner, m) {
					p.writeJSONRPCError(w, req.ID, "source account is read-only", -32601)
					return
				}
				if swapped, err := p.rewriteAuthForOwner(school, body, owner); err == nil {
					out = swapped
					rewritten = true
					log.Printf("[intern] class-scoped %s: %s -> %s", m, username, owner.Username)
				} else {
					log.Printf("[intern] class-scoped %s: rewrite for %s failed: %v", m, owner.Username, err)
				}
			}
			b, status, _, err := p.untis.RawIntern(school, p.untis.SchoolCookie(school), m, out)
			if err != nil {
				p.writeJSONRPCError(w, req.ID, "upstream error", -1)
				return
			}
			if !rewritten && username != "" {
				// username came from the request but was validated by upstream:
				// the response only arrived because those credentials are real.
				// An empty username means the request named nobody, and personal
				// fields are never attached to a response the proxy cannot attribute.
				b = p.enrichPersonalResponse(b, school, m, username)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write(b)
			return
		}
		user := p.sessionUser(r)
		if user == nil || p.userSchool(user, p.opts.School) != school {
			p.writeJSONRPCError(w, req.ID, "not logged in", -8520)
			return
		}
		m := r.URL.Query().Get("m")
		if m == "" {
			m = req.Method
		}
		// See the auth-block branch: a techniker's register on a proxy event is
		// local and answered before the write gate.
		if p.handleEventAbsenceCall(w, req.ID, school, m, user.Username, body) {
			return
		}
		// Write methods are gated by fine-grained v2 capabilities; reading your own
		// absences is always allowed.
		if isWriteMethod(m) && !p.hasWriteCapability(user.Username, school, m) {
			p.writeJSONRPCError(w, req.ID, "method not allowed", -32601)
			return
		}
		// Class-scoped editor data exists upstream only for a teacher
		// identity; editors run those requests as the boosted teacher.
		run := user
		rewritten := false
		if owner := p.classScopedOwner(school, user.Username, m); owner != nil {
			run = owner
			rewritten = true
		}
		b, status, err := p.escalatedIntern(school, run, m, body)
		if err != nil {
			p.writeJSONRPCError(w, req.ID, "upstream error", -1)
			return
		}
		if !rewritten {
			// The session, not the request body, decided who this is.
			b = p.enrichPersonalResponse(b, school, m, user.Username)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(b)
	}
}

// enrolAppKey handles the password-field key convention without trusting
// unverified keys, overwriting a working credential, or forwarding the key
// in the upstream app login.
func (p *Proxy) enrolAppKey(w http.ResponseWriter, school string, id json.RawMessage, username, supplied string) bool {
	key := strings.ToUpper(strings.TrimSpace(supplied))
	if username == "#anonymous#" || !isBase32Secret(key) {
		return false
	}
	now := time.Now()
	otp := untis.TOTPAt(key, now)
	code, err := strconv.Atoi(otp)
	if err != nil {
		return false
	}
	cookie, raw, err := p.untis.KeyLogin(school, username, otp, now.UnixMilli(), map[string]any{"otp": code})
	if err != nil {
		return false
	}
	defer func() { go p.untis.Logout(school, cookie) }()
	var login struct {
		Result map[string]json.RawMessage `json:"result"`
	}
	if json.Unmarshal(raw, &login) != nil || login.Result == nil {
		return false
	}
	info, err := p.untis.PersonInfo(school, cookie)
	if err != nil || info == nil || !p.admitLogin(school, username, info) {
		p.writeJSONRPCError(w, id, "account type is not admitted", -8526)
		return true
	}
	if err := p.store.SaveLoginCredential(school, username, key, ""); err != nil {
		p.writeJSONRPCError(w, id, "account unavailable", -8504)
		return true
	}
	p.recordLoginSuccess(school, username)
	w.Header().Set("Cache-Control", "no-store")
	p.writeJSON(w, map[string]any{"id": id, "jsonrpc": "2.0", "result": key})
	return true
}

// enrichPersonalResponse applies whichever proxy-local personal features apply to
// this method, for a viewer the proxy has already established.
//
// It is the single place personal data is attached to a passthrough response, so
// the rule "only for an established identity, and never for a response whose
// credentials were rewritten" is enforced once rather than at each call site.
// Callers must have already established the viewer and confirmed that no rewrite
// happened.
func (p *Proxy) enrichPersonalResponse(raw []byte, school, method, viewer string) []byte {
	if homeworkCarryingMethod(method) {
		return p.enrichHomeWorkResponse(raw, school, viewer)
	}
	if absenceCarryingMethod(method) {
		return p.enrichAbsenceResponse(raw, school, viewer)
	}
	return raw
}

// homeworkCarryingMethod reports whether an upstream response can carry homework
// this proxy decorates.
//
// getHomeWork2017 is the list. getPeriodData2017 is per lesson and may include a
// homeWorks[] of its own, which is the path the .ics export already walks — so
// decorating both means a client sees the same flag whichever one it reads.
func homeworkCarryingMethod(method string) bool {
	switch strings.ToLower(method) {
	case "gethomework2017", "getperioddata2017":
		return true
	}
	return false
}

// hasAuthBlock reports whether a jsonrpc_intern.do request body carries the
// self-authentication block BetterUntis sends on every request.
func hasAuthBlock(body []byte) bool {
	var req struct {
		Params []struct {
			Auth struct {
				User string `json:"user"`
				OTP  any    `json:"otp"`
			} `json:"auth"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return false
	}
	for _, pr := range req.Params {
		if pr.Auth.User != "" {
			return true
		}
	}
	return false
}

// extractAuthUser extracts the username from the self-auth block in the
// request body (if present).
func extractAuthUser(body []byte) string {
	var req struct {
		Params []struct {
			Auth struct {
				User string `json:"user"`
				OTP  any    `json:"otp"`
			} `json:"auth"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return ""
	}
	for _, pr := range req.Params {
		if pr.Auth.User != "" {
			return pr.Auth.User
		}
	}
	return ""
}

func isBase32Secret(s string) bool {
	if len(s) < 16 || len(s)%8 == 4 || len(s)%8 == 1 || len(s)%8 == 5 {
		return false
	}
	for _, c := range s {
		if c == '=' {
			continue
		}
		if c < 'A' || c > 'Z' {
			if c < '2' || c > '7' {
				return false
			}
		}
	}
	return true
}

func (p *Proxy) keyLogin(w http.ResponseWriter, r *http.Request, school string, body []byte) {
	// Capture this before anything below calls stateFor (classNameFor does), or
	// the school is already registered and the answer is always false.
	isNewSchool := p.isNewSchool(school)
	var req struct {
		ID     json.RawMessage `json:"id"`
		Params []struct {
			Auth struct {
				User       string          `json:"user"`
				OTP        json.RawMessage `json:"otp"`
				ClientTime int64           `json:"clientTime"`
				Key        string          `json:"key"`
			} `json:"auth"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Params) == 0 {
		p.writeJSONRPCError(w, req.ID, "no username specified", -8502)
		return
	}
	auth := req.Params[0].Auth
	if auth.User == "" {
		p.writeJSONRPCError(w, req.ID, "no username specified", -8502)
		return
	}
	// The anonymous account is a session, not a replayable user. Never forward
	// a stored placeholder secret or a caller-supplied key for it, and never
	// persist one: upstream validates the anonymous login on its own.
	isAnon := auth.User == "#anonymous#"
	if isAnon && !p.anonymousAllowed(school) {
		p.writeJSONRPCError(w, req.ID, "anonymous login disabled for this school", -8504)
		return
	}
	if p.loginRateLimited(w, r, school, auth.User) {
		p.writeJSONRPCError(w, req.ID, "too many login attempts, try again later", -8504)
		return
	}
	otp := strings.TrimSpace(string(auth.OTP))
	if strings.HasPrefix(otp, "\"") {
		if s, err := strconv.Unquote(otp); err == nil {
			otp = s
		}
	}
	replayKey := ""
	// Password fallback: a base32-shaped value in the "otp" field means the
	// submitter pasted the shared secret itself instead of a live 6-digit code
	// (the app setup flow always displays the secret). Use it as the replay key
	// and derive the current TOTP so the real server validates the login. The
	// secret is only persisted on success, so a stale/foreign paste never
	// clobbers a working stored key. Note isBase32Secret requires >=16 chars,
	// so a real 6-digit TOTP can never be mistaken for a secret.
	loginOTP := otp
	if !isAnon && isBase32Secret(otp) {
		replayKey = otp
		loginOTP = untis.TOTP(otp)
	}
	if !isAnon && replayKey == "" && isBase32Secret(auth.Key) && currentKeyMatches(auth.Key, otp) {
		replayKey = auth.Key
	}
	// Upstream authenticates the one-time code. Keep replay keys local.
	var upstreamAuth map[string]any
	if normalizedOTP(auth.OTP) != "" && !strings.HasPrefix(strings.TrimSpace(string(auth.OTP)), "\"") {
		// The Android client sends a number, including when the code starts
		// with zero. Preserve that wire format for upstream authentication.
		upstreamAuth = map[string]any{"otp": json.Number(loginOTP)}
	}
	cookie, realBody, err := p.untis.KeyLogin(school, auth.User, loginOTP, time.Now().UnixMilli(), upstreamAuth)
	if err != nil {
		if ue, ok := err.(*untis.UpstreamError); ok {
			// Only an upstream rejection is a credential failure worth counting.
			// A network error must not lock an account out during an outage.
			p.recordLoginFailure(r, school, auth.User)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(ue.Raw)
			return
		}
		p.writeJSONRPCError(w, req.ID, "bad credentials", -8504)
		return
	}
	p.recordLoginSuccess(school, auth.User)

	// The identity configs are fetched in the background while this request
	// rewrites and caches the login body. The two are independent, and
	// PersonInfo itself fetches its two endpoints concurrently, so the only
	// unavoidable network cost is the login POST itself plus the slower of the
	// two config GETs.
	infoCh := make(chan *untis.PersonInfo, 1)
	go func() {
		info, _ := p.untis.PersonInfo(school, cookie)
		infoCh <- info
	}()

	// Cache a pristine copy of the login body now, while the identity request
	// is in flight. This also fills the school's class-name table from the
	// fresh masterData, so classNameFor below does not need its own getKlassen
	// round trip.
	p.cacheRawMasterData(school, realBody)

	info := <-infoCh
	if info == nil {
		info = &untis.PersonInfo{}
	}
	if !isAnon && !p.admitLogin(school, auth.User, info) {
		go p.untis.Logout(school, cookie)
		p.writeJSONRPCError(w, req.ID, "account type is not admitted", -8526)
		return
	}
	method := "key"
	if !isAnon {
		if err := p.store.SaveLoginCredential(school, auth.User, replayKey, ""); err != nil {
			go p.untis.Logout(school, cookie)
			p.writeJSONRPCError(w, req.ID, "account unavailable", -8504)
			return
		}
		if replayKey == "" {
			replayKey, _, err = p.store.SchoolCredential(school, auth.User)
			if err != nil {
				go p.untis.Logout(school, cookie)
				p.writeJSONRPCError(w, req.ID, "account unavailable", -8504)
				return
			}
			if replayKey == "" {
				// An OTP-only login may follow a password login. Preserve the
				// credential type instead of interpreting a password as a TOTP key.
				if previous, err := p.store.GetUserInSchool(school, auth.User); err == nil && previous != nil && previous.School == school && previous.Password != "" {
					method, replayKey = previous.Method, previous.Password
				}
			}
		}
	}
	// Donation rule: everyone donates their class to the pool, so Pool()/
	// PoolContains()/OwnerForClass see the full set of classes users belong to.
	donateClassID := info.ClassID
	user := &store.User{
		Username:    auth.User,
		Password:    replayKey,
		Method:      method,
		School:      school,
		PersonID:    info.PersonID,
		PersonType:  info.PersonType,
		ClassID:     donateClassID,
		ClassName:   p.classNameFor(school, cookie, info.ClassID),
		Email:       info.Email,
		DisplayName: info.DisplayName,
	}
	// Defensive identity preservation: if upstream failed to resolve a real
	// person identity for this login (PersonInfo hiccup, degraded response),
	// keep the previously known person/class instead of wiping the row to zeros
	// (which would kick the user's class out of the pool and break ownership).
	p.preserveUserIdentity(user)
	// An OTP-only first app login has no reusable key/password to fetch
	// background timetables. Refuse the session with the same -8520 "not logged
	// in" response as an expired token so the app prompts a real login (with a
	// password or shared secret) instead of leaving a broken half-enrolled
	// account in the database.
	if !isAnon && user.Password == "" {
		go p.untis.Logout(school, cookie)
		p.writeJSONRPCError(w, req.ID, "not logged in", -8520)
		return
	}
	// The official anonymous login is only a session: don't persist
	// "#anonymous#" as a pool account or owner.
	if !isAnon {
		if err := p.store.UpsertLoginUser(user); err != nil {
			go p.untis.Logout(school, cookie)
			p.writeJSONRPCError(w, req.ID, "account unavailable", -8504)
			return
		}
		if info.LinkedPersons != nil {
			if links, e := json.Marshal(info.LinkedPersons); e == nil {
				_ = p.store.SaveAccountLinks(school, user.Username, info.PersonID, links)
			}
		}
		// Restore the administrator flag explicitly provisioned by an operator.
		if isAdmin, _ := p.store.IsAdmin(user.Username); isAdmin {
			user.Admin = true
		}
		_ = p.store.Touch(auth.User)
		p.stateFor(school)
		if isNewSchool {
			p.ensureReconScan(school)
		}
	}
	go p.untis.Logout(school, cookie)

	s := p.sessions.New(auth.User, user.ClassID)
	if s == nil {
		p.forbidden(w)
		return
	}
	p.setSessionCookies(w, r, s.ID, school)
	rewritten := p.markPooledElementsDisplayable(school, realBody, auth.User)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(rewritten)
}

// markPooledElementsDisplayable rewrites the masterData lists in a
// getUserData2017 response so pooled classes are displayable and teachers/rooms/
// subjects the requesting user is allowed to reconstruct are displayAllowed.
// Element reconstruction access is granted per type (TEACHER/ROOM/SUBJECT) via
// a per-user override or the global switch; un-granted types stay hidden.
type catalogueAccess struct {
	student                                         bool
	classID                                         int64
	pool, classRaw, teacherRaw, roomRaw, subjectRaw bool
	teacherRecon, roomRecon, subjectRecon           bool
	technik                                         bool
}

func (p *Proxy) catalogueAccess(school, username string) (catalogueAccess, error) {
	if username == "" || username == "#anonymous#" {
		return catalogueAccess{}, nil
	}
	u, err := p.store.GetUser(username)
	if err != nil || u == nil || p.userSchool(u, school) != school {
		return catalogueAccess{}, err
	}
	resolved, err := p.store.ResolveEffective(school, u)
	if err != nil {
		return catalogueAccess{}, err
	}
	has := func(cap access.Capability) bool { return resolved.Decisions[cap].Effective }
	view := catalogueAccess{
		student:      u.PersonType == 5,
		classID:      u.ClassID,
		pool:         has(access.CapPoolClassView) || has(access.CapTimetableClassPooledView),
		classRaw:     has(access.CapTimetableClassBoostedRawView),
		teacherRaw:   has(access.CapTimetableTeacherBoostedRawView),
		roomRaw:      has(access.CapTimetableRoomBoostedRawView),
		subjectRaw:   has(access.CapTimetableSubjectBoostedRawView),
		teacherRecon: has(access.CapTimetableTeacherReconstructedView),
		roomRecon:    has(access.CapTimetableRoomReconstructedView),
		subjectRecon: has(access.CapTimetableSubjectReconstructedView),
	}
	technikView := has(access.CapEventsTechnikView) || has(access.CapEventsTechnikManage)
	basic := has(access.CapTimetableUpstreamView) && !technikView && !view.pool &&
		!view.classRaw && !view.teacherRaw && !view.roomRaw && !view.subjectRaw &&
		!view.teacherRecon && !view.roomRecon && !view.subjectRecon
	if basic {
		return catalogueAccess{}, nil
	}
	view.technik = technikView || has(access.CapEventsTechnikAttendanceRead) || has(access.CapEventsTechnikAttendanceWrite)
	return view, nil
}

func (c catalogueAccess) usesPool() bool {
	return c.student && c.pool && !c.classRaw
}

func (c catalogueAccess) usesRecon() bool {
	return c.student && ((c.teacherRecon && !c.teacherRaw) ||
		(c.roomRecon && !c.roomRaw) || (c.subjectRecon && !c.subjectRaw))
}

func (p *Proxy) applyCatalogue(school string, md map[string]any, view catalogueAccess, classes []store.Class) bool {
	if md == nil {
		return false
	}
	changed := false
	if _, ok := md["klassen"].([]any); ok && view.student {
		pooled := make(map[int64]bool, len(classes))
		for _, class := range classes {
			pooled[class.ID] = true
		}
		var recon *elementDB
		if view.usesRecon() {
			recon = p.stateFor(school).recon
		}
		setDisplayable := func(list, flag string, allowed func(int64) bool) {
			items, _ := md[list].([]any)
			for _, item := range items {
				entry, _ := item.(map[string]any)
				if id, ok := entry["id"].(float64); ok {
					entry[flag] = allowed(int64(id))
				}
			}
		}
		setDisplayable("klassen", "displayable", func(id int64) bool {
			return view.classRaw || pooled[id] || (id > 0 && id == view.classID)
		})
		setDisplayable("teachers", "displayAllowed", func(id int64) bool {
			return view.teacherRaw || (view.teacherRecon && recon != nil && recon.has("TEACHER", id))
		})
		setDisplayable("rooms", "displayAllowed", func(id int64) bool {
			return view.roomRaw || (view.roomRecon && recon != nil && recon.has("ROOM", id))
		})
		setDisplayable("subjects", "displayAllowed", func(id int64) bool {
			return view.subjectRaw || (view.subjectRecon && recon != nil && recon.has("SUBJECT", id))
		})
		changed = true
	}
	if view.technik && ensureTechnikClass(md) {
		bumpMasterTimestamp(md)
		changed = true
	}
	return changed
}

func (p *Proxy) markPooledElementsDisplayable(school string, body []byte, username string) []byte {
	view, err := p.catalogueAccess(school, username)
	if err != nil || (!view.student && !view.technik) {
		return body
	}
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return body
	}
	result, _ := doc["result"].(map[string]any)
	md, _ := result["masterData"].(map[string]any)
	if md == nil {
		return body
	}
	var classes []store.Class
	if view.usesPool() {
		classes, _ = p.store.Pool(school)
	}
	if !p.applyCatalogue(school, md, view, classes) {
		return body
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}

// persistElementNames records teacher/room/subject names into recon_elements so
// CLI fuzzy name lookup works. Runs opportunistically: failures are logged, not
// fatal, and the rewrite continues.
func (p *Proxy) persistElementNames(school string, md map[string]any) {
	if md == nil {
		return
	}
	for _, lt := range []struct{ key, typ string }{
		{"teachers", "TEACHER"}, {"rooms", "ROOM"}, {"subjects", "SUBJECT"},
	} {
		names := map[int64]string{}
		items, _ := md[lt.key].([]any)
		for _, it := range items {
			ci, ok := it.(map[string]any)
			if !ok {
				continue
			}
			idf, _ := ci["id"].(float64)
			if idf == 0 {
				continue
			}
			name, _ := ci["name"].(string)
			if name == "" {
				if n, ok := ci["longName"].(string); ok {
					name = n
				} else if fn, ok := ci["firstName"].(string); ok && fn != "" {
					ln, _ := ci["lastName"].(string)
					name = strings.TrimSpace(fn + " " + ln)
				}
			}
			names[int64(idf)] = name
		}
		if len(names) == 0 {
			continue
		}
		if err := p.store.UpsertElementNames(school, lt.typ, names); err != nil {
			log.Printf("[recon] persist %s names: %v", lt.typ, err)
		}
	}
}

// seedClassNames fills the school's class-name table from a fresh masterData
// class list. Class names are only used to label a user's own class, so a
// login that arrives before any getKlassen must still be able to name it
// without paying for an extra upstream request. The timestamp is only moved
// forward when the table was empty (a cold process): a populated table keeps
// its own hourly refresh schedule, and a missing class still triggers one.
func (p *Proxy) seedClassNames(school string, md map[string]any) {
	klassen, _ := md["klassen"].([]any)
	if len(klassen) == 0 {
		return
	}
	names := make(map[int64]string, len(klassen))
	for _, it := range klassen {
		ci, ok := it.(map[string]any)
		if !ok {
			continue
		}
		idf, ok := ci["id"].(float64)
		if !ok || idf == 0 {
			continue
		}
		name, _ := ci["name"].(string)
		if name == "" {
			name, _ = ci["longName"].(string)
		}
		if name == "" {
			continue
		}
		names[int64(idf)] = name
	}
	if len(names) == 0 {
		return
	}
	st := p.stateFor(school)
	st.klMu.Lock()
	defer st.klMu.Unlock()
	if st.klasses == nil {
		st.klasses = map[int64]string{}
	}
	cold := len(st.klasses) == 0
	for id, name := range names {
		st.klasses[id] = name
	}
	if cold {
		st.klAt = time.Now()
	}
}

// normalizeTimetableDate accepts the ISO date the proxy's recon state uses and
// the compact YYYYMMDD form the app sometimes sends, and returns ISO. An
// unparseable or empty date yields "", which callers treat as "not covered".
func normalizeTimetableDate(s string) string {
	switch len(s) {
	case len("2006-01-02"):
		if validDate(s) {
			return s
		}
	case len("20060102"):
		if _, err := time.Parse("20060102", s); err == nil {
			return s[:4] + "-" + s[4:6] + "-" + s[6:]
		}
	}
	return ""
}

// timetableParams is the first element of a getTimetable2017 request's params
// array: what the caller wants (element type and id) and over what span. Naming
// it lets getTimetable2017, serveElementTimetable and the boosted path all read
// the same fields without repeating the anonymous struct.
type timetableParams struct {
	ID                  int64   `json:"id"`
	Type                string  `json:"type"`
	StartDate           string  `json:"startDate"`
	EndDate             string  `json:"endDate"`
	MasterDataTimestamp int64   `json:"masterDataTimestamp"`
	TimetableTimestamp  int64   `json:"timetableTimestamp"`
	TimetableTimestamps []int64 `json:"timetableTimestamps,omitempty"`
	Auth                struct {
		User       string          `json:"user"`
		OTP        json.RawMessage `json:"otp"`
		ClientTime int64           `json:"clientTime"`
	} `json:"auth"`
}

// normalizedOTP reduces a request's auth.otp to its digits. The app sends the
// code sometimes as a JSON number and sometimes as a quoted string, and a number
// encoding drops a leading zero, so comparison is done on the digits.
func normalizedOTP(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if len(s) >= 2 && s[0] == '"' {
		if unq, err := strconv.Unquote(s); err == nil {
			s = unq
		}
	}
	if len(s) == 0 || len(s) > 6 {
		return ""
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return s
}

func otpEquals(presented, expected string) bool {
	if len(presented) == 0 || len(presented) > 6 || len(expected) != 6 {
		return false
	}
	padded := strings.Repeat("0", 6-len(presented)) + presented
	return subtle.ConstantTimeCompare([]byte(padded), []byte(expected)) == 1
}

// userFromRequestOTP resolves the user named in an auth block, but only when the
// presented OTP matches that user's stored TOTP secret. A bare username is never
// enough: without the secret no valid code can be produced.
func (p *Proxy) userFromRequestOTP(username, otp string, clientTime int64) *store.User {
	if username == "" || otp == "" {
		return nil
	}
	u, err := p.store.GetUser(username)
	if err != nil || u == nil || !p.store.UserAdmissionAllowed(p.userSchool(u, p.opts.School), u) {
		return nil
	}
	if !p.verifyUserOTP(u.Username, otp, clientTime) {
		return nil
	}
	return u
}

// authenticatedUpstreamRequester binds local capabilities and saved-credential
// use to a matching session or a current OTP, never a caller-supplied name.
func (p *Proxy) authenticatedUpstreamRequester(r *http.Request, school, username, otp string, clientTime int64) *store.User {
	if u := p.sessionUser(r); u != nil && (username == "" || strings.EqualFold(username, u.Username)) && p.userSchool(u, p.opts.School) == school {
		return u
	}
	if p.loginRateLimited(nil, r, school, username) {
		return nil
	}
	u := p.userFromRequestOTP(username, otp, clientTime)
	if u == nil || p.userSchool(u, p.opts.School) != school {
		p.recordLoginFailure(r, school, username)
		return nil
	}
	p.recordLoginSuccess(school, username)
	return u
}

// Only server-clock windows can establish a current OTP. The client timestamp
// is untrusted and must not turn historical captured codes into live credentials.
func (p *Proxy) verifyUserOTP(username, otp string, _ int64) bool {
	u, err := p.store.GetUser(username)
	if err != nil || u == nil {
		return false
	}
	secret, _, err := p.store.SchoolCredential(p.userSchool(u, p.opts.School), u.Username)
	if err != nil {
		return false
	}
	return currentKeyMatches(secret, otp)
}

func currentKeyMatches(secret, otp string) bool {
	if secret == "" {
		return false
	}
	now := time.Now()
	for _, delta := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
		if otpEquals(otp, untis.TOTPAt(secret, now.Add(delta))) {
			return true
		}
	}
	return false
}

func (p *Proxy) getTimetable2017(w http.ResponseWriter, r *http.Request, school string, id json.RawMessage, body []byte) {
	var req struct {
		Params []timetableParams `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Params) == 0 {
		p.writeJSONRPCError(w, id, "no username specified", -8502)
		return
	}
	pr := req.Params[0]

	// The synthetic Technik aggregate class is answered by the proxy itself and
	// is the one surface that pools several students' events. A caller-supplied
	// username alone is not proof of identity — that was the C1 bug: anyone could
	// name a techniker and read the aggregate. The mobile app self-authenticates
	// every request with an auth block and never resends the session cookie, so
	// the gate accepts either a real session (admin dashboard, feeds) or an auth
	// block whose OTP proves possession of the named user's stored TOTP secret.
	// It must also be caught before the boosted path forwards the request to a
	// teacher account that has never heard of it. Access is its own permission,
	// enforced by serveTechnikClass.
	if pr.Type == "CLASS" && pr.ID == technikClassID {
		u := p.authenticatedUpstreamRequester(r, school, pr.Auth.User, normalizedOTP(pr.Auth.OTP), pr.Auth.ClientTime)
		if u == nil {
			p.writeJSONRPCError(w, id, "not logged in", -8520)
			return
		}
		p.serveTechnikClass(w, id, school, u, pr.StartDate, pr.EndDate)
		return
	}

	// BetterUntis self-authenticates every request via the auth block, so the
	// requester identity comes from there when present, else the session cookie.
	requesterName := pr.Auth.User
	if requesterName == "" {
		if u := p.sessionUser(r); u != nil {
			requesterName = u.Username
		} else if ck, err := r.Cookie("JSESSIONID"); err == nil && ck.Value != "" {
			// keyLogin deliberately does not persist "#anonymous#" as a user, so
			// sessionUser cannot resolve it. Read the session identity directly so
			// a client that only carries the login cookie still works.
			if s := p.sessions.Get(ck.Value); s != nil && s.Username == "#anonymous#" {
				requesterName = s.Username
			}
		}
	}
	if requesterName == "" {
		p.writeJSONRPCError(w, id, "not logged in", -8520)
		return
	}
	// v2: anonymous is upstream-detected/stock and never receives proxy-pooled
	// or reconstructed supplements. Forward only upstream-allowed anonymous class
	// timetable requests raw; deny other target types/surfaces.
	var requester *store.User
	if requesterName == "#anonymous#" {
		if !p.anonymousAllowed(school) || !p.anonymousFeature(school, "classes") || !strings.EqualFold(pr.Type, "CLASS") || pr.ID <= 0 {
			p.writeJSONRPCError(w, id, "no right for timetable", -8509)
			return
		}
		anon := &store.User{Username: "#anonymous#", School: school, PersonType: 5}
		if !p.canSubscribeTarget(anon, school, "CLASS", pr.ID) {
			p.writeJSONRPCError(w, id, "no right for timetable", -8509)
			return
		}
		b, status, _, err := p.untis.RawIntern(school, p.untis.SchoolCookie(school), "getTimetable2017", body)
		if err != nil {
			p.writeJSONRPCError(w, id, "no right for timetable", -8509)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(b)
		return
	}
	if len(req.Params) == 1 && p.forwardOwnTimetableWithLiveOTP(w, r, school, id, pr) {
		return
	}
	requester = p.authenticatedUpstreamRequester(r, school, requesterName, normalizedOTP(pr.Auth.OTP), pr.Auth.ClientTime)
	if requester == nil {
		p.writeJSONRPCError(w, id, "not logged in", -8520)
		return
	}

	// Guardian requests remain on their own upstream identity. Linked children
	// are private targets; they are never converted into shared pool accounts.
	if links, e := p.store.AccountLinks(school, requesterName); e == nil && links.Guardian {
		sessionUser := p.sessionUser(r)
		if sessionUser == nil || !strings.EqualFold(sessionUser.Username, requesterName) || p.userSchool(sessionUser, p.opts.School) != school {
			verified := p.userFromRequestOTP(pr.Auth.User, normalizedOTP(pr.Auth.OTP), pr.Auth.ClientTime)
			if verified == nil || p.userSchool(verified, p.opts.School) != school {
				p.writeJSONRPCError(w, id, "not logged in", -8520)
				return
			}
		}
		if pr.Type == "STUDENT" {
			linked := false
			for _, person := range links.Persons {
				if person.Type == 5 && person.ID == pr.ID {
					linked = true
				}
			}
			if !linked || !p.canViewPersonalUpstream(requester, school) {
				p.writeJSONRPCError(w, id, "no right for timetable", -8509)
				return
			}
		}
		b, status, e := p.escalatedIntern(school, requester, "getTimetable2017", body)
		if e != nil {
			p.writeJSONRPCError(w, id, "upstream timetable unavailable", -8509)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(b)
		return
	}

	// v2: serve boosted-raw for this specific target/mode when the effective
	// capability allows it and a boosted source account is available. Other
	// allowed modes (reconstructed/pooled/upstream) may still apply below.
	ownReq := p.ownsTimetable(requester, pr)
	if p.prefersOwnUpstream(requester, school, pr.Type, ownReq) {
		p.writeOwnUpstreamTimetable(w, r, school, requester, id, body, pr)
		return
	}
	if p.canBoostedRawForTimetable(requester, school, pr.Type, ownReq) {
		if p.serveRawFromBoostedSource(w, school, id, requesterName, requester, pr, body) {
			return
		}
	}

	// Teacher accounts (non-students) without the boosted flag behave exactly
	// like the stock WebUntis API: every timetable request (class, teacher,
	// room, subject, student) is forwarded raw through their own session, never
	// intercepted by the pool or the recon gate.
	if requester.PersonType != 5 {
		b, status, err := p.escalatedIntern(school, requester, "getTimetable2017", body)
		if err != nil {
			p.writeJSONRPCError(w, id, "no right for timetable", -8509)
			return
		}
		b = p.viewerBody(requesterName, b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(b)
		return
	}

	classID := int64(0)
	switch pr.Type {
	case "STUDENT":
		// A student's own timetable: forward untouched. The auth block is
		// validated by upstream directly, so even a session-only account
		// (no replayable key) can read its own timetable.
		if requester.PersonType == 5 && requester.PersonID == pr.ID {
			if !p.canViewPersonalUpstream(requester, school) && !p.canViewPersonalBoosted(requester, school) {
				p.writeJSONRPCError(w, id, "no right for timetable", -8509)
				return
			}
			b, status, _, err := p.untis.RawIntern(school, p.untis.SchoolCookie(school), "getTimetable2017", body)
			if err != nil {
				p.writeJSONRPCError(w, id, "no right for timetable", -8509)
				return
			}
			// Custom events are attached here and only here. This branch is reached
			// only when a student asks for their own timetable, which is the one
			// getTimetable2017 path where the requester is unambiguously the subject of
			// the response. The class branch below serves a whole class and the
			// element branch serves a teacher, room or subject — putting a personal
			// event in either would hand it to everyone else looking at the same
			// response, so those paths deliberately carry no events.
			b = p.decorateStudentEvents(b, school, requesterName, pr.StartDate, pr.EndDate)
			// Keep the Technik class in the class list this response carries, so a
			// techniker sees it without waiting for the next getUserData2017.
			b = p.injectTechnikClass(requesterName, b)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write(b)
			return
		}
		// Another student's id: resolve it to their class and serve it via the pool
		// only when explicit class pooled/boosted access applies. (No direct v2 cap
		// for arbitrary other-student personal timetables; deny by default.)
		if p.canViewClassAs(requester, school, 0, false) {
			u, err := p.store.UserByPersonID(pr.ID)
			if err == nil && u != nil {
				classID = u.ClassID
			}
		}
	case "CLASS":
		classID = pr.ID
		// A student's own class: upstream validates the auth block directly, so
		// a session-only account (no replayable key) can still view its own
		// class timetable. The periods are the whole class's, so they are cached
		// viewer-neutrally; only the decoration below is per student.
		if requester.PersonType == 5 && pr.ID == requester.ClassID {
			if !p.canViewClassAs(requester, school, pr.ID, true) && !p.canViewClassBoosted(requester, school) {
				p.writeJSONRPCError(w, id, "no right for timetable", -8509)
				return
			}
			if b, ok := p.cachedClassBody(school, classID, pr.StartDate, pr.EndDate); ok {
				p.writeClassTimetable(w, school, requesterName, id, b, pr, true, true, http.StatusOK)
				return
			}
			key := p.classResponseKey(school, classID, pr.StartDate, pr.EndDate)
			b, status, err := p.fetchClassBody(key, key+"|"+requesterName, func() ([]byte, int, error) {
				bb, st, _, e := p.untis.RawIntern(school, p.untis.SchoolCookie(school), "getTimetable2017", body)
				return bb, st, e
			})
			if err != nil {
				p.writeJSONRPCError(w, id, "no right for timetable", -8509)
				return
			}
			p.writeClassTimetable(w, school, requesterName, id, b, pr, true, false, status)
			return
		}
	case "TEACHER", "ROOM", "SUBJECT":
		p.serveElementTimetable(w, r, school, id, pr, body)
		return
	default:
		b, status, _, err := p.untis.RawIntern(school, p.untis.SchoolCookie(school), "getTimetable2017", body)
		if err != nil {
			p.writeJSONRPCError(w, id, "no right for timetable", -8509)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(b)
		return
	}

	if classID == 0 {
		p.writeJSONRPCError(w, id, "no right for timetable", -8509)
		return
	}
	if !p.canViewClassAs(requester, school, classID, false) {
		p.writeJSONRPCError(w, id, "no right for timetable", -8509)
		return
	}
	ok, err := p.store.PoolContains(school, classID)
	if err != nil || !ok {
		p.writeJSONRPCError(w, id, "no right for timetable", -8509)
		return
	}
	owner, err := p.store.OwnerForClass(school, classID)
	if err != nil || owner == nil {
		p.writeJSONRPCError(w, id, "no right for timetable", -8509)
		return
	}

	if b, ok := p.cachedClassBody(school, classID, pr.StartDate, pr.EndDate); ok {
		p.writeClassTimetable(w, school, requesterName, id, b, pr, false, true, http.StatusOK)
		return
	}

	newBody := body
	if requester.Username != owner.Username {
		newBody, err = p.rewriteAuthForOwner(school, body, owner)
		if err != nil {
			p.writeJSONRPCError(w, id, "no right for timetable", -8509)
			return
		}
	}
	key := p.classResponseKey(school, classID, pr.StartDate, pr.EndDate)
	// This fetch runs under the class owner's auth, not the requester's, so it
	// is safe to share between concurrent viewers of the same class.
	b, status, err := p.fetchClassBody(key, key, func() ([]byte, int, error) {
		bb, st, _, e := p.untis.RawIntern(school, p.untis.SchoolCookie(school), "getTimetable2017", newBody)
		return bb, st, e
	})
	if err != nil {
		p.writeJSONRPCError(w, id, "no right for timetable", -8509)
		return
	}
	p.writeClassTimetable(w, school, requesterName, id, b, pr, false, false, status)
}

// withRequesterMasterData swaps the forwarded body's result.masterData for the
// requester's own view. Forwarding under the class owner's auth means upstream
// returns the owner's masterData, so a recon user who opens a pooled class gets
// a body with every teacher/room/subject displayAllowed=false and the app
// replaces its working picker catalog with that empty one.
func (p *Proxy) withRequesterMasterData(school, username string, b []byte) []byte {
	md := p.rewrittenMasterData(school, username)
	if md == nil {
		return b
	}
	var doc map[string]any
	if json.Unmarshal(b, &doc) != nil {
		return b
	}
	result, _ := doc["result"].(map[string]any)
	if result == nil {
		return b
	}
	result["masterData"] = md
	out, err := json.Marshal(doc)
	if err != nil {
		return b
	}
	return out
}

// serveRawFromBoostedSource serves timetable requests (CLASS/STUDENT/TEACHER/
// ROOM/SUBJECT) raw from the saved teacher accounts when the requester has the
// effective boosted-raw capability for this specific target/mode.
func (p *Proxy) serveRawFromBoostedSource(w http.ResponseWriter, school string, id json.RawMessage, requesterName string, requester *store.User, pr timetableParams, body []byte) bool {
	owner := p.boostedSource(school)
	if owner == nil {
		return false
	}
	// Class and personal timetables are viewer-neutral in this proxy: the
	// periods and master data come from the shared teacher source, and every
	// viewer-specific field (capabilities, events, the synthetic Technik class)
	// is applied after the body leaves the cache. So both can be answered from
	// the poller-warmed caches instead of paying for a teacher fetch on every
	// request. A miss below fills those same caches.
	switch pr.Type {
	case "CLASS":
		if b, ok := p.cachedClassBody(school, pr.ID, pr.StartDate, pr.EndDate); ok {
			p.writeBoostedClassTimetable(w, school, requesterName, id, b, requester, pr)
			return true
		}
	case "STUDENT":
		if b, ok := p.cachedStudentBody(school, pr.ID, pr.StartDate, pr.EndDate); ok {
			p.writeBoostedStudentTimetable(w, school, requesterName, id, b, requester, pr)
			return true
		}
	}
	var b []byte
	var status int
	var err error
	switch pr.Type {
	case "CLASS":
		var newBody []byte
		newBody, err = p.rewriteAuthForOwner(school, body, owner)
		if err != nil {
			p.writeJSONRPCError(w, id, "no right for timetable", -8509)
			return true
		}
		// The boosted source is shared by every boosted user, so the in-flight
		// fetch is safe to share too. A miss fills the same cache the pool path
		// and the poller use.
		key := p.classResponseKey(school, pr.ID, pr.StartDate, pr.EndDate)
		b, status, err = p.fetchClassBody(key, key, func() ([]byte, int, error) {
			bb, st, _, e := p.untis.RawIntern(school, p.untis.SchoolCookie(school), "getTimetable2017", newBody)
			return bb, st, e
		})
		if err == nil && !p.hasRawMasterData(school) {
			// Same rule as writeClassTimetable: keep the upstream masterData block
			// so a later cache hit can substitute the requester's own copy.
			p.cacheRawMasterData(school, b)
		}
	case "STUDENT":
		// A personal timetable is keyed by person, not by class: two students in
		// one class have different schedules. The fetch builds a canonical body
		// instead of replaying the client's, so the cached bytes never depend on
		// which app version made the first request.
		b, status, err = p.fetchBoostedStudent(school, owner, pr.ID, pr.StartDate, pr.EndDate)
	default:
		var newBody []byte
		newBody, err = p.rewriteAuthForOwner(school, body, owner)
		if err != nil {
			p.writeJSONRPCError(w, id, "no right for timetable", -8509)
			return true
		}
		b, status, _, err = p.untis.RawIntern(school, p.untis.SchoolCookie(school), "getTimetable2017", newBody)
	}
	if err != nil {
		p.writeJSONRPCError(w, id, "no right for timetable", -8509)
		return true
	}
	// A boosted user's own timetable is decorated with their events exactly as a
	// non-boosted student's would be. The raw teacher path normally returns
	// before any event code runs, which is why a boosted user previously saw
	// their lessons but none of their Technik appointments. Only the requester's
	// own STUDENT or CLASS timetable is touched; every other element the account
	// can read stays someone else's and carries no events.
	if p.ownsTimetable(requester, pr) {
		b = p.decorateStudentEvents(b, school, requesterName, pr.StartDate, pr.EndDate)
	}
	// A boosted coordinator still sees the appointments booked into a room or on
	// an organiser: the raw teacher timetable the account can read is kept, and
	// the matching events are added to it, exactly as serveElementTimetable does
	// for an unboosted techniker. The techniker permission is the gate, and only
	// the room and teacher surfaces carry it.
	if !p.ownsTimetable(requester, pr) && !(pr.Type == "TEACHER" && requester.PersonID == pr.ID) &&
		p.hasTechniker(requesterName) && (pr.Type == "ROOM" || pr.Type == "TEACHER") &&
		validDate(pr.StartDate) && validDate(pr.EndDate) && pr.StartDate <= pr.EndDate {
		if md := masterDataOf(b); md != nil {
			evs := p.elementEventPeriods(school, pr.Type, pr.ID, pr.StartDate, pr.EndDate, responseLocation(b), md)
			b = p.appendEventPeriods(b, school, requesterName, evs, 0)
		}
	}
	// The teacher account answers with its full capability set. Without the
	// editor flag the boosted user gets visibility, never write access.
	b = p.viewerBody(requesterName, b)
	b = p.injectTechnikClass(requesterName, b)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
	return true
}

// writeBoostedClassTimetable serves a class body from the shared class cache to a
// boosted viewer. It mirrors the decoration of the uncached boosted path: the
// cache carries no usable masterData for this viewer, events only ride along on
// the viewer's own timetable, and the synthetic Technik class is always present.
func (p *Proxy) writeBoostedClassTimetable(w http.ResponseWriter, school, viewer string, id json.RawMessage, raw []byte, requester *store.User, pr timetableParams) {
	b := p.renderCachedTimetable(school, viewer, idVal(id), raw, p.ownsTimetable(requester, pr), pr.StartDate, pr.EndDate)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// writeBoostedStudentTimetable serves a personal timetable from the shared
// caches to a boosted viewer. The cached body carries the fetching account's
// master data and capabilities, so both are replaced for this viewer; events
// ride along only when the request is for the viewer's own timetable.
func (p *Proxy) writeBoostedStudentTimetable(w http.ResponseWriter, school, viewer string, id json.RawMessage, raw []byte, requester *store.User, pr timetableParams) {
	b := p.renderCachedTimetable(school, viewer, idVal(id), raw, p.ownsTimetable(requester, pr), pr.StartDate, pr.EndDate)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// boostedStudentRequestBody builds the canonical getTimetable2017 body for a
// personal timetable. Only the fields that identify the request are sent: the
// client's timestamps would make otherwise identical requests produce
// different cache entries, and the auth block is injected by the caller.
func boostedStudentRequestBody(personID int64, start, end string) []byte {
	b, _ := json.Marshal(map[string]any{
		"id":      "untis-proxy",
		"jsonrpc": "2.0",
		"method":  "getTimetable2017",
		"params": []any{map[string]any{
			"id":        personID,
			"type":      "STUDENT",
			"startDate": start,
			"endDate":   end,
		}},
	})
	return b
}

// fetchBoostedStudent fetches one personal timetable through the boosted source
// account, collapsing concurrent identical requests into one upstream flight.
// A successful answer fills the exact-body cache (inside fetchClassBody), the
// raw master-data copy and the personal day cache, so the warmer and the first
// app open share the same warm state.
func (p *Proxy) fetchBoostedStudent(school string, owner *store.User, personID int64, start, end string) ([]byte, int, error) {
	started := time.Now()
	change := p.stateFor(school).timetableChangedAt(0)
	if started.Before(change) {
		started = change
	}
	key := timetableKeyAt(studentTimetableCacheKey(school, personID, start, end), change)
	b, status, err := p.fetchClassBody(key, key, func() ([]byte, int, error) {
		newBody, e := p.rewriteAuthForOwner(school, boostedStudentRequestBody(personID, start, end), owner)
		if e != nil {
			return nil, 0, e
		}
		bb, st, _, e := p.untis.RawIntern(school, p.untis.SchoolCookie(school), "getTimetable2017", newBody)
		if e == nil && st == http.StatusOK && len(bb) > 0 && jsonrpcError(bb) == "" {
			// Use the fetch start to keep a pre-change flight from warming the day cache.
			p.rememberStudentPeriods(school, personID, start, end, periodsFromBody(bb), started)
		}
		return bb, st, e
	})
	if err != nil || status != http.StatusOK || len(b) == 0 || jsonrpcError(b) != "" {
		return b, status, err
	}
	if !p.hasRawMasterData(school) {
		p.cacheRawMasterData(school, b)
	}
	return b, status, nil
}

// ownsTimetable reports whether a timetable request is for the requester's own
// schedule: their own student id, or their own class's id.
func (p *Proxy) ownsTimetable(requester *store.User, pr timetableParams) bool {
	if requester == nil {
		return false
	}
	switch pr.Type {
	case "STUDENT":
		return requester.PersonType == 5 && pr.ID == requester.PersonID
	case "CLASS":
		return requester.PersonType == 5 && pr.ID == requester.ClassID
	}
	return false
}

// boostedSource returns the most recently active saved teacher account
// (non-student with a replayable credential), or nil if none is available.
func (p *Proxy) boostedSource(school string) *store.User {
	sources, err := p.store.BoostedSourceAccounts(school)
	if err != nil || len(sources) == 0 {
		return nil
	}
	return sources[0]
}

// serveElementTimetable answers a TEACHER/ROOM/SUBJECT getTimetable2017 request
// by reconstructing the element's schedule from the pooled classes' timetables.
// Only elements that appear in pooled data are served; everything else gets the
// same -8509 the real server would return.
func (p *Proxy) serveElementTimetable(w http.ResponseWriter, r *http.Request, school string, id json.RawMessage, pr timetableParams, body []byte) {
	requesterName := pr.Auth.User
	if requesterName == "" {
		if u := p.sessionUser(r); u != nil {
			requesterName = u.Username
		}
	}
	if requesterName == "" {
		p.writeJSONRPCError(w, id, "not logged in", -8520)
		return
	}
	requester := p.authenticatedUpstreamRequester(r, school, requesterName, normalizedOTP(pr.Auth.OTP), pr.Auth.ClientTime)
	if requester == nil {
		p.writeJSONRPCError(w, id, "not logged in", -8520)
		return
	}
	// A user's own teacher timetable (their own person id) is stock WebUntis
	// behavior: forward it raw through their own account, never gated by recon.
	if pr.Type == "TEACHER" && requester.PersonID == pr.ID {
		b, status, err := p.escalatedIntern(school, requester, "getTimetable2017", body)
		if err != nil {
			p.writeJSONRPCError(w, id, "no right for timetable", -8509)
			return
		}
		b = p.viewerBody(requesterName, b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(b)
		return
	}
	// Event rows are attached to a room or teacher timetable only for a
	// techniker, and are served even when recon did not enable that element:
	// seeing the appointments booked into a room is what the techniker permission
	// grants. A non-techniker's response is byte-for-byte unchanged, and the
	// subject surface carries no events.
	techniker := p.hasTechniker(requester.Username)
	var err error
	var eventPeriods []map[string]any
	var md jsonObject
	if techniker && (pr.Type == "ROOM" || pr.Type == "TEACHER") &&
		validDate(pr.StartDate) && validDate(pr.EndDate) && pr.StartDate <= pr.EndDate {
		md = p.rewrittenMasterData(school, requesterName)
		eventPeriods = p.elementEventPeriods(school, pr.Type, pr.ID, pr.StartDate, pr.EndDate, p.schoolLocation(school), md)
	}
	// Reconstructed teacher/room/subject timetables are gated by per-target v2
	// reconstructed capabilities and recon availability/coverage.
	allowed := p.canViewElementRecon(requester, school, pr.Type)
	reconReady := allowed && p.stateFor(school).recon.has(pr.Type, pr.ID) &&
		pr.StartDate != "" && pr.EndDate != ""
	if !reconReady && len(eventPeriods) == 0 {
		p.writeJSONRPCError(w, id, "no right for timetable", -8509)
		return
	}
	var periods []map[string]any
	if reconReady {
		periods, err = p.elementPeriods(school, pr.Type, pr.ID, pr.StartDate, pr.EndDate)
		if err != nil {
			// A reconstruction failure must not hide the events a techniker is
			// entitled to; serve them alone rather than erroring out.
			if len(eventPeriods) == 0 {
				p.writeJSONRPCError(w, id, "no right for timetable", -8509)
				return
			}
			periods = nil
		}
	}
	periods = append(periods, eventPeriods...)
	rewriteCaps := p.periodCapRewriter(requesterName)
	for _, pd := range periods {
		rewriteCaps(pd)
	}
	out := map[string]any{
		"jsonrpc": "2.0",
		"id":      idVal(id),
		"result": map[string]any{
			"timetable": map[string]any{
				"displayableStartDate": pr.StartDate,
				"displayableEndDate":   pr.EndDate,
				"periods":              periods,
			},
		},
	}
	// The real server always includes result.masterData (with a fresh timeStamp)
	// in getTimetable2017 responses; the app uses it to detect that its cached
	// masterData is stale and refetch it. Without this the app keeps its old
	// cached copy where rooms/teachers have displayAllowed=false, so they never
	// appear. Embed the rewritten masterData with a bumped timestamp instead.
	if md == nil {
		md = p.rewrittenMasterData(school, requesterName)
	}
	if md != nil {
		// A period is placed by the elements it references, so the event is given
		// its subject/room/teacher elements before it is written.
		if len(eventPeriods) > 0 {
			attachEventElements(eventPeriods, md, p.roomOverrides(school))
		}
		// A holiday in the window would hide an event day the way it hides a
		// lesson week, so the event dates are cut out of the break list.
		stripHolidayDates(md, periodDates(eventPeriods))
		out["result"].(map[string]any)["masterData"] = md
	}
	w.Header().Set("Content-Type", "application/json")
	b, _ := json.Marshal(out)
	_, _ = w.Write(b)
}

// cacheRawMasterData stores the untouched getUserData2017 result body so
// displayAllowed can be recomputed per request.
func (p *Proxy) cacheRawMasterData(school string, body []byte) {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return
	}
	if result, _ := m["result"].(map[string]any); result != nil {
		if md, _ := result["masterData"].(map[string]any); md != nil {
			p.mdRawMu.Lock()
			if p.mdRaw == nil {
				p.mdRaw = map[string][]byte{}
			}
			p.mdRaw[school] = append([]byte(nil), body...)
			p.mdRawMu.Unlock()
			// A fresh copy invalidates every viewer's derived masterData.
			p.dropViewerMasterData(school)
			// Persist element names so `untisctl calendar create
			// --teacher|--room|--subject` can fuzzy-lookup by name. This used to
			// run inside the per-request rewrite, which meant hundreds of rows
			// rewritten on every timetable response; a fresh masterData copy is
			// the only time the names can actually change.
			p.persistElementNames(school, md)
			// A login carries the class catalogue too. Seed the class-name table
			// from it so naming the user's own class (and therefore the whole
			// first login on a fresh process) needs no separate getKlassen
			// round trip.
			p.seedClassNames(school, md)
			// A login has just delivered a fresh copy. Use it immediately so the
			// first timetable response does not wait for a refresh, and persist it
			// for the next restart.
			if md := parseMasterDataCache(body); md != nil {
				st := p.stateFor(school)
				st.mdMu.Lock()
				st.md = md
				st.mdNext = time.Now().Add(masterDataTTL)
				st.mdMu.Unlock()
			}
			_ = p.store.SetSetting(masterDataSettingPrefix+school, string(body))
			return
		}
	}
}

// rewrittenMasterData returns the cached masterData for a school with
// displayAllowed stamped for that specific user and a timeStamp bumped so
// clients treat it as newer than anything they cached before. Recomputing per
// request is what makes a granted or revoked recon permission take effect
// without a fresh login, and keeps a boosted user's flags out of everyone
// else's menus.
func (p *Proxy) rewrittenMasterData(school, username string) map[string]any {
	var classes []store.Class
	view, _ := p.catalogueAccess(school, username)
	if view.usesPool() {
		classes, _ = p.store.Pool(school)
	}
	return p.masterDataForView(school, view, classes)
}

func (p *Proxy) masterDataForView(school string, view catalogueAccess, classes []store.Class) map[string]any {
	p.mdRawMu.Lock()
	raw := p.mdRaw[school]
	p.mdRawMu.Unlock()
	if len(raw) == 0 {
		return nil
	}
	var envelope struct {
		Result struct {
			MasterData map[string]any `json:"masterData"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Result.MasterData == nil {
		return nil
	}
	md := envelope.Result.MasterData
	p.applyCatalogue(school, md, view, classes)
	md["timeStamp"] = time.Now().UnixMilli()
	return md
}

// maxViewerMasterDataEntries bounds the per-viewer masterData cache. A working
// set is one entry per signed-in user; the cap only matters after many
// permission/pool variants accumulated in a long-running process.
const maxViewerMasterDataEntries = 128

// dropViewerMasterData forgets every rewritten masterData for a school. It is
// called when a fresh raw copy arrives: the display flags and names derived
// from the old copy are no longer authoritative.
func (p *Proxy) dropViewerMasterData(school string) {
	prefix := school + "\x00"
	p.mdViewMu.Lock()
	for k := range p.mdView {
		if strings.HasPrefix(k, prefix) {
			delete(p.mdView, k)
		}
	}
	p.mdViewMu.Unlock()
}

// viewerMasterDataBytes returns the viewer's masterData object as JSON,
// caching the expensive rewrite across requests. Every input that can change
// the result is part of the key: the user, their individual catalogue
// permissions, and the pooled class set when it affects visibility.
func (p *Proxy) viewerMasterDataBytes(school, username string) []byte {
	if school == "" || username == "" {
		return nil
	}
	view, err := p.catalogueAccess(school, username)
	if err != nil {
		return nil
	}
	var classes []store.Class
	if view.usesPool() {
		classes, err = p.store.Pool(school)
		if err != nil {
			return marshalViewerMasterData(p.masterDataForView(school, view, nil))
		}
	}
	if view.usesRecon() {
		// The set of reconstructed elements can grow between requests.
		return marshalViewerMasterData(p.masterDataForView(school, view, classes))
	}
	var key strings.Builder
	fmt.Fprintf(&key, "%s\x00%s\x00%v\x00", school, username, view)
	for _, class := range classes {
		key.WriteString(strconv.FormatInt(class.ID, 10))
		key.WriteByte(',')
	}
	k := key.String()
	p.mdViewMu.Lock()
	if b, ok := p.mdView[k]; ok {
		p.mdViewMu.Unlock()
		return b
	}
	p.mdViewMu.Unlock()
	b := marshalViewerMasterData(p.masterDataForView(school, view, classes))
	if b == nil {
		return nil
	}
	p.mdViewMu.Lock()
	if len(p.mdView) >= maxViewerMasterDataEntries {
		p.mdView = map[string][]byte{}
	}
	p.mdView[k] = b
	p.mdViewMu.Unlock()
	return b
}

func marshalViewerMasterData(md map[string]any) []byte {
	if md == nil {
		return nil
	}
	b, err := json.Marshal(md)
	if err != nil {
		return nil
	}
	return b
}

// refreshMasterTimestamp advances the timeStamp inside a cached masterData
// object without decoding it. Bumping the stamp is what tells a client that
// already holds a copy to re-read the element lists, so every response must
// carry a current one.
func refreshMasterTimestamp(md []byte) []byte {
	const marker = `"timeStamp":`
	i := bytes.Index(md, []byte(marker))
	if i < 0 {
		return md
	}
	j := i + len(marker)
	k := j
	if k < len(md) && md[k] == '-' {
		k++
	}
	for k < len(md) && md[k] >= '0' && md[k] <= '9' {
		k++
	}
	if k == j {
		return md
	}
	out := make([]byte, 0, len(md)+16)
	out = append(out, md[:j]...)
	out = strconv.AppendInt(out, time.Now().UnixMilli(), 10)
	out = append(out, md[k:]...)
	return out
}

// applyViewerCaps rewrites the capability list of every period in a timetable
// object. The editor flag is resolved once for the whole response instead of
// once per lesson. A timetable with no periods is reported as unchanged so the
// caller keeps the original bytes.
func (p *Proxy) applyViewerCaps(username string, ttRaw []byte) ([]byte, bool) {
	var tt map[string]json.RawMessage
	if json.Unmarshal(ttRaw, &tt) != nil {
		return nil, false
	}
	periodsRaw, ok := tt["periods"]
	if !ok {
		return nil, false
	}
	var periods []json.RawMessage
	if json.Unmarshal(periodsRaw, &periods) != nil || len(periods) == 0 {
		return nil, false
	}
	rewriteCaps := p.periodCapRewriter(username)
	for i, raw := range periods {
		var pd map[string]any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if decoder.Decode(&pd) == nil && pd != nil {
			rewriteCaps(pd)
			updated, err := json.Marshal(pd)
			if err != nil {
				return nil, false
			}
			periods[i] = updated
		}
	}
	pb, err := json.Marshal(periods)
	if err != nil {
		return nil, false
	}
	tt["periods"] = pb
	out, err := json.Marshal(tt)
	if err != nil {
		return nil, false
	}
	return out, true
}

// renderCachedTimetable applies every viewer-specific part of a cached body in
// one pass: the requester's masterData, the request id, per-viewer
// capabilities, and — for the viewer's own timetable — personal events.
//
// The masterData is spliced in as raw JSON, so the 300 KB element catalogue is
// never decoded. The old path decoded and re-encoded the whole response once
// for the masterData swap, once for the id, and once for the capabilities,
// which dominated a warm request.
func (p *Proxy) renderCachedTimetable(school, viewer string, id any, raw []byte, own bool, from, to string) []byte {
	var env map[string]json.RawMessage
	if json.Unmarshal(raw, &env) != nil {
		return raw
	}
	resultRaw, ok := env["result"]
	if !ok {
		return raw
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(resultRaw, &result) != nil {
		return raw
	}
	if md := p.viewerMasterDataBytes(school, viewer); len(md) > 0 {
		result["masterData"] = refreshMasterTimestamp(md)
	}
	if ttRaw, ok := result["timetable"]; ok {
		if b, ok := p.applyViewerCaps(viewer, ttRaw); ok {
			result["timetable"] = b
		}
	}
	if id != nil {
		if b, err := json.Marshal(id); err == nil {
			env["id"] = b
		}
	}
	res, err := json.Marshal(result)
	if err != nil {
		return raw
	}
	env["result"] = res
	out, err := json.Marshal(env)
	if err != nil {
		return raw
	}
	if own {
		out = p.decorateStudentEvents(out, school, viewer, from, to)
	}
	return out
}

// rewriteAuthForOwner replaces the auth block in a getTimetable2017 request with
// a fresh OTP for the class owner, so the real server serves the class timetable.
func (p *Proxy) rewriteAuthForOwner(school string, body []byte, owner *store.User) ([]byte, error) {
	if owner == nil || p.userSchool(owner, p.opts.School) != school {
		return nil, store.ErrAccountSchool
	}
	var req map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&req); err != nil {
		return nil, err
	}
	params, ok := req["params"].([]any)
	if !ok || len(params) == 0 {
		return nil, fmt.Errorf("no params")
	}
	p0, ok := params[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("bad param")
	}
	otp, err := p.timetableOwnerOTP(school, owner)
	if err != nil {
		return nil, err
	}
	p0["auth"] = map[string]any{
		"user":       owner.Username,
		"otp":        otp,
		"clientTime": time.Now().UnixMilli(),
	}
	return json.Marshal(req)
}

func (p *Proxy) timetableOwnerOTP(school string, owner *store.User) (string, error) {
	if owner == nil || p.userSchool(owner, p.opts.School) != school {
		return "", store.ErrAccountSchool
	}
	var secret string
	switch owner.Method {
	case "key":
		secret = owner.Password
		if secret == "" {
			secret, _, _ = p.store.SchoolCredential(school, owner.Username)
		}
	default:
		secBody, _ := json.Marshal(map[string]any{
			"id": "untis-proxy", "jsonrpc": "2.0", "method": "getAppSharedSecret",
			"params": []any{map[string]any{"userName": owner.Username, "password": owner.Password}},
		})
		b, _, _, err := p.untis.RawIntern(school, "", "getAppSharedSecret", secBody)
		if err != nil {
			return "", err
		}
		var resp struct {
			Result string `json:"result"`
		}
		if err := json.Unmarshal(b, &resp); err != nil || resp.Result == "" {
			return "", fmt.Errorf("no shared secret for %s", owner.Username)
		}
		secret = resp.Result
	}
	otp := untis.TOTP(secret)
	if otp == "" {
		return "", fmt.Errorf("no valid replay key")
	}
	// Every credential-backed upstream pull funnels through here. Stamp the
	// account's last-pull time so the dashboard can show it next to last login.
	_ = p.store.TouchPull(owner.Username)
	return otp, nil
}

// redactBody returns a body safe to write to the log. The proxy's intern
// endpoint carries live credentials — a TOTP `otp`, a replay `key`, a
// `password`, a shared `secret` — so every value under one of those keys is
// replaced before it reaches a log file or journal. Anything that is not valid
// JSON is not printed at all: a malformed body could still embed a secret in a
// form this function cannot recognise.
func redactBody(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return "<non-json body of " + strconv.Itoa(len(body)) + " bytes>"
	}
	redactValue(v)
	out, err := json.Marshal(v)
	if err != nil {
		return "<body of " + strconv.Itoa(len(body)) + " bytes>"
	}
	return string(out)
}

// redactValue walks decoded JSON and blanks the value of any key that names a
// credential.
func redactValue(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if secretJSONKey(k) {
				t[k] = "***"
				continue
			}
			redactValue(val)
		}
	case []any:
		for _, e := range t {
			redactValue(e)
		}
	}
}

// secretJSONKey reports whether a JSON key names a credential. The auth block
// uses "otp"; the login key field is "key"; app secret capture uses "password"
// and "secret".
func secretJSONKey(k string) bool {
	switch strings.ToLower(k) {
	case "otp", "key", "password", "secret":
		return true
	}
	return false
}
