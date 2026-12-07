package proxy

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"untis-proxy/internal/store"
)

// ntfyBase is the publish base URL for push notifications; overridden in tests
// to point at a local httptest server.
var ntfyBase = "https://ntfy.sh"

// publicBase is the externally reachable base URL of this proxy. It is used in
// untisctl's generated .ics links and as a fallback for browser links.
// Deployments differ, so it is configuration, never a hardcoded hostname.
var publicBase = ""

// ntfyAppLink is the click target attached to a notification. Tapping a push
// should open the mobile app, not a JSON API response, so this defaults to the
// only deep link the Android app registers today. It supports {school} and
// {classId} placeholders for deployments that add a richer app route later.
var ntfyAppLink = "untis://setschool"

// SetNtfyAppLink overrides the notification click target. An empty value keeps
// the built-in app-scheme default so a toggle cannot silently disable taps.
func SetNtfyAppLink(link string) {
	if link = strings.TrimSpace(link); link != "" {
		ntfyAppLink = link
	}
}

// ntfyClickURL expands the configured app link for one change. placeholders are
// URL-escaped so a school name with spaces cannot break the intent, and an app
// link without placeholders is returned unchanged.
func ntfyClickURL(school string, classID int64) string {
	link := ntfyAppLink
	link = strings.ReplaceAll(link, "{school}", url.QueryEscape(school))
	link = strings.ReplaceAll(link, "{classId}", strconv.FormatInt(classID, 10))
	return link
}

// SetPublicBase sets the externally reachable base URL (scheme + host) used for
// click-through links. Trailing slashes are trimmed; an empty value is ignored
// so the flag can be left unset.
func SetPublicBase(base string) {
	if base != "" {
		publicBase = strings.TrimRight(base, "/")
	}
}

// publicURL joins publicBase with a path, falling back to a relative path when
// no public base is configured. A relative click target is still useful to ntfy
// clients that resolve it, and beats embedding a hostname that belongs to
// somebody else's deployment.
func publicURL(path string) string {
	if publicBase == "" {
		return path
	}
	return publicBase + path
}

// SetNtfyBase overrides the publish base URL (e.g. a self-hosted ntfy server).
func SetNtfyBase(base string) {
	if base != "" {
		ntfyBase = strings.TrimRight(base, "/")
	}
}

// notifyHub fans out timetable-change events to SSE subscribers, keyed by
// school|classID.
type notifyHub struct {
	mu   sync.RWMutex
	subs map[string]map[chan notifyMsg]struct{}
	// userSubs is kept separate from subs rather than sharing the map, because the
	// two carry different messages to different audiences. Sharing one map keyed by
	// a formatted string would make a class message and a single student's event
	// message indistinguishable at the channel, and the risk is a class subscriber
	// receiving one student's event — so the separation is structural.
	userSubs map[string]map[chan studentEventMsg]struct{}
	// elemSubs carries change messages for element-targeted streams (teachers,
	// rooms, subjects, and school-wide targets). Keys are namespaced to avoid
	// collisions.
	elemSubs map[string]map[chan notifyMsg]struct{}
}

// studentEventMsg tells one student that their own events changed. It carries no
// event content: the recipient re-fetches through the surface they already
// authenticated for. Putting a title or a date in here would mean the signal has to
// be trusted not to travel anywhere else, and the shared webhook and ntfy fan-out
// that carries class changes is exactly the wrong place for it.
type studentEventMsg struct {
	School       string `json:"school"`
	Username     string `json:"username"`
	EventVersion int64  `json:"eventVersion"`
	Reason       string `json:"reason"`
}

type notifyMsg struct {
	School  string            `json:"school"`
	ClassID int64             `json:"classId"`
	Version int64             `json:"version"`
	Changes []store.PeriodRow `json:"changes"`
}

func newNotifyHub() *notifyHub {
	return &notifyHub{
		subs:     map[string]map[chan notifyMsg]struct{}{},
		userSubs: map[string]map[chan studentEventMsg]struct{}{},
		elemSubs: map[string]map[chan notifyMsg]struct{}{},
	}
}

func hubKey(school string, classID int64) string {
	return fmt.Sprintf("%s|%d", school, classID)
}

// userHubKey is namespaced with a prefix that hubKey can never produce, so a
// username containing the separator cannot be crafted to collide with a class key.
func userHubKey(school, username string) string {
	return "u\x00" + school + "\x00" + strings.ToLower(strings.TrimSpace(username))
}

func (h *notifyHub) subscribeUser(school, username string) (chan studentEventMsg, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan studentEventMsg, 4)
	k := userHubKey(school, username)
	if h.userSubs[k] == nil {
		h.userSubs[k] = map[chan studentEventMsg]struct{}{}
	}
	h.userSubs[k][ch] = struct{}{}
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if m, ok := h.userSubs[k]; ok {
			delete(m, ch)
			close(ch)
			if len(m) == 0 {
				delete(h.userSubs, k)
			}
		}
	}
}

func (h *notifyHub) publishUser(school, username string, msg studentEventMsg) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.userSubs[userHubKey(school, username)] {
		select {
		case ch <- msg:
		default:
			// A client that is not draining is dropped rather than blocking the
			// admin's request. It recovers by polling, where the event version is
			// still authoritative.
		}
	}
}

// elemHubKey is namespaced for non-class element subscriptions.
func elemHubKey(school, et string, eid int64) string {
	if et == "" || eid <= 0 {
		// school-wide target: empty et/eid -> global channel for the school
		return "e\x00" + school + "\x00" + "\x00" + "0"
	}
	return "e\x00" + school + "\x00" + strings.ToUpper(strings.TrimSpace(et)) + "\x00" + strconv.FormatInt(eid, 10)
}

func (h *notifyHub) subscribeElem(school, et string, eid int64) (chan notifyMsg, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan notifyMsg, 8)
	k := elemHubKey(school, et, eid)
	if h.elemSubs[k] == nil {
		h.elemSubs[k] = map[chan notifyMsg]struct{}{}
	}
	h.elemSubs[k][ch] = struct{}{}
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if m, ok := h.elemSubs[k]; ok {
			delete(m, ch)
			close(ch)
			if len(m) == 0 {
				delete(h.elemSubs, k)
			}
		}
	}
}

func (h *notifyHub) publishElem(school, et string, eid int64, msg notifyMsg) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.elemSubs[elemHubKey(school, et, eid)] {
		select {
		case ch <- msg:
		default:
		}
	}
}

func (h *notifyHub) subscribe(school string, classID int64) (chan notifyMsg, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan notifyMsg, 8)
	k := hubKey(school, classID)
	if h.subs[k] == nil {
		h.subs[k] = map[chan notifyMsg]struct{}{}
	}
	h.subs[k][ch] = struct{}{}
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if m, ok := h.subs[k]; ok {
			delete(m, ch)
			close(ch)
			if len(m) == 0 {
				delete(h.subs, k)
			}
		}
	}
}

func (h *notifyHub) publish(school string, classID int64, msg notifyMsg) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subs[hubKey(school, classID)] {
		select {
		case ch <- msg:
		default:
		}
	}
}

// periodRow converts a fetched period into a change snapshot row.
func periodRow(pd map[string]any, md *masterDataCache) store.PeriodRow {
	st, _ := pd["startDateTime"].(string)
	en, _ := pd["endDateTime"].(string)
	pid, _ := pd["id"].(float64)
	var subject, room, teacher string
	for _, el := range periodElementIDs(pd) {
		switch el.Type {
		case "SUBJECT":
			if subject == "" {
				subject = elementName(md, "SUBJECT", el.ID)
			}
		case "ROOM":
			if room == "" {
				room = elementName(md, "ROOM", el.ID)
			}
		case "TEACHER":
			if teacher == "" {
				teacher = elementName(md, "TEACHER", el.ID)
			}
		}
	}
	if subject == "" {
		subject = textField(pd, "subject")
	}
	if subject == "" {
		subject = textField(pd, "lesson")
	}
	desc := ""
	if t := textField(pd, "substitution"); t != "" {
		desc = "Substitution: " + t
	}
	if t := textField(pd, "info"); t != "" {
		if desc != "" {
			desc += "\n"
		}
		desc += "Info: " + t
	}
	return store.PeriodRow{
		PeriodID:    int64(pid),
		Start:       st,
		End:         en,
		Subject:     subject,
		Room:        room,
		Teacher:     teacher,
		Description: desc,
	}
}

// elementKey identifies one teacher/room/subject in the SSE element hub.
type elementKey struct {
	Type string
	ID   int64
}

// affectedElements returns the teacher/room/subject ids a change actually
// touched. It deliberately looks at the changed rows only, not the whole
// timetable: a room subscription must not fire because some unrelated lesson in
// the class was rescheduled.
//
// The new ids come from the fetched periods, which is exact. A changed or
// removed period no longer carries its old elements in the new timetable, so
// those are resolved back from the previous snapshot's names through masterData
// — which is why a lesson moving R204 -> R112 notifies the R204 subscribers
// too. The result is a set, so a teacher with six periods in the same change
// still gets one message.
func affectedElements(md *masterDataCache, queued, prev []store.PeriodRow, periods []map[string]any) map[elementKey]struct{} {
	out := map[elementKey]struct{}{}
	if len(queued) == 0 {
		return out
	}
	changed := make(map[int64]struct{}, len(queued))
	for _, r := range queued {
		changed[r.PeriodID] = struct{}{}
	}
	for _, pd := range periods {
		id, ok := jsonID(pd["id"])
		if !ok {
			continue
		}
		if _, ok := changed[id]; !ok {
			continue
		}
		for _, el := range periodElementIDs(pd) {
			switch el.Type {
			case "TEACHER", "ROOM", "SUBJECT":
				out[elementKey{el.Type, el.ID}] = struct{}{}
			}
		}
	}

	var byName map[string]map[string][]int64
	prevByID := make(map[int64]store.PeriodRow, len(prev))
	for _, r := range prev {
		prevByID[r.PeriodID] = r
	}
	for _, r := range queued {
		if r.Kind == "ADDED" {
			continue
		}
		old, ok := prevByID[r.PeriodID]
		if !ok {
			continue
		}
		if byName == nil {
			byName = elementIDsByName(md)
		}
		for _, f := range []struct {
			et   string
			name string
		}{
			{"TEACHER", old.Teacher},
			{"ROOM", old.Room},
			{"SUBJECT", old.Subject},
		} {
			for _, id := range byName[f.et][strings.ToLower(strings.TrimSpace(f.name))] {
				out[elementKey{f.et, id}] = struct{}{}
			}
		}
	}
	return out
}

// elementIDsByName inverts the masterData name maps. It is only used for the
// previous side of a change, where the snapshot kept names rather than ids.
func elementIDsByName(md *masterDataCache) map[string]map[string][]int64 {
	out := map[string]map[string][]int64{"TEACHER": {}, "ROOM": {}, "SUBJECT": {}}
	if md == nil {
		return out
	}
	for _, g := range []struct {
		et    string
		names map[int64]string
	}{
		{"TEACHER", md.teachers},
		{"ROOM", md.rooms},
		{"SUBJECT", md.subjects},
	} {
		for id, name := range g.names {
			key := strings.ToLower(strings.TrimSpace(name))
			if key == "" {
				continue
			}
			out[g.et][key] = append(out[g.et][key], id)
		}
	}
	return out
}

// checkClass polls one class for timetable changes, persisting any diff. It
// returns true if a change was detected. Upstream errors are logged inside.
func (p *Proxy) checkClass(school string, classID int64) bool {
	changed, _ := p.checkClassErr(school, classID)
	return changed
}

// pollWorkers bounds concurrent class polls. Each poll is one upstream
// timetable fetch plus a small snapshot transaction; four keeps the burst from
// looking like a hammer to the school server while still warming a pool of
// dozens of classes in a fraction of the serial time.
const pollWorkers = 4

// pollWindow returns the date range the change poller observes.
//
// The app asks for the current school week (Monday..Sunday), so fetching only
// [today-1, today+4] left Monday and Tuesday afternoons cold: the poller had
// never seen the weekend the app was about to request. The window therefore
// starts at this week's Monday (plus Sunday when today is Monday, so a change
// made over the weekend is still detected) and ends at the later of this week's
// Sunday and today+4. That is exactly the range the app requests, and it means
// the poller's fresh fetch also warms the class day cache for the first open.
func pollWindow(now time.Time) (string, string) {
	d := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	wd := int(d.Weekday())
	if wd == 0 {
		wd = 7
	}
	monday := d.AddDate(0, 0, -(wd - 1))
	start := monday
	if wd == 1 {
		// Monday: include the Sunday just gone so weekend changes are diffed.
		start = d.AddDate(0, 0, -1)
	}
	end := monday.AddDate(0, 0, 6)
	if lookahead := d.AddDate(0, 0, 4); lookahead.After(end) {
		end = lookahead
	}
	return start.Format("2006-01-02"), end.Format("2006-01-02")
}

// checkClassErr is checkClass but also reports why a poll produced no usable
// data, so the poll loop can surface a stale upstream in /healthz and /metrics.
func (p *Proxy) checkClassErr(school string, classID int64) (bool, error) {
	st := p.stateFor(school)
	var failure timetablePollFailure
	defer func() { st.recordClassPoll(classID, failure) }()
	start, end := pollWindow(time.Now())
	periods, err := p.classPeriodsFresh(school, classID, start, end)
	if err != nil {
		failure = pollUnavailable
		if specific, ok := err.(timetablePollFailure); ok {
			failure = specific
		}
		log.Printf("[notify] poll class %d: %v", classID, err)
		return false, err
	}
	md := p.masterData(school)
	next := make([]store.PeriodRow, 0, len(periods))
	for _, pd := range periods {
		if row := periodRow(pd, md); row.Start != "" {
			next = append(next, row)
		}
	}
	newVer := p.store.ClassVersion(school, classID) + 1
	// Keep the pre-change snapshot: it is the only place the old room/teacher/
	// time still exists, so it is what lets notifications say "R204 -> R112"
	// instead of "1 changed".
	prevSnapshot, _ := p.store.LoadClassSnapshot(school, classID)
	dropBefore := time.Now().Format("2006-01-02")

	// Read the subscription lists AND resolve the class display name BEFORE the
	// snapshot transaction opens. The store pool is a single connection, so the
	// in-transaction enqueue cannot query the store without deadlocking on the
	// connection it already holds.
	hooks, err := p.store.ListWebhooks(school)
	if err != nil {
		log.Printf("[notify] webhooks %s: %v", school, err)
	}
	topics, err := p.store.ListNtfyTopics(school)
	if err != nil {
		log.Printf("[notify] ntfy %s: %v", school, err)
	}
	className := p.classDisplayName(school, classID)
	targets := p.resolveTargets(school, hooks, topics)

	// The queued deliveries are written by the same transaction that stamps
	// newVer, so a committed change always has a delivery waiting for it. The
	// window end is passed too: the poller fetches a current-week window plus a
	// short lookahead, and without treating the newly visible far day as
	// baseline every subscriber gets a burst of "new lesson" pushes at midnight
	// (01:00/02:00 local when the process runs in UTC).
	var queued []store.PeriodRow
	changed, err := p.store.ApplyClassSnapshotWindow(school, classID, next, newVer, dropBefore, start, end,
		func(rows []store.PeriodRow, put func(string, int64, []byte) error) error {
			queued = rows
			// Publish the cache boundary before the delivery becomes visible to
			// the outbox worker. A request opened from that alert misses old
			// class and personal responses, including older in-flight fetches.
			st.markTimetableChange(classID)
			return p.enqueueChange(school, className, classID, newVer, rows, prevSnapshot, hooks, topics, targets, put)
		})
	if err != nil {
		failure = pollStoreFailed
		log.Printf("[notify] store class %d: %v", classID, err)
		return false, err
	}
	if changed == 0 {
		return false, nil
	}
	select {
	case p.outboxWake <- struct{}{}:
	default:
	}
	sort.Slice(queued, func(i, j int) bool { return queued[i].PeriodID < queued[j].PeriodID })
	msg := notifyMsg{
		School:  school,
		ClassID: classID,
		Version: newVer,
		Changes: queued,
	}
	p.hub.publish(school, classID, msg)
	// School-wide target (et="" eid=0) gets every class's change.
	p.hub.publishElem(school, "", 0, msg)
	// Element-targeted streams hear only about elements the changed rows mention,
	// including the element a lesson just left.
	for el := range affectedElements(md, queued, prevSnapshot, periods) {
		p.hub.publishElem(school, el.Type, el.ID, msg)
	}
	log.Printf("[notify] class %d changed (%d updates) -> version %d", classID, changed, newVer)
	return true, nil
}

// elementTargetName resolves the current display name for a target element,
// for notification titles and change-row matching.
func (p *Proxy) elementTargetName(school, et string, eid int64) string {
	if eid <= 0 {
		return ""
	}
	if et == "STUDENT" {
		if u, _ := p.store.UserByPersonID(eid); u != nil && u.DisplayName != "" {
			return u.DisplayName
		}
		return ""
	}
	if n := elementName(p.masterData(school), et, eid); n != "" {
		return n
	}
	return p.store.ElementName(school, et, eid)
}

// resolvedTarget is the identity a subscription is matched on, resolved ahead of
// time so matching itself never has to touch the database.
type resolvedTarget struct {
	name    string // display name for TEACHER/ROOM/SUBJECT
	classID int64  // class id for CLASS/STUDENT
}

// targetKey identifies a subscription target within one resolve pass.
func targetKey(et string, eid int64) string {
	return et + ":" + strconv.FormatInt(eid, 10)
}

// resolveTargets pre-resolves the identity of every subscription target, so that
// elementMatches can decide purely from memory.
//
// It must run before the snapshot transaction opens: resolving a STUDENT needs
// the class of a person, and resolving a TEACHER/ROOM/SUBJECT needs its display
// name — both store reads, and the store pool is a single connection that the
// transaction already holds. Targets that cannot be resolved are left out, and
// a missing entry means "no match" rather than a fallback query, because a
// fallback query is exactly the deadlock this avoids.
func (p *Proxy) resolveTargets(school string, hooks []*store.Webhook, topics []*store.NtfyTopic) map[string]resolvedTarget {
	out := make(map[string]resolvedTarget, len(hooks)+len(topics))
	add := func(et string, eid int64) {
		key := targetKey(et, eid)
		if _, done := out[key]; done {
			return
		}
		switch et {
		case "CLASS":
			out[key] = resolvedTarget{classID: eid}
		case "STUDENT":
			cid, err := p.store.ClassForPerson(school, eid)
			if err != nil {
				return
			}
			out[key] = resolvedTarget{classID: cid}
		default:
			name := p.elementTargetName(school, et, eid)
			if name == "" {
				return
			}
			out[key] = resolvedTarget{name: name}
		}
	}
	for _, h := range hooks {
		et, eid := h.Target()
		add(et, eid)
	}
	for _, t := range topics {
		et, eid := t.Target()
		add(et, eid)
	}
	return out
}

// elementMatches reports whether a change event for classID (with the given
// changed rows) targets the element (et,eid). School-wide topics (empty et)
// match everything; legacy class-targeted rows match when eid is the changed
// class; STUDENT matches when that person belongs to the changed class; and
// TEACHER/ROOM/SUBJECT match when their resolved name appears in a changed
// row.
//
// targets comes from resolveTargets and must be supplied by the caller so that
// no store read happens here; inside the snapshot transaction there is no spare
// connection to perform one.
func (p *Proxy) elementMatches(school, et string, eid, classID int64, rows []store.PeriodRow, targets map[string]resolvedTarget) bool {
	switch et {
	case "", "ALL", "SCHOOL":
		return true
	case "CLASS":
		return eid == classID
	}
	rt, ok := targets[targetKey(et, eid)]
	if !ok {
		return false
	}
	if et == "STUDENT" {
		return rt.classID == classID
	}
	name := rt.name
	for _, r := range rows {
		switch et {
		case "TEACHER":
			if r.Teacher == name {
				return true
			}
		case "ROOM":
			if r.Room == name {
				return true
			}
		case "SUBJECT":
			if r.Subject == name {
				return true
			}
		}
	}
	return false
}

// enqueueChange renders one change and queues it for every destination that
// matches it — one outbox row per destination, so a destination that keeps
// failing cannot cause healthy ones to be replayed.
//
// hooks, topics, targets and className must be supplied by the caller, all
// resolved before the snapshot transaction opened: the store pool is a single
// connection, so reading from inside that transaction would deadlock on the
// connection it already holds. A destination created in the gap between that
// read and the commit does not receive this change, which is the correct trade
// against a deadlock.
func (p *Proxy) enqueueChange(school, className string, classID, version int64, rows []store.PeriodRow,
	prev []store.PeriodRow, hooks []*store.Webhook, topics []*store.NtfyTopic,
	targets map[string]resolvedTarget,
	put func(dest string, destID int64, payload []byte) error) error {

	digest := p.buildDigestNamed(school, className, classID, prev, rows)
	body, err := json.Marshal(map[string]any{
		"event":   "change",
		"school":  school,
		"classId": classID,
		"version": version,
		"summary": digest.Summary,
		"digest":  digest,
		"changes": rows,
	})
	if err != nil {
		return err
	}
	for _, h := range hooks {
		if !h.Enabled {
			continue
		}
		et, eid := h.Target()
		if !p.elementMatches(school, et, eid, classID, rows, targets) {
			continue
		}
		if !p.webhookDeliveryAuthorized(school, h) {
			continue
		}
		if err := put("webhook", h.ID, body); err != nil {
			return err
		}
	}
	selected := make(map[string]*store.NtfyTopic, len(topics))
	for _, t := range topics {
		if !t.Enabled {
			continue
		}
		et, eid := t.Target()
		if !p.elementMatches(school, et, eid, classID, rows, targets) {
			continue
		}
		if !p.ntfyDeliveryAuthorized(school, t) {
			continue
		}
		// Two subscriptions can name the same topic on the same server — for
		// example one for the class and one for a teacher. They are one push
		// destination, so publishing twice would show the reader the same change
		// twice. Deduplicate on what ntfy actually receives, not on the row id.
		key := ntfyDestinationKey(t)
		if prior := selected[key]; prior != nil {
			// An explicit broader subscription to the same destination still
			// receives the class change, even if an earlier personal row would
			// filter out every period.
			priorType, _ := prior.Target()
			if priorType == "STUDENT" && et != "STUDENT" {
				selected[key] = t
			}
			continue
		}
		selected[key] = t
	}
	for _, t := range topics {
		if selected[ntfyDestinationKey(t)] != t {
			continue
		}
		if err := put("ntfy", t.ID, body); err != nil {
			return err
		}
	}
	return nil
}

func (p *Proxy) webhookDeliveryAuthorized(school string, h *store.Webhook) bool {
	if !p.store.FeatureEnabled(school, "webhooks") {
		return false
	}
	creator := strings.TrimSpace(h.CreatedBy)
	if creator == "" {
		return true
	}
	et, eid := h.Target()
	if creator == "#anonymous#" {
		if !p.anonymousFeature(school, "webhooks") {
			return false
		}
		return p.canSubscribeTarget(&store.User{Username: "#anonymous#", School: school}, school, et, eid)
	}
	u, err := p.store.GetUser(creator)
	if err != nil || !p.sameSchool(u, school) || !p.store.UserAdmissionAllowed(school, u) {
		return false
	}
	return p.canNotifyManageOwn(u, school, "webhooks") && p.canSubscribeTarget(u, school, et, eid)
}

func (p *Proxy) ntfyDeliveryAuthorized(school string, t *store.NtfyTopic) bool {
	if !p.store.FeatureEnabled(school, "ntfy") {
		return false
	}
	creator := strings.TrimSpace(t.CreatedBy)
	if creator == "" {
		return true
	}
	et, eid := t.Target()
	if creator == "#anonymous#" {
		if !p.anonymousFeature(school, "ntfy") {
			return false
		}
		return p.canSubscribeTarget(&store.User{Username: "#anonymous#", School: school}, school, et, eid)
	}
	u, err := p.store.GetUser(creator)
	if err != nil || !p.sameSchool(u, school) || !p.store.UserAdmissionAllowed(school, u) {
		return false
	}
	return p.canNotifyManageOwn(u, school, "ntfy") && p.canSubscribeTarget(u, school, et, eid)
}

// deliverChange queues one change for delivery and returns once it is durable.
// The actual HTTP happens later, in the outbox worker.
func (p *Proxy) deliverChange(school string, classID, version int64, rows, prev []store.PeriodRow) error {
	hooks, err := p.store.ListWebhooks(school)
	if err != nil {
		return err
	}
	topics, err := p.store.ListNtfyTopics(school)
	if err != nil {
		return err
	}
	targets := p.resolveTargets(school, hooks, topics)
	return p.enqueueChange(school, p.classDisplayName(school, classID), classID, version, rows, prev, hooks, topics, targets,
		func(dest string, destID int64, payload []byte) error {
			return p.store.EnqueueOutbox(school, classID, version, dest, destID, payload)
		})
}

// postWebhookOnce performs a single delivery attempt and reports the outcome, so
// the outbox worker can decide whether to retry. Retrying is the worker's job
// now: an in-process retry loop cannot survive a restart and cannot tell a
// temporary failure from a dead receiver.
func (p *Proxy) postWebhookOnce(h *store.Webhook, body []byte, summary string) error {
	req, err := http.NewRequest(http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "untis-proxy/1.0")
	req.Header.Set("X-Untis-Event", "timetable-change")
	req.Header.Set("X-Untis-Summary", summary)
	if h.Secret != "" {
		mac := hmac.New(sha256.New, []byte(h.Secret))
		mac.Write(body)
		req.Header.Set("X-Untis-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	client := outboundHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook %s returned %d", h.URL, resp.StatusCode)
	}
	return nil
}

// ntfyPost publishes a JSON message to an ntfy server.
//
// The JSON envelope must go to the server's ROOT url, not to /<topic>: ntfy only
// parses a JSON body when it is posted to the root, and to a topic url it takes
// the body as the message text verbatim. Posting the envelope to /<topic> is
// what made every notification arrive as a wall of raw JSON with the actual
// digest buried inside it. (Documented at
// https://docs.ntfy.sh/publish/#publish-as-json - "To publish as JSON, you must
// PUT/POST to the ntfy root URL, not to the topic URL".)
func ntfyPost(t *store.NtfyTopic, msg map[string]any) (int, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequest(http.MethodPost, ntfyBaseURL(t), bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := outboundHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	// Drain small responses so the shared transport can reuse the connection.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, nil
}

// publishNtfyOnce posts the digest to an ntfy topic and reports the outcome.
//
// A non-2xx means the message was rejected (or, before the root-url fix,
// silently stored as plain text), which is worth surfacing: the dashboard
// otherwise shows a delivered notification nobody can read.
func (p *Proxy) publishNtfyOnce(t *store.NtfyTopic, school string, classID int64, digest changeDigest) error {
	title := "Timetable change — " + digest.Title
	if et, eid := t.Target(); et != "" {
		if name := p.elementTargetName(school, et, eid); name != "" {
			title = fmt.Sprintf("Timetable change — %s %s", strings.ToLower(et), name)
		}
	}
	status, err := ntfyPost(t, map[string]any{
		"topic":   t.Topic,
		"title":   title,
		"message": digest.Message(),
		"tags":    []string{"calendar"},
		"click":   ntfyClickURL(school, classID),
	})
	if err != nil {
		return fmt.Errorf("ntfy %s: %w", t.Topic, err)
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("ntfy %s returned %d", t.Topic, status)
	}
	return nil
}

// deliverTest sends a single test notification to a webhook or ntfy topic and
// reports the result, so admins (or owners) can verify a receiver end-to-end.
// Explicitly NOT retried: a test should fail fast with a clear status.

// testWebhook posts a sample change payload to the webhook's URL exactly as a
// real delivery would (same headers, same HMAC signature) and returns the
// receiver HTTP status (0 with the error if the request itself failed).
func (p *Proxy) testWebhook(h *store.Webhook) (int, error) {
	if !p.store.FeatureEnabled(h.School, "webhooks") {
		return 0, fmt.Errorf("webhooks disabled")
	}
	digest := sampleTestDigest()
	payload := map[string]any{
		"event":    "test",
		"school":   h.School,
		"classId":  h.ClassID,
		"version":  0,
		"summary":  digest.Summary,
		"digest":   digest,
		"changes":  []store.PeriodRow{{PeriodID: 1, Kind: "CHANGED", Start: "2026-01-12T08:00:00+01:00", End: "2026-01-12T08:45:00+01:00", Subject: "Mathe", Room: "R204", Teacher: "A. Hartley"}},
		"testNote": "This is a test webhook from the untis-proxy admin dashboard. The digest below is shaped exactly like a real change notification.",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	sig := ""
	if h.Secret != "" {
		mac := hmac.New(sha256.New, []byte(h.Secret))
		mac.Write(body)
		sig = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	req, err := http.NewRequest(http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "untis-proxy/1.0")
	req.Header.Set("X-Untis-Event", "test")
	req.Header.Set("X-Untis-Summary", digest.Summary)
	if sig != "" {
		req.Header.Set("X-Untis-Signature", sig)
	}
	client := outboundHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	// Drain small responses so the shared transport can reuse the connection.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, nil
}

// testNtfy publishes a test notification to the topic (honouring per-topic
// server overrides) and returns the receiver HTTP status. Like publishNtfy it
// posts the JSON envelope to the server root.
//
// The test carries the same fields a real notification does — title, tags,
// click — so the dashboard button proves the whole path renders, not just that
// the socket is open. A test that only sent a bare string would still look fine
// on the server while the notification itself came out as raw JSON.
func (p *Proxy) testNtfy(t *store.NtfyTopic) (int, error) {
	if !p.store.FeatureEnabled(t.School, "ntfy") {
		return 0, fmt.Errorf("ntfy disabled")
	}
	digest := sampleTestDigest()
	title := "untis-proxy test — " + t.Topic
	et, eid := t.Target()
	if name := p.store.ElementName(t.School, et, eid); et != "" && name != "" {
		title = fmt.Sprintf("untis-proxy test — %s %s", strings.ToLower(et), name)
	}
	return ntfyPost(t, map[string]any{
		"topic":    t.Topic,
		"title":    title,
		"message":  "Test notification. This is exactly how a real change digest is rendered:\n\n" + digest.Message(),
		"tags":     []string{"white_check_mark", "calendar"},
		"priority": 3,
		"click":    ntfyClickURL(t.School, t.ClassID),
	})
}

// ntfyBaseURL returns the publish base for a topic: its own server override if
// set, otherwise the global default. Trailing slashes are trimmed so
// "https://ntfy.example.org/" + "/topic" never double-slashes.
func ntfyBaseURL(t *store.NtfyTopic) string {
	if t != nil && t.BaseURL != "" {
		return strings.TrimRight(t.BaseURL, "/")
	}
	return ntfyBase
}

// ntfyDestinationKey identifies the server+topic pair a notification actually
// reaches. Two subscription rows with the same key are one push destination.
func ntfyDestinationKey(t *store.NtfyTopic) string {
	return ntfyBaseURL(t) + "\x00" + t.Topic
}

// cleanNtfyBase trims a user-supplied server override before it is stored.
// Two rows differing only by a trailing slash are the same subscription, and
// listing them side by side in the dashboard reads as a duplicate. Publish
// time already trims (see ntfyBaseURL); this keeps the stored value canonical
// so the dashboard shows what is actually being talked to. An empty value
// stays empty and means "use the global default".
func cleanNtfyBase(s string) string {
	return strings.TrimRight(strings.TrimSpace(s), "/")
}

// summarize flattens a set of timetable changes into a short human-readable
// notification line (e.g. "3 lessons changed · 1 new exam").
func summarize(rows []store.PeriodRow) string {
	var added, removed, exams int
	for _, r := range rows {
		switch r.Kind {
		case "ADDED":
			added++
		case "REMOVED":
			removed++
		default:
			exams++
		}
	}
	parts := []string{}
	if added > 0 {
		parts = append(parts, fmt.Sprintf("%d added", added))
	}
	if removed > 0 {
		parts = append(parts, fmt.Sprintf("%d removed", removed))
	}
	if exams > 0 {
		parts = append(parts, fmt.Sprintf("%d changed", exams))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("%d timetable change(s)", len(rows))
	}
	return fmt.Sprintf("%d change(s): %s", len(rows), strings.Join(parts, " · "))
}

// StartPollLoop runs the change-detection poller until done. It performs an
// immediate first pass, then polls every interval. The default school is always
// polled; any school that auto-registers later is picked up on the next tick.
func (p *Proxy) StartPollLoop(school string, interval time.Duration, done <-chan struct{}) {
	if interval <= 0 {
		interval = time.Minute
	}
	p.pollOnce(school)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			p.pollOnce(school)
			if schools, err := p.store.ListSchools(); err == nil {
				for _, sc := range schools {
					if sc.Name != school && !sc.Blocked {
						p.pollOnce(sc.Name)
					}
				}
			}
		}
	}
}

func (p *Proxy) pollOnce(school string) {
	st := p.stateFor(school)
	if st.pollRunning.CompareAndSwap(false, true) {
		p.runSchoolPoll(st)
	}
}

func (p *Proxy) runSchoolPoll(st *schoolState) {
	defer st.pollRunning.Store(false)
	school := st.school
	classes, err := p.store.Pool(school)
	if err != nil {
		return
	}
	// The first pass after a restart is what warms the class day cache for the
	// first app open, so doing it one class after another made that warm-up as
	// slow as the whole pool. A small worker pool keeps the upstream load
	// bounded while collapsing the wall-clock cost.
	workers := pollWorkers
	if len(classes) < workers {
		workers = len(classes)
	}
	if workers > 0 {
		jobs := make(chan int64)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for classID := range jobs {
					changed, ferr := p.checkClassErr(school, classID)
					st.pollMu.Lock()
					st.pollRuns++
					st.lastPoll = time.Now()
					if changed {
						st.pollChanges++
					}
					if ferr == nil {
						// Only a poll that actually read the timetable counts as a
						// healthy one; checkClassErr swallows the upstream error and
						// reports "no change", which must not be mistaken for a fresh
						// timetable.
						st.lastPollOK = st.lastPoll
					} else {
						st.pollFails++
					}
					st.pollMu.Unlock()
				}
			}()
		}
		for _, c := range classes {
			jobs <- c.ID
		}
		close(jobs)
		wg.Wait()
	}
	p.warmClassAdjacentWeek(school, classes)
	p.warmBoostedStudents(school)
}

// nextClassWeek is the Monday..Sunday range immediately after the current school
// week. The app asks for it as soon as it opens (the class page preloads the
// following week), so leaving it un-warmed made the first open after a restart
// pay a full upstream class fetch for a page the user had not even scrolled to.
func nextClassWeek(now time.Time) (string, string) {
	d := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	wd := int(d.Weekday())
	if wd == 0 {
		wd = 7
	}
	monday := d.AddDate(0, 0, -(wd - 1))
	s := monday.AddDate(0, 0, 7)
	e := s.AddDate(0, 0, 6)
	return s.Format("2006-01-02"), e.Format("2006-01-02")
}

// warmClassAdjacentWeek pre-fetches the pooled classes' next school week. Cache
// hits are skipped, so this costs one upstream fetch per class per timetable TTL
// (not per poll) and the class day cache answers the app's next-week request as
// soon as it opens.
func (p *Proxy) warmClassAdjacentWeek(school string, classes []store.Class) {
	if len(classes) == 0 {
		return
	}
	start, end := nextClassWeek(time.Now())
	var wg sync.WaitGroup
	sem := make(chan struct{}, pollWorkers)
	for _, c := range classes {
		if _, ok := p.cachedClassPeriods(school, c.ID, start, end); ok {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(classID int64) {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := p.classPeriodsFresh(school, classID, start, end); err != nil {
				log.Printf("[notify] warm class %d %s..%s: %v", classID, start, end, err)
			}
		}(c.ID)
	}
	wg.Wait()
}

// studentWarmRanges returns the school weeks the app preloads when it opens: the
// previous week through three weeks ahead, Monday..Sunday. A request for the
// Monday..Saturday subset the client actually sends is then covered by the same
// day cache.
func studentWarmRanges(now time.Time) [][2]string {
	d := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	wd := int(d.Weekday())
	if wd == 0 {
		wd = 7
	}
	monday := d.AddDate(0, 0, -(wd - 1))
	out := make([][2]string, 0, 5)
	for off := -1; off <= 3; off++ {
		s := monday.AddDate(0, 0, off*7)
		e := s.AddDate(0, 0, 6)
		out = append(out, [2]string{s.Format("2006-01-02"), e.Format("2006-01-02")})
	}
	return out
}

// warmBoostedStudents pre-fetches the personal timetables a boosted student's
// app opens with. Boosted requests bypass the pool, so without this every first
// open of the day paid for five upstream student fetches. Cache hits are
// skipped, which naturally paces the refreshes to the timetable TTL instead of
// the poll interval.
func (p *Proxy) warmBoostedStudents(school string) {
	owner := p.boostedSource(school)
	if owner == nil {
		return
	}
	users, err := p.store.ListUsers()
	if err != nil {
		return
	}
	ranges := studentWarmRanges(time.Now())
	var wg sync.WaitGroup
	sem := make(chan struct{}, pollWorkers)
	for _, u := range users {
		if u.PersonType != 5 || u.PersonID <= 0 {
			continue
		}
		if u.School != "" && u.School != school {
			continue
		}
		if !p.isBoosted(u.Username) {
			continue
		}
		for _, r := range ranges {
			if _, ok := p.cachedStudentBody(school, u.PersonID, r[0], r[1]); ok {
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(personID int64, start, end string) {
				defer wg.Done()
				defer func() { <-sem }()
				if _, _, err := p.fetchBoostedStudent(school, owner, personID, start, end); err != nil {
					log.Printf("[notify] warm student %d %s..%s: %v", personID, start, end, err)
				}
			}(u.PersonID, r[0], r[1])
		}
	}
	wg.Wait()
}

// handleTimetableChanges is the pollable diff API. It requires a session whose
// class matches classId; returns pending changes since `since`.
func (p *Proxy) handleTimetableChanges(w http.ResponseWriter, r *http.Request) {
	school := r.URL.Query().Get("school")
	if school == "" {
		school = p.opts.School
	}
	u := p.sessionUserFor(r, school, "changes")
	if u == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	classID, err := strconv.ParseInt(r.URL.Query().Get("classId"), 10, 64)
	if err != nil || classID <= 0 {
		if u.Username == "#anonymous#" {
			p.forbidden(w)
			return
		}
		classID = u.ClassID
	}
	if classID <= 0 {
		p.forbidden(w)
		return
	}
	if !p.canWatchChangesTarget(u, school, "CLASS", classID, false) {
		p.forbidden(w)
		return
	}
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	query := changeVersions{since: &since}
	if sinceEvents, err := strconv.ParseInt(r.URL.Query().Get("sinceEvents"), 10, 64); err == nil {
		query.sinceEvents = &sinceEvents
	}
	p.writeTimetableChanges(w, school, classID, u.Username, query)
}

type changeVersions struct {
	since, sinceEvents *int64
}

func (p *Proxy) writeTimetableChanges(w http.ResponseWriter, school string, classID int64, username string, query changeVersions) {
	var since, sinceEvents int64
	if query.since != nil {
		since = *query.since
	}
	rows, cur, err := p.store.PendingChanges(school, classID, since)
	if err != nil {
		writeAPIProblem(w, http.StatusInternalServerError, "internal_error", "Could not read timetable changes.")
		return
	}
	// The student's own event counter travels beside the class one. An admin adding
	// or editing one of this student's events bumps nothing class-wide — that is the
	// point of keeping them out of the class outbox — so without this a polling
	// client would never learn about them.
	events, err := p.store.StudentEventVersion(school, username)
	if err != nil {
		writeAPIProblem(w, http.StatusInternalServerError, "internal_error", "Could not read timetable changes.")
		return
	}
	// eventVersion takes part in the 304 decision only when the client opted in by
	// sending sinceEvents. A client that never sends it has an unknown last-seen
	// value, and defaulting it to 0 would make events != 0 forever, answering
	// every poll with a full 200 body to an app that had been getting 304s.
	lastSeenEvents := events
	if query.sinceEvents != nil {
		sinceEvents = *query.sinceEvents
		lastSeenEvents = sinceEvents
	}
	if query.since != nil && len(rows) == 0 && cur == since && lastSeenEvents == events {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if rows == nil {
		rows = []store.PeriodRow{}
	}
	digest := p.buildDigest(school, classID, nil, rows)
	p.writeJSON(w, map[string]any{
		"school":  school,
		"classId": classID,
		"since":   since,
		"current": cur,
		// eventVersion changes on this student's events only. A client re-fetches its
		// timetable when either counter moves. A client that ignores this field still
		// works: it sees a 200 with no class changes and re-reads the same data.
		"eventVersion": events,
		"sinceEvents":  sinceEvents,
		"summary":      digest.Summary,
		"digest":       digest,
		"changes":      rows,
	})
}

// handleTimetableStream is an SSE endpoint that streams timetable changes for
// a chosen target. It accepts the same target params as notifications/calendar
// (classId, personId, personal, teacherId, roomId, subjectId), plus
// schoolWide=true for the privileged every-class target. No target means the
// caller's own personal timetable (or their class for a session-only account).
// Every stream also carries the caller's private student-events counter.
// Heartbeats every 30s.
func (p *Proxy) handleTimetableStream(w http.ResponseWriter, r *http.Request) {
	school := p.requestSchool(r)
	u := p.sessionUserFor(r, school, "changes")
	if u == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	var req notifTargetReq
	if v := r.URL.Query().Get("classId"); v != "" {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			req.ClassID = id
		}
	}
	if v := r.URL.Query().Get("personId"); v != "" {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			req.PersonID = id
		}
	}
	if v := r.URL.Query().Get("personal"); v != "" && (v == "true" || v == "1") {
		req.Personal = true
	}
	if v := r.URL.Query().Get("teacherId"); v != "" {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			req.TeacherID = id
		}
	}
	if v := r.URL.Query().Get("roomId"); v != "" {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			req.RoomID = id
		}
	}
	if v := r.URL.Query().Get("subjectId"); v != "" {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			req.SubjectID = id
		}
	}

	schoolWide := false
	if v := r.URL.Query().Get("schoolWide"); v == "true" || v == "1" {
		schoolWide = true
	}

	explicit := req.ClassID > 0 || req.Personal || req.PersonID > 0 ||
		req.TeacherID > 0 || req.RoomID > 0 || req.SubjectID > 0

	var et string
	var eid int64
	var allowed bool
	switch {
	case schoolWide:
		// School-wide is the privileged "every class in this school" target. It is
		// explicit because the parameterless form is the legacy personal default,
		// and combining it with an element target is a caller bug, not an
		// invitation to guess which one was meant.
		if explicit {
			p.forbidden(w)
			return
		}
		if p.canWatchChangesTarget(u, school, "SCHOOL", 0, true) {
			et, eid, allowed = "", 0, true
		}
	case explicit:
		et, eid, _, allowed = p.resolveNotifTarget(school, u, false, req)
		if allowed && !p.canWatchChangesTarget(u, school, et, eid, true) {
			allowed = false
		}
	default:
		// Backward compatibility: an old app connects with just ?school= and
		// expects its own timetable. Personal uses the class as a change signal
		// and checks the student's own timetable before sending the details.
		// A session-only account with no person id
		// still gets its class stream rather than a 403.
		switch {
		case u != nil && u.Username != "#anonymous#" && u.PersonID > 0 && p.canWatchChangesTarget(u, school, "STUDENT", u.PersonID, true):
			et, eid, allowed = "STUDENT", u.PersonID, true
		case u != nil && u.Username != "#anonymous#" && u.ClassID > 0 && p.canWatchChangesTarget(u, school, "CLASS", u.ClassID, true):
			et, eid, allowed = "CLASS", u.ClassID, true
		}
	}
	if !allowed {
		p.forbidden(w)
		return
	}

	// A class/personal stream reads the class change channel; every other target
	// reads the element channel. The element subscription for STUDENT with no
	// class to watch is harmless and simply never fires.
	classID := int64(0)
	switch et {
	case "STUDENT":
		classID = u.ClassID
	case "CLASS":
		classID = eid
	}
	snapshot := map[string]any{
		"event": "snapshot", "school": school,
		"elementType": et, "elementId": eid,
	}
	var changes chan notifyMsg
	var unsub func()
	var lastClassVersion int64
	if classID > 0 {
		changes, unsub = p.hub.subscribe(school, classID)
		defer unsub()
		rows, cur, err := p.store.PendingChanges(school, classID, 0)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "could not read timetable changes")
			return
		}
		if et == "STUDENT" {
			rows, _ = p.personalChangeRows(school, u, rows)
		}
		lastClassVersion = cur
		snapshot["classId"] = classID
		snapshot["current"] = cur
		snapshot["changes"] = rows
	} else {
		changes, unsub = p.hub.subscribeElem(school, et, eid)
		defer unsub()
		snapshot["current"] = 0
		snapshot["changes"] = []any{}
	}
	// Every stream carries this user's own event counter, whatever target was
	// chosen. It is a second, structurally separate channel so another student's
	// event can never be delivered here; it leaks content only as a counter, and
	// the client refetches through an authenticated surface.
	evCh, unsubEvents := p.hub.subscribeUser(school, u.Username)
	defer unsubEvents()
	var lastStudentEventVersion int64
	if et == "STUDENT" {
		ver, err := p.store.StudentEventVersion(school, u.Username)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "could not read timetable event version")
			return
		}
		lastStudentEventVersion = ver
		snapshot["eventVersion"] = ver
	}

	stillAuthorized := func() bool {
		if !p.schoolAdmitted(school) || !p.store.FeatureEnabled(school, "changes") {
			return false
		}
		viewer := p.sessionUserFor(r, school, "changes")
		return viewer != nil && viewer.Username == u.Username && viewer.ID == u.ID &&
			(et != "STUDENT" || viewer.PersonID == eid && viewer.ClassID == classID) &&
			p.canWatchChangesTarget(viewer, school, et, eid, true)
	}

	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()

	send := func(event string, data []byte) bool {
		if !stillAuthorized() {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if data, err := json.Marshal(snapshot); err == nil {
		if !send("snapshot", data) {
			return
		}
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if !stillAuthorized() {
				return
			}
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case msg := <-changes:
			if classID > 0 && msg.Version <= lastClassVersion {
				continue
			}
			if et == "STUDENT" {
				msg.Changes, _ = p.personalChangeRows(school, u, msg.Changes)
			}
			data, err := json.Marshal(map[string]any{
				"event": "change", "school": msg.School,
				"classId": msg.ClassID, "elementType": et, "elementId": eid,
				"version": msg.Version, "changes": msg.Changes,
			})
			if err != nil {
				continue
			}
			if !send("change", data) {
				return
			}
			lastClassVersion = msg.Version
		case ev := <-evCh:
			if ev.EventVersion <= lastStudentEventVersion {
				continue
			}
			data, err := json.Marshal(map[string]any{
				"event": "student-events", "school": ev.School,
				"elementType": "STUDENT", "elementId": u.PersonID,
				"eventVersion": ev.EventVersion, "reason": ev.Reason,
			})
			if err != nil {
				continue
			}
			if !send("student-events", data) {
				return
			}
			lastStudentEventVersion = ev.EventVersion
		}
	}
}
