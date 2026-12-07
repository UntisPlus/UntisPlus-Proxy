package proxy

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"untis-proxy/internal/access"
	"untis-proxy/internal/session"
	"untis-proxy/internal/store"
	"untis-proxy/internal/untis"
)

// masterDataSettingPrefix keys the persisted copies of the raw getUserData2017
// result body in the settings table, so masterData survives a restart and the
// first request of a fresh process does not have to invent element ids.
const masterDataSettingPrefix = "masterdata_raw:"

type Options struct {
	School string
	TTL    time.Duration
	// ReconRefreshDays is how stale a class's recon scan horizon may get before
	// the next scan re-enumerates it. 0 means defaultReconRefresh.
	ReconRefreshDays int
	// ForceRescan re-enumerates every pooled class from the year start on the
	// next scan instead of resuming from the stored horizon.
	ForceRescan bool
	// LoginMaxAttempts is how many rejected logins a key may accumulate inside
	// LoginWindow before it is locked out. Zero means the default; set
	// LoginRateLimitOff to disable limiting entirely.
	LoginMaxAttempts int
	// LoginRateLimitOff disables login throttling even if LoginMaxAttempts is
	// set, so an operator can explicitly pass 0 without it meaning "default".
	LoginRateLimitOff bool
	// LoginWindow is the failure-counting window and the lockout duration.
	LoginWindow time.Duration
	// TechnikFullHistory makes the synthetic Technik aggregate ignore the
	// request range and return every stored event. Off by default because the
	// response grows with the whole event history.
	TechnikFullHistory bool
	// OutageVerifyPings is how many extra upstream probe attempts the outage
	// detector makes when a school's poll health first appears down, to confirm
	// the failure is not a transient packet loss or blip before starting the
	// alert debounce. Zero means use the default (5); negative disables extra
	// verification probes.
	OutageVerifyPings int
	// TrustedProxies is a comma/space-separated list of proxy IPs and/or CIDRs
	// (e.g. "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16"). When the direct peer is
	// trusted, the real client IP is taken from forwarded headers (X-Forwarded-
	// For / X-Real-IP) so rate limiting and logging see the actual client behind
	// a reverse proxy. When empty, forwarded headers are ignored.
	TrustedProxies string
	// AdminIPAllowlist overrides the database policy when set at startup.
	AdminIPAllowlist *access.IPAllowlist
}

type Proxy struct {
	releaseChecker   *releaseChecker
	analyticsLimiter *attemptLimiter
	analyticsSlots   chan struct{}
	store            *store.Store
	untis            *untis.Client
	sessions         *session.Manager
	opts             Options
	tt               *ttCache
	classDays        *classDayCache
	studentDays      *classDayCache
	ownStudentDays   *classDayCache // fetched with the student's own upstream credentials
	outboxWake       chan struct{}

	// flights collapses concurrent cold class fetches. Only the leader talks to
	// upstream; followers reuse its body (and thereby the cache entry it writes).
	flightMu sync.Mutex
	flights  map[string]*classFetchCall

	// mdRaw caches the *unmodified* getUserData2017 result body per school.
	// displayAllowed is stamped per request from it, so permission changes
	// apply without a re-login and one user's grants never leak into another
	// user's element menus.
	mdRawMu sync.Mutex
	mdRaw   map[string][]byte

	// mdView caches the already-rewritten masterData object per viewer. The key
	// carries the permissions and the pooled class set, so a grant, revocation
	// or pool change simply misses instead of serving stale flags. Entries are
	// dropped when a fresh raw masterData arrives.
	mdViewMu sync.Mutex
	mdView   map[string][]byte

	hub *notifyHub

	// schools holds per-school live state (klasses, recon, master data).
	schoolsMu   sync.Mutex
	schools     map[string]*schoolState
	reconActive map[string]bool

	// rescanReq is set by RequestRescan so the next StartRecon sweep ignores
	// the stored horizons and re-enumerates every class.
	rescanReq atomic.Bool

	// absenceDiag throttles the "found no absence list" log, so an unexpected
	// response shape is reported occasionally instead of on every request.
	absenceDiag *absenceDiagnostics

	// loginAccountLimit and loginIPLimit blunt online credential guessing. They
	// are per-process because the deployment is one process; a successful login
	// clears only the account counter.
	loginAccountLimit *attemptLimiter
	loginIPLimit      *attemptLimiter

	// outageVerifyPings is the number of extra upstream probe attempts made by
	// the outage detector when a school first appears down, to avoid false
	// alerts from transient packet loss or blips.
	outageVerifyPings int

	trustedProxiesMu  sync.RWMutex
	trustedProxiesRaw string
	trustedProxyNets  []*net.IPNet
}

// RequestRescan makes the next recon sweep re-enumerate every pooled class
// from the year start instead of resuming from the stored scan horizon.
func (p *Proxy) RequestRescan() { p.rescanReq.Store(true) }

// schoolState is the per-school live state (caches included) so a single
// process can serve many Untis schools with independent pooling, recon and
// master data.
type schoolState struct {
	school string

	klMu    sync.Mutex
	klasses map[int64]string
	klAt    time.Time

	// poll tracks change-detector health for this school so /healthz and
	// /metrics can report a stale upstream instead of a silent dead poller.
	pollMu      sync.Mutex
	pollRuns    int64
	pollChanges int64
	pollFails   int64
	lastPoll    time.Time
	lastPollOK  time.Time
	classPolls  map[int64]classPollResult
	pollRunning atomic.Bool

	timetableMu      sync.RWMutex
	lastClassChange  map[int64]time.Time
	lastSchoolChange time.Time
	reconRunning     atomic.Bool

	recon *elementDB

	mdMu   sync.Mutex
	md     *masterDataCache
	mdNext time.Time
	// mdLoading is held while an upstream refresh is in flight, so a slow or
	// failed server cannot turn every request into its own fetch. mdDone is
	// closed when that refresh finishes.
	mdLoading bool
	mdDone    chan struct{}
}

type schoolKey string

// masterDataCache holds name lookups from getUserData2017 masterData, used to
// render the weekly REST response's element descriptors.
type masterDataCache struct {
	teachers map[int64]string
	rooms    map[int64]string
	subjects map[int64]string
	klassen  map[int64]string
	// absenceReasons resolves an absence's absenceReasonId to readable text, so a
	// client does not have to show the raw two-digit code.
	absenceReasons map[int64]string
}

func New(st *store.Store, uc *untis.Client, sm *session.Manager, opts Options) *Proxy {
	if opts.TTL <= 0 {
		opts.TTL = 5 * time.Minute
	}
	loginMax := opts.LoginMaxAttempts
	if loginMax <= 0 {
		loginMax = defaultLoginMaxAttempts
	}
	loginWindow := opts.LoginWindow
	if loginWindow <= 0 {
		loginWindow = defaultLoginWindow
	}
	if opts.LoginRateLimitOff {
		loginMax = 0
	}
	p := &Proxy{
		releaseChecker:   newReleaseChecker(),
		analyticsLimiter: newAttemptLimiter(6, time.Minute), analyticsSlots: make(chan struct{}, 2),
		store:          st,
		untis:          uc,
		sessions:       sm,
		opts:           opts,
		tt:             newTTCache(opts.TTL),
		classDays:      newClassDayCache(),
		studentDays:    newClassDayCache(),
		ownStudentDays: newClassDayCache(),
		outboxWake:     make(chan struct{}, 1),
		mdView:         map[string][]byte{},
		hub:            newNotifyHub(),
		schools:        map[string]*schoolState{},
		absenceDiag:    &absenceDiagnostics{},

		loginAccountLimit: newAttemptLimiter(loginMax, loginWindow),
		loginIPLimit:      newAttemptLimiter(loginMax*3, loginWindow),
	}
	verifyPings := opts.OutageVerifyPings
	switch {
	case verifyPings == 0:
		verifyPings = 5
	case verifyPings < 0:
		verifyPings = 0
	}
	p.outageVerifyPings = verifyPings
	if err := p.SetTrustedProxies(opts.TrustedProxies); err != nil {
		log.Printf("trusted proxies config: %v", err)
	}
	// Settings override (onboarding/runtime config) takes precedence when set.
	if v, ok, err := st.GetSetting(store.SettingTrustedProxies); err == nil && ok && strings.TrimSpace(v) != "" {
		if err := p.SetTrustedProxies(v); err != nil {
			log.Printf("trusted proxies setting: %v", err)
		}
	}
	// The raw masterData of every known school survives a restart, so the first
	// timetable request after a restart (before a fresh login) still resolves
	// real element names and ids. Entries that do not parse are dropped: serving
	// a corrupt body would be worse than serving a synthetic one.
	if settings, err := st.SettingsByPrefix(masterDataSettingPrefix); err == nil {
		mdRaw := map[string][]byte{}
		for key, val := range settings {
			candidate := []byte(val)
			var probe map[string]any
			if json.Unmarshal(candidate, &probe) != nil {
				continue
			}
			mdRaw[strings.TrimPrefix(key, masterDataSettingPrefix)] = candidate
		}
		if len(mdRaw) > 0 {
			p.mdRaw = mdRaw
		}
	}
	return p
}

// stateFor returns the per-school live state, creating it on first use and
// registering the school in the DB. Request paths that resolve `school` call
// this so a brand-new school (login from a school never seen before)
// auto-registers with its own pool, recon and master data.
func (p *Proxy) stateFor(school string) *schoolState {
	if school == "" {
		school = p.opts.School
	}
	p.schoolsMu.Lock()
	defer p.schoolsMu.Unlock()
	st, ok := p.schools[school]
	if ok {
		return st
	}
	st = &schoolState{school: school, klasses: map[int64]string{}}
	st.recon = newElementDB()
	p.schools[school] = st
	if elems, err := p.store.LoadReconElements(school); err == nil && len(elems) > 0 {
		st.recon.seedFrom(elems)
	}
	_ = p.store.UpsertSchool(school)
	log.Printf("[multi-school] auto-registered school %q", school)
	return st
}

// isNewSchool reports whether a school has never been registered before,
// without registering it (login handlers use this to decide whether to kick
// off a fresh recon scan).
func (p *Proxy) isNewSchool(school string) bool {
	known, err := p.store.KnownSchool(school)
	return err == nil && !known
}

// forgetSchool drops a school's live state after its registration row is
// deleted, so a later re-registration starts from the database rather than from
// an orphaned in-memory pool.
func (p *Proxy) forgetSchool(school string) {
	p.schoolsMu.Lock()
	delete(p.schools, school)
	p.schoolsMu.Unlock()
}

// schoolAdmitted reports whether a school may be served. The configured default
// school is always admitted so an admin cannot lock the deployment out of
// itself; every other school is refused when its row is blocked or, for a school
// that has never registered, when auto-registration has been switched off.
func (p *Proxy) schoolAdmitted(school string) bool {
	if school == "" {
		school = p.opts.School
	}
	if school == p.opts.School {
		return true
	}
	info, err := p.store.SchoolInfo(school)
	if err != nil {
		// Fail closed: an unreadable access decision must not accidentally open
		// a blocked school.
		return false
	}
	if info != nil {
		return !info.Blocked
	}
	allow, err := p.store.AllowNewSchools()
	if err != nil {
		return false
	}
	return allow
}

// gateSchools enforces schoolAdmitted before a public handler runs. It looks at
// the explicit ?school= first, then at the school of the authenticated session,
// so blocking a school cuts off both new logins and requests from an existing
// session. Admin routes are exempt: an admin must still be able to unblock a
// school from the dashboard. The versioned feed checks admission in its own
// handler so it can return its JSON error contract. The spec is public.
func (p *Proxy) gateSchools(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/favicon.png" || r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/") ||
			r.URL.Path == openAPIV1Path || r.URL.Path == timetableChangesV1Path {
			next.ServeHTTP(w, r)
			return
		}
		school := r.URL.Query().Get("school")
		if school == "" {
			if u := p.sessionUser(r); u != nil && u.School != "" {
				school = u.School
			}
		}
		if school != "" && !p.schoolAdmitted(school) {
			log.Printf("[access] refused school %q for %s %s", school, r.Method, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-8530,"message":"school not allowed"}}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// schoolYearRange mirrors the server's schoolYear helper so login-triggered
// recon scans (and any future per-school scans) use the same German school year
// bounds as the boot-time scan.
func schoolYearRange(now time.Time) (string, string) {
	start := time.Date(now.Year(), time.August, 1, 0, 0, 0, 0, now.Location())
	if now.Month() < time.August {
		start = start.AddDate(-1, 0, 0)
	}
	end := start.AddDate(1, 0, 0).AddDate(0, 0, -1)
	return start.Format("2006-01-02"), end.Format("2006-01-02")
}

// ensureReconScan starts a per-school background recon enumeration if the
// school's pool is non-empty. It is safe to call concurrently and idempotent
// per school. login/augment paths call it so a school that logs in for the
// first time gets its teacher/room/subject set populated automatically.
func (p *Proxy) ensureReconScan(school string) {
	if !p.store.FeatureEnabled(school, "reconstruction") {
		return
	}
	classes, err := p.store.Pool(school)
	if err != nil || len(classes) == 0 {
		return
	}
	if school == p.opts.School {
		return // owned by StartRecon at boot
	}
	p.schoolsMu.Lock()
	_, active := p.reconActive[school]
	if !active {
		if p.reconActive == nil {
			p.reconActive = map[string]bool{}
		}
		p.reconActive[school] = true
	}
	p.schoolsMu.Unlock()
	if active {
		return
	}
	now := time.Now()
	ys, ye := schoolYearRange(now)
	log.Printf("[multi-school] starting recon for newly-logged-in school %q", school)
	p.StartRecon(school, ys, ye)
}

// masterDataTTL is how long an in-memory masterData copy is considered fresh.
// Once it lapses the old copy is still served while one background refresh runs;
// a request never waits for this data when any copy exists.
const masterDataTTL = time.Hour

// masterData returns cached masterData name maps.
//
// The persisted raw body is the source of truth after a restart. It is parsed
// synchronously (cheap, local) and served immediately; the upstream refresh
// happens in the background. Before this, the first request after every process
// start performed a synchronous getUserData2017 while holding mdMu, so every
// concurrent request queued behind one network round trip.
func (p *Proxy) masterData(school string) *masterDataCache {
	st := p.stateFor(school)
	now := time.Now()

	st.mdMu.Lock()
	if st.md != nil {
		md := st.md
		if now.After(st.mdNext) && !st.mdLoading {
			p.startMasterRefreshLocked(st)
		}
		st.mdMu.Unlock()
		return md
	}
	st.mdMu.Unlock()

	if md := p.masterDataFromRaw(school); md != nil {
		st.mdMu.Lock()
		if st.md == nil {
			st.md = md
			st.mdNext = now.Add(masterDataTTL)
		}
		md = st.md
		st.mdMu.Unlock()
		// The persisted copy can be old; refresh it without making the caller wait.
		p.startMasterRefresh(school)
		return md
	}

	return p.loadMasterDataSync(school)
}

// startMasterRefresh schedules one background refresh if none is running.
func (p *Proxy) startMasterRefresh(school string) {
	st := p.stateFor(school)
	st.mdMu.Lock()
	p.startMasterRefreshLocked(st)
	st.mdMu.Unlock()
}

// startMasterRefreshLocked must be called with st.mdMu held.
func (p *Proxy) startMasterRefreshLocked(st *schoolState) {
	if st.mdLoading {
		return
	}
	st.mdLoading = true
	st.mdDone = make(chan struct{})
	done := st.mdDone
	go func() {
		p.loadMasterData(st, done)
	}()
}

// loadMasterDataSync is the cold-start path for a school with neither a cached
// copy nor a persisted raw body. Concurrent callers wait for the one fetch; the
// mutex is never held across the network call.
func (p *Proxy) loadMasterDataSync(school string) *masterDataCache {
	st := p.stateFor(school)
	st.mdMu.Lock()
	if st.md != nil {
		md := st.md
		st.mdMu.Unlock()
		return md
	}
	if st.mdLoading {
		done := st.mdDone
		st.mdMu.Unlock()
		<-done
		st.mdMu.Lock()
		md := st.md
		st.mdMu.Unlock()
		return md
	}
	st.mdLoading = true
	st.mdDone = make(chan struct{})
	done := st.mdDone
	st.mdMu.Unlock()

	p.loadMasterData(st, done)
	st.mdMu.Lock()
	md := st.md
	st.mdMu.Unlock()
	return md
}

// loadMasterData performs one upstream refresh and resolves waiters. A failed
// refresh leaves the previous copy in place.
func (p *Proxy) loadMasterData(st *schoolState, done chan struct{}) {
	md := p.fetchMasterData(st.school)
	st.mdMu.Lock()
	if md != nil {
		st.md = md
		st.mdNext = time.Now().Add(masterDataTTL)
	}
	st.mdLoading = false
	st.mdDone = nil
	st.mdMu.Unlock()
	close(done)
}

// masterDataFromRaw parses the persisted getUserData2017 body without any I/O
// beyond the in-memory copy.
func (p *Proxy) masterDataFromRaw(school string) *masterDataCache {
	p.mdRawMu.Lock()
	raw := p.mdRaw[school]
	var copied []byte
	if len(raw) > 0 {
		copied = append([]byte(nil), raw...)
	}
	p.mdRawMu.Unlock()
	if len(copied) == 0 {
		return nil
	}
	return parseMasterDataCache(copied)
}

// fetchMasterData asks upstream for one school's master data. It is the only
// network call in this path.
func (p *Proxy) fetchMasterData(school string) *masterDataCache {
	u, err := p.store.AnyUser(school)
	if err != nil || u == nil {
		return nil
	}
	body, _ := json.Marshal(map[string]any{
		"id": "untis-proxy-md", "jsonrpc": "2.0", "method": "getUserData2017",
		"params": []any{map[string]any{
			"elementId": 0, "deviceOs": "AND", "deviceOsVersion": "",
			"auth": map[string]any{"user": u.Username},
		}},
	})
	newBody, err := p.rewriteAuthForOwner(school, body, u)
	if err != nil {
		return nil
	}
	b, _, err := p.escalatedIntern(school, u, "getUserData2017", newBody)
	if err != nil {
		return nil
	}
	md := parseMasterDataCache(b)
	if md == nil {
		return nil
	}
	// Keep the raw body for displayAllowed recomputation and persist it so the
	// next restart starts warm.
	p.cacheRawMasterData(school, b)
	_ = p.store.SaveMasterNames(school, "TEACHER", md.teachers)
	_ = p.store.SaveMasterNames(school, "ROOM", md.rooms)
	_ = p.store.SaveMasterNames(school, "SUBJECT", md.subjects)
	_ = p.store.SaveMasterNames(school, "CLASS", md.klassen)
	return md
}

// parseMasterDataCache converts an upstream getUserData2017 body into the name
// maps the serving paths use. A body that does not carry masterData is nil;
// callers then keep whatever they already had.
func parseMasterDataCache(b []byte) *masterDataCache {
	var resp struct {
		Result struct {
			MasterData struct {
				Teachers []struct {
					ID   int64  `json:"id"`
					Name string `json:"name"`
				} `json:"teachers"`
				Rooms []struct {
					ID   int64  `json:"id"`
					Name string `json:"name"`
				} `json:"rooms"`
				Subjects []struct {
					ID       int64  `json:"id"`
					Name     string `json:"name"`
					LongName string `json:"longName"`
				} `json:"subjects"`
				Klassen []struct {
					ID   int64  `json:"id"`
					Name string `json:"name"`
				} `json:"klassen"`
				AbsenceReasons []struct {
					ID          int64  `json:"id"`
					Name        string `json:"name"`
					LongName    string `json:"longName"`
					Text        string `json:"text"`
					DisplayText string `json:"displayText"`
				} `json:"absenceReasons"`
			} `json:"masterData"`
		} `json:"result"`
	}
	if json.Unmarshal(b, &resp) != nil {
		return nil
	}
	src := resp.Result.MasterData
	if len(src.Teachers) == 0 && len(src.Rooms) == 0 && len(src.Subjects) == 0 &&
		len(src.Klassen) == 0 && len(src.AbsenceReasons) == 0 {
		return nil
	}
	md := &masterDataCache{
		teachers:       map[int64]string{},
		rooms:          map[int64]string{},
		subjects:       map[int64]string{},
		klassen:        map[int64]string{},
		absenceReasons: map[int64]string{},
	}
	for _, t := range src.Teachers {
		md.teachers[t.ID] = t.Name
	}
	for _, r := range src.Rooms {
		md.rooms[r.ID] = r.Name
	}
	for _, s := range src.Subjects {
		// The school server sends a short code in "name" ("M3") and the readable
		// title in "longName" ("Mathematik 3"). Everything user-facing — iCal
		// summaries, the week page, the admin element list — wants the long one.
		name := s.Name
		if s.LongName != "" {
			name = s.LongName
		}
		md.subjects[s.ID] = name
	}
	for _, k := range src.Klassen {
		md.klassen[k.ID] = k.Name
	}
	for _, r := range src.AbsenceReasons {
		// The reason objects name themselves differently across Untis versions, so
		// the first non-empty text field wins. An empty catalogue only costs the
		// client the readable reason, never the absence itself.
		for _, candidate := range []string{r.LongName, r.DisplayText, r.Text, r.Name} {
			if candidate != "" {
				md.absenceReasons[r.ID] = candidate
				break
			}
		}
	}
	return md
}

// maxRequestBodyBytes bounds every request body the proxy will read. The
// JSON-RPC bodies are a few hundred bytes; 1 MiB leaves generous headroom while
// stopping a slow or oversized upload from pinning a connection and a buffer
// until the read timeout. Reads over the cap fail, which the handlers already
// report as a bad request.
const maxRequestBodyBytes = 1 << 20

// contentSecurityPolicy locks the served HTML down to same-origin resources.
// The admin dashboard and the week page use inline script and style, so
// 'unsafe-inline' has to stay for them to run; everything else — remote
// scripts, objects, framing, base-tag rewriting — is refused. A response that
// carries this header is a document; the JSON-RPC and SSE bodies ignore it.
const contentSecurityPolicy = "default-src 'self'; img-src 'self' data:; " +
	"style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; " +
	"connect-src 'self'; font-src 'self' data:; base-uri 'none'; " +
	"form-action 'self'; frame-ancestors 'none'; object-src 'none'"

func (p *Proxy) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", p.handleRoot)
	mux.HandleFunc("GET /favicon.png", serveFavicon)
	mux.HandleFunc("GET /setup", p.handleSetupPublic)
	mux.HandleFunc("/WebUntis/jsonrpc.do", p.handleJSONRPC)
	mux.HandleFunc("/WebUntis/jsonrpc_intern.do", p.handleJSONRPCIntern)
	mux.HandleFunc("/WebUntis/api/", p.handleREST)
	mux.HandleFunc("/status", p.handleStatus)
	mux.HandleFunc("/healthz", p.handleHealthz)
	mux.HandleFunc("/me", p.handleMe)
	mux.HandleFunc("POST /api/calendar/token", p.handleCalendarToken)
	mux.HandleFunc("GET /api/calendar/options", p.handleCalendarOptions)
	mux.HandleFunc("GET /api/calendar/tokens", p.handleCalendarTokens)
	mux.HandleFunc("GET /api/calendar/{token}", p.handleCalendarICS)
	mux.HandleFunc("DELETE /api/calendar/{token}", p.handleCalendarDelete)
	mux.HandleFunc("PATCH /api/calendar/{token}", p.handleCalendarUpdate)
	mux.HandleFunc("POST /api/calendar/{token}/rotate", p.handleCalendarRotate)
	mux.HandleFunc("GET /week/{token}", p.handleWeekPage)
	mux.HandleFunc("GET /api/timetable/changes", p.handleTimetableChanges)
	mux.HandleFunc("GET "+timetableChangesV1Path, p.handleTimetableChangesV1)
	mux.HandleFunc("GET "+openAPIV1Path, serveOpenAPIV1)
	mux.HandleFunc("GET /api/timetable/stream", p.handleTimetableStream)
	mux.HandleFunc("GET /api/notifications/options", p.handleNotificationOptions)
	mux.HandleFunc("/api/webhooks", p.handleSubsWebhooks)
	mux.HandleFunc("/api/webhooks/", p.handleSubsWebhooks)
	mux.HandleFunc("/api/ntfy", p.handleSubsNtfy)
	mux.HandleFunc("/api/ntfy/", p.handleSubsNtfy)
	// Proxy-local homework completion. Both are session-scoped and take the
	// viewer from the session only.
	mux.HandleFunc("GET /api/homework/flags", p.handleHomeworkFlags)
	mux.HandleFunc("POST /api/homework/done", p.handleHomeworkDone)
	// Absence notes are the same contract: session-scoped, viewer from the
	// session only, GET to read and POST to write.
	mux.HandleFunc("/api/absence/notes", p.handleAbsenceNotes)
	mux.HandleFunc("/api/admin/events", p.restrictAdmin(p.handleStudentEvents))
	mux.HandleFunc("POST /api/admin/events/import", p.restrictAdmin(p.handleStudentEventImport))
	mux.HandleFunc("GET /api/admin/events/absences", p.restrictAdmin(p.handleEventAbsences))
	mux.HandleFunc("PATCH /api/admin/events/absences", p.restrictAdmin(p.handleEventAbsenceEdit))
	mux.HandleFunc("GET /api/admin/events/absences/log", p.restrictAdmin(p.handleEventAbsenceLog))
	mux.HandleFunc("/api/admin/events/{id}", p.restrictAdmin(p.handleStudentEvents))
	mux.HandleFunc("/api/technik/events", p.handleStudentEvents)
	mux.HandleFunc("/api/technik/events/{id}", p.handleStudentEvents)
	mux.HandleFunc("POST /api/technik/import", p.handleStudentEventImport)
	mux.HandleFunc("GET /api/technik/attendance", p.handleEventAbsences)
	mux.HandleFunc("PATCH /api/technik/attendance", p.handleEventAbsenceEdit)
	mux.HandleFunc("GET /api/technik/attendance/log", p.handleEventAbsenceLog)
	mux.HandleFunc("POST /api/analytics/teacher-cancellations", p.handleCancellationAnalytics)
	mux.HandleFunc("GET /api/analytics/options", p.handleAnalyticsOptions)
	mux.HandleFunc("/admin", p.restrictAdmin(p.handleAdminDashboard))
	mux.HandleFunc("/admin/login", p.restrictAdmin(p.handleAdminLogin))
	mux.HandleFunc("POST /admin/logout", p.restrictAdmin(p.handleAdminLogout))
	mux.HandleFunc("/admin/", p.restrictAdmin(p.handleAdmin))
	gated := p.gateSchools(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		if p.requestIsHTTPS(r) {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOriginBrowserRequest(p, r) {
			writeJSONError(w, http.StatusForbidden, "cross-origin request refused")
			return
		}
		if !p.featureRouteAllowed(r) {
			if strings.HasPrefix(r.URL.Path, "/api/") && !strings.HasPrefix(r.URL.Path, "/api/calendar/") && p.sessionUser(r) == nil {
				writeJSONError(w, http.StatusUnauthorized, "not logged in")
				return
			}
			writeJSONError(w, http.StatusForbidden, "feature disabled by server or school")
			return
		}
		gated.ServeHTTP(w, r)
	})
}

// MetricsHandler serves the Prometheus endpoint and nothing else. It is a
// separate handler on a separate listener rather than a route on Handler(),
// because the metrics carry the school name as a label on every series and the
// pool size and poll counters beside it. That is not a secret, but it is a free
// inventory of the deployment for anyone who can reach a public hostname, and it
// was reachable without authentication. Binding it to loopback or a private
// network puts the boundary at the network layer, where a scraper does not need
// credentials and cannot be reached from outside by accident.
//
// Nothing registers it until -metrics-addr is set, so the default deployment
// serves no metrics at all rather than serving them to the world.
func (p *Proxy) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", p.handleMetrics)
	mux.HandleFunc("/healthz", p.handleHealthzDetail)
	return mux
}

func idVal(id json.RawMessage) any {
	if len(id) == 0 || string(id) == "null" {
		return nil
	}
	var v any
	if json.Unmarshal(id, &v) == nil {
		return v
	}
	return string(id)
}

func (p *Proxy) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	b, _ := json.Marshal(v)
	_, _ = w.Write(b)
}

func (p *Proxy) writeJSONRPCError(w http.ResponseWriter, id json.RawMessage, message string, code int) {
	m := map[string]any{
		"jsonrpc": "2.0",
		"id":      idVal(id),
		"error":   map[string]any{"message": message, "code": code},
	}
	p.writeJSON(w, m)
}

func (p *Proxy) sessionUser(r *http.Request) *store.User {
	u, err := p.sessionAccount(r)
	if err != nil || u == nil || !p.store.UserAdmissionAllowed(p.userSchool(u, p.opts.School), u) {
		return nil
	}
	return u
}

func (p *Proxy) sessionAccount(r *http.Request) (*store.User, error) {
	ck, err := r.Cookie("JSESSIONID")
	if err != nil || ck.Value == "" {
		return nil, nil
	}
	s := p.sessions.Get(ck.Value)
	if s == nil {
		return nil, nil
	}
	u, err := p.store.GetUser(s.Username)
	if err != nil || u == nil || (s.UserID != 0 && s.UserID != u.ID) {
		return nil, err
	}
	return u, nil
}

func (p *Proxy) setSessionCookies(w http.ResponseWriter, r *http.Request, sid, school string) {
	// The app (native client) doesn't care about SameSite, and the admin
	// dashboard only ever uses the cookie same-origin, so an explicit Lax keeps
	// the cookie off cross-site requests without None's requirement that it also
	// be Secure (which silently dropped the session when the tunnel serves the
	// site, admin -> 401). Secure is set whenever the request arrived over TLS,
	// or a proxy reported an https scheme, so the cookie is never exposed on a
	// plaintext hop. It is left off for a bare-http local run, where a Secure
	// cookie would not be stored at all.
	http.SetCookie(w, &http.Cookie{
		Name: "JSESSIONID", Value: sid, Path: "/",
		HttpOnly: true,
		Secure:   p.requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	sc := "_" + base64.StdEncoding.EncodeToString([]byte(school))
	http.SetCookie(w, &http.Cookie{Name: "schoolname", Value: sc, Path: "/", MaxAge: 1209600,
		Secure: p.requestIsHTTPS(r), SameSite: http.SameSiteLaxMode})
}

// requestIsHTTPS reports whether the client connection reached the proxy over
// TLS. A forwarded https scheme is honored from a configured trusted proxy. When
// no trusted proxies are configured, X-Forwarded-Proto is honored for backward
// compatibility with existing reverse-proxy deployments.
func (p *Proxy) requestIsHTTPS(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	remoteIP := parseRemoteIP(r.RemoteAddr)
	if remoteIP != nil && p.isTrustedProxyIP(remoteIP) {
		return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
	}
	if p.TrustedProxies() == "" {
		return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	}
	return false
}

// SetTrustedProxies parses and installs the trusted reverse-proxy peers (IPs
// and/or CIDRs, comma/space-separated). Forwarded client-IP headers are trusted
// only when the direct peer matches. An empty value disables forwarded-header
// trust and restores peer-IP-only behavior.
func (p *Proxy) SetTrustedProxies(raw string) error {
	nets, norm, err := parseTrustedProxies(raw)
	if err != nil {
		return err
	}
	p.trustedProxiesMu.Lock()
	p.trustedProxiesRaw = norm
	p.trustedProxyNets = nets
	p.trustedProxiesMu.Unlock()
	return nil
}

// TrustedProxies returns the configured trusted-proxy list in normalized form.
func (p *Proxy) TrustedProxies() string {
	p.trustedProxiesMu.RLock()
	defer p.trustedProxiesMu.RUnlock()
	return p.trustedProxiesRaw
}

func (p *Proxy) isTrustedProxyIP(ip net.IP) bool {
	p.trustedProxiesMu.RLock()
	nets := p.trustedProxyNets
	p.trustedProxiesMu.RUnlock()
	if len(nets) == 0 || ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// realClientIP returns the effective client IP for the request. When the direct
// peer is a configured trusted proxy, the client IP is resolved from forwarded
// headers (X-Forwarded-For, then X-Real-IP) so rate limiting and logging see the
// real client behind the proxy chain. Otherwise the direct peer IP is used and
// forwarded headers are ignored.
func (p *Proxy) realClientIP(r *http.Request) string {
	remoteIP := parseRemoteIP(r.RemoteAddr)
	if remoteIP != nil && p.isTrustedProxyIP(remoteIP) {
		if ip := clientIPFromForwardedHeaders(r.Header, func(ip net.IP) bool { return p.isTrustedProxyIP(ip) }); ip != "" {
			return ip
		}
	}
	return ipString(remoteIP, r.RemoteAddr)
}

func parseTrustedProxies(raw string) ([]*net.IPNet, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, "", nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' })
	var nets []*net.IPNet
	var norm []string
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "/") {
			_, n, err := net.ParseCIDR(part)
			if err != nil {
				return nil, "", fmt.Errorf("invalid trusted proxy CIDR %q: %w", part, err)
			}
			nets = append(nets, n)
			norm = append(norm, n.String())
			continue
		}
		ip := net.ParseIP(part)
		if ip == nil {
			return nil, "", fmt.Errorf("invalid trusted proxy IP %q", part)
		}
		bits := 32
		if ip.To4() == nil {
			bits = 128
		}
		n := &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}
		nets = append(nets, n)
		norm = append(norm, ip.String())
	}
	return nets, strings.Join(norm, ","), nil
}

func parseRemoteIP(remoteAddr string) net.IP {
	host := strings.TrimSpace(remoteAddr)
	if host == "" {
		return nil
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	return net.ParseIP(host)
}

func ipString(ip net.IP, fallback string) string {
	if ip != nil {
		return ip.String()
	}
	if fallback == "" {
		return "unknown"
	}
	if h, _, err := net.SplitHostPort(fallback); err == nil {
		return strings.Trim(h, "[]")
	}
	return strings.Trim(fallback, "[]")
}

// clientIPFromForwardedHeaders resolves the real client IP from standard proxy
// headers. It walks X-Forwarded-For from right to left and returns the
// rightmost IP that is not itself a trusted proxy (the client as seen by the
// trusted chain). If XFF yields nothing usable, X-Real-IP is used.
func clientIPFromForwardedHeaders(h http.Header, isTrusted func(net.IP) bool) string {
	xff := h.Get("X-Forwarded-For")
	if xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			ip := net.ParseIP(strings.TrimSpace(parts[i]))
			if ip == nil {
				continue
			}
			if isTrusted == nil || !isTrusted(ip) {
				return ip.String()
			}
		}
	}
	if xr := strings.TrimSpace(h.Get("X-Real-IP")); xr != "" {
		if ip := net.ParseIP(xr); ip != nil {
			if isTrusted == nil || !isTrusted(ip) {
				return ip.String()
			}
			return ip.String()
		}
	}
	return ""
}

func (p *Proxy) classNameFor(school, cookie string, classID int64) string {
	st := p.stateFor(school)
	st.klMu.Lock()
	defer st.klMu.Unlock()
	if classID == 0 {
		return ""
	}
	if name, ok := st.klasses[classID]; ok && !p.klassesExpired(st.klAt) {
		return name
	}
	p.refreshKlassesLocked(st, school, cookie)
	return st.klasses[classID]
}

// hasPerm reports whether a user holds an explicit per-user permission feature
// (ignoring global switches).
func (p *Proxy) hasPerm(username, feature string) bool {
	ok, _ := p.store.HasPerm(username, feature)
	return ok
}

// isAdmin reports whether a user holds the admin flag (DB `admin` column).
// The -admin flag seeds these rows once at boot.
func (p *Proxy) isAdmin(username string) bool {
	ok, _ := p.store.IsAdmin(username)
	return ok
}

// anonymousAllowed reports whether a school may use the upstream "#anonymous#"
// login and the raw timetable forwarding that follows it. Unknown schools follow
// the auto-registration decision, so only an explicit per-school switch (or a
// deployment that stopped accepting new schools) turns it off. An explicit admin
// anon-profile override can force anonymous login disabled for the school.
func (p *Proxy) anonymousAllowed(school string) bool {
	if school == "" {
		school = p.opts.School
	}
	ok, err := p.store.AnonymousAllowed(school)
	if err != nil || !ok {
		return false
	}
	if prof, err := p.store.GetSchoolAnonProfile(school); err == nil && prof != nil && prof.Source == "override" && !prof.LoginOK {
		return false
	}
	return true
}

// anonymousSessionUser returns the synthetic read-only user for an anonymous
// proxy session. It looks at the session directly instead of going through
// store.GetUser: "#anonymous#" is deliberately never persisted as a user, and a
// stale row must not turn an anonymous session into a real account.
func (p *Proxy) anonymousSessionUser(r *http.Request, school string) *store.User {
	ck, err := r.Cookie("JSESSIONID")
	if err != nil || ck.Value == "" {
		return nil
	}
	s := p.sessions.Get(ck.Value)
	if s == nil || s.Username != "#anonymous#" {
		return nil
	}
	return &store.User{Username: "#anonymous#", School: school, PersonType: 5}
}

// anonymousFeature reports whether an anonymous proxy capability is allowed for
// this school. v2: per-school login and (when present) per-school
// profile/override decisions take precedence, with legacy global feature toggles
// as a compatibility fallback until detection/admin migration is complete.
func (p *Proxy) anonymousFeature(school, feature string) bool {
	if !p.anonymousAllowed(school) {
		return false
	}
	if school == "" {
		school = p.opts.School
	}
	// Opportunistic lazy detection/refresh (non-blocking) for stale/missing profiles.
	p.EnsureSchoolAnonProfile(school)

	payload, prof, err := p.store.GetSchoolAnonProfilePayload(school)
	if err == nil && prof != nil {
		// Explicit admin/detected capability override in profile payload wins over legacy fallback.
		if v, ok := payload.Capabilities[feature]; ok {
			return v
		}
		// A successful upstream detection for this school is authoritative for the
		// "classes" stock-forwarding surface when no explicit capability key is
		// present (older profile payloads).
		if feature == "classes" && prof.LoginOK && prof.Source == "detect" {
			return len(payload.ClassesDisplayable) > 0
		}
	}
	// Legacy global fallback for proxy capabilities (ntfy/webhooks/changes/classes).
	ok, err := p.store.AnonymousFeature(feature)
	return err == nil && ok
}

// sessionUserFor resolves the caller for a self-service endpoint. A real
// session wins; an anonymous session becomes the synthetic read-only user only
// when the school enables the requested capability. Returning nil keeps the
// handlers' existing 401 path unchanged.
func (p *Proxy) sessionUserFor(r *http.Request, school, feature string) *store.User {
	if u := p.anonymousSessionUser(r, school); u != nil {
		if !p.anonymousFeature(school, feature) {
			return nil
		}
		return u
	}
	return p.sessionUser(r)
}

// sessionUserForAny is sessionUserFor for an endpoint shared by several
// capabilities: an anonymous session is admitted when at least one of the
// named features is enabled. Real sessions are unaffected.
func (p *Proxy) sessionUserForAny(r *http.Request, school string, features ...string) *store.User {
	if u := p.anonymousSessionUser(r, school); u != nil {
		for _, f := range features {
			if p.anonymousFeature(school, f) {
				return u
			}
		}
		return nil
	}
	return p.sessionUser(r)
}

// isBoosted reports whether a user effectively gets boosted/raw timetable or
// class-scoped boosted behavior under v2 effective permissions (with legacy compat).
func (p *Proxy) isBoosted(username string) bool {
	if username == "" || username == "#anonymous#" {
		return false
	}
	u, err := p.store.GetUser(username)
	if err == nil && u != nil {
		return p.hasBoostedAccess(u, p.userSchool(u, u.School))
	}
	ok, _ := p.store.BoostedAccess(username)
	return ok
}

// isEditor reports whether a user effectively holds write/editor capabilities
// under v2 effective permissions (with legacy compat).
func (p *Proxy) isEditor(username string) bool {
	if username == "" || username == "#anonymous#" {
		return false
	}
	u, err := p.store.GetUser(username)
	if err == nil && u != nil {
		return p.hasEditorAccess(u, p.userSchool(u, u.School))
	}
	ok, _ := p.store.EditorAccess(username)
	return ok
}

// writeMethodPrefixes are the verbs a JSON-RPC method can start with and still
// change something upstream. Everything the app reads starts with get/list/
// find/query/fetch, so a mutation outside this set has to be named here: the
// editor flag is the only thing that may call one. Note this gate runs on the
// requester's own account - a boosted user's write never reaches a teacher
// account - but keeping the list complete keeps a boosted non-editor from
// seeing editing succeed against his own login.
var writeMethodPrefixes = []string{
	"set", "add", "update", "delete", "change", "put", "remove", "save",
	"create", "modify", "insert", "replace", "assign", "unassign", "move", "submit",
	"copy", "rename", "import", "upload", "clear", "reset", "cancel",
}

// classScopedMethods are the class-scoped methods the app calls to build its
// lesson and absence editor, i.e. everything that hangs off a ttId rather than
// off the requester. Upstream answers them with the class roster, the class
// register, the absence state and the per-period capabilities only for a
// teacher identity: the very same getPeriodData2017 request, sent with a
// student identity, comes back with an empty student list, an empty class
// register and absences=null, which is why an editor's absence screen stayed
// blank no matter which capabilities the response claimed. Editors therefore
// send these through the boosted teacher source, so the screen has the data it
// needs and the writes carry the permissions the editor was granted. Every
// other method keeps using the requester's own account.
var classScopedMethods = map[string]bool{
	"getPeriodData2017": true,
	"setAbsencesList":   true,
	"setAbsence":        true,
	"addAbsence":        true,
	"updateAbsence":     true,
	"deleteAbsence":     true,
	"putLessonInfo":     true,
}

// methodWriteCapability returns the fine-grained v2 capability required for a
// write/mutation method, or "" when it is not a write method. Unknown write
// methods fall back to "editor" (either write capability) for compatibility.
func methodWriteCapability(method string) string {
	m := strings.ToLower(strings.TrimSpace(method))
	if m == "" || !isWriteMethod(m) {
		return ""
	}
	// Absence/class-register absence writes.
	if strings.Contains(m, "absence") || m == "setabsenceslist" {
		return string(access.CapAbsenceWrite)
	}
	// Lesson content/info edits and known class-scoped lesson mutations.
	switch m {
	case "putlessoninfo", "savelesson", "removelesson", "movelesson", "copylesson",
		"createlesson", "updatelesson", "deletelesson", "changelesson", "modifylesson":
		return string(access.CapLessonWrite)
	}
	return "editor"
}

// hasWriteCapability reports whether user can perform method (or any write if
// method is unclassified/empty write context).
func (p *Proxy) hasWriteCapability(username, school, method string) bool {
	if username == "" || username == "#anonymous#" {
		return false
	}
	u, err := p.store.GetUser(username)
	if err != nil || u == nil {
		return p.isEditor(username)
	}
	sch := p.userSchool(u, school)
	req := methodWriteCapability(method)
	switch req {
	case "":
		return true
	case string(access.CapAbsenceWrite):
		return p.canWriteAbsence(u, sch)
	case string(access.CapLessonWrite):
		return p.canWriteLesson(u, sch)
	default:
		return p.hasEditorAccess(u, sch)
	}
}

// canUseClassScopedMethod reports whether the user may run a class-scoped
// method via the boosted teacher source. Read-only class-scoped data fetches
// used by editor screens require any editor/write capability; writes require the
// method's specific capability.
func (p *Proxy) canUseClassScopedMethod(u *store.User, school, method string) bool {
	if u == nil || u.Username == "#anonymous#" {
		return false
	}
	if isWriteMethod(method) {
		return p.hasWriteCapability(u.Username, p.userSchool(u, school), method)
	}
	// getPeriodData2017 and similar class-scoped reads for editor UI: allow if the
	// user has editor-class capabilities (either write or legacy boosted/editor
	// behavior that grants access to class register data).
	return p.hasEditorAccess(u, p.userSchool(u, school)) || p.canWriteAbsence(u, p.userSchool(u, school)) || p.canWriteLesson(u, p.userSchool(u, school))
}

// classScopedOwner returns the teacher account a class-scoped request has to
// run as, or nil when it should keep the requester's own identity: personal
// data, users without required capability, and same-identity cases never switch.
func (p *Proxy) classScopedOwner(school, username, method string) *store.User {
	if username == "" || !classScopedMethods[method] {
		return nil
	}
	u, err := p.store.GetUser(username)
	if err == nil && u != nil {
		if !p.canUseClassScopedMethod(u, p.userSchool(u, school), method) {
			return nil
		}
	} else if isWriteMethod(method) {
		if !p.hasWriteCapability(username, school, method) {
			return nil
		}
	} else if !p.isEditor(username) {
		return nil
	}
	owner := p.boostedSource(school)
	if owner == nil || strings.EqualFold(owner.Username, username) {
		return nil
	}
	return owner
}

// isWriteMethod reports whether a JSON-RPC method is a lesson/subject/absence
// write (mutation) method. Fine-grained capability checks are applied separately.
func isWriteMethod(method string) bool {
	m := strings.ToLower(method)
	for _, prefix := range writeMethodPrefixes {
		if strings.HasPrefix(m, prefix) {
			return true
		}
	}
	return false
}

func (p *Proxy) klassesExpired(at time.Time) bool {
	return time.Since(at) > time.Hour
}

func (p *Proxy) refreshKlassesLocked(st *schoolState, school, cookie string) {
	m := map[int64]string{}
	refresh := func(ck string) {
		b, err := p.untis.GetKlassen(school, ck)
		if err == nil && untis.IsAuthFailure(b) && ck != "" {
			if u, _ := p.store.AnyUser(school); u != nil {
				if ck2, err2 := p.untis.FreshSession(school, u.Username, u.Password, u.Method); err2 == nil {
					ck = ck2
					b, err = p.untis.GetKlassen(school, ck)
				}
			}
		}
		if err != nil {
			return
		}
		var res struct {
			Result []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
			} `json:"result"`
		}
		if json.Unmarshal(b, &res) != nil {
			return
		}
		for _, c := range res.Result {
			m[c.ID] = c.Name
		}
	}
	if cookie != "" {
		refresh(cookie)
	}
	if len(m) == 0 {
		if u, _ := p.store.AnyUser(school); u != nil {
			if ck, err := p.untis.Session(school, u.Username, u.Password, u.Method); err == nil {
				refresh(ck)
			}
		}
	}
	if len(m) > 0 {
		st.klasses = m
		st.klAt = time.Now()
	}
}
