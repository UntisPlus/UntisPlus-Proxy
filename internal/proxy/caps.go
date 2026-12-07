package proxy

import (
	"encoding/json"
	"strings"
)

// Upstream derives a period's `can` list from the account the request was
// authenticated as, and the app hides any UI whose capability is missing.
// Two things fall out of that and both are wrong for us:
//
//   - A pooled class is fetched with the class owner's student key, so its
//     periods carry only (READ_HOMEWORK, READ_PERIODINFO). A recon user
//     therefore sees teacher, class and room but no lesson topic, even though
//     text.lesson sits right there in the same period.
//   - A boosted user is forwarded through a teacher account, so their periods
//     carry the full teacher capability set: write/delete on lessons,
//     registrations and absences of classes they only have read access to.
//
// So we rewrite `can` on the way out: the lesson topic is always readable (it
// is part of the payload we already send), and every non-read capability is
// dropped unless the requester holds the editor flag.

// readLessonTopicCap is the capability the app needs to render the lesson-topic
// line of a period.
const readLessonTopicCap = "READ_LESSONTOPIC"

// The two capabilities that turn a period into an editable absence register. The
// app shows the register's row for READ_STUD_ABSENCE and only opens it when
// WRITE_STUD_ABSENCE is present too. They are stamped onto a synthetic event
// period for a techniker and nowhere else: the absence a techniker records there
// is a proxy-local note on the appointment, not a write to Untis, so the real
// capabilities of the underlying lesson must never be widened.
const (
	readStudAbsenceCap  = "READ_STUD_ABSENCE"
	writeStudAbsenceCap = "WRITE_STUD_ABSENCE"
)

// isSyntheticEventPeriod reports whether a decoded period was built by
// customEventPeriods rather than delivered by Untis. Every synthetic period
// carries the customEventId marker; an upstream period never does.
func isSyntheticEventPeriod(pd map[string]any) bool {
	_, ok := pd["customEventId"]
	return ok
}

// withAbsenceCaps returns the capability list plus the two absence capabilities,
// added once each and only when missing.
func withAbsenceCaps(can []any) []any {
	has := make(map[string]bool, len(can))
	for _, c := range can {
		if s, ok := c.(string); ok {
			has[s] = true
		}
	}
	for _, cap := range []string{readStudAbsenceCap, writeStudAbsenceCap} {
		if !has[cap] {
			has[cap] = true
			can = append(can, cap)
		}
	}
	return can
}

// viewerCapsWith returns the capability list a requester may see on one period.
// The editor flag is the only thing that keeps write capabilities: being an
// admin of this proxy is not the same as being allowed to write to Untis, and
// the write-method gate would refuse the call anyway, so showing the editing UI
// would just be a dead button.
func viewerCapsWith(canEdit bool, can []any) []any {
	out := make([]any, 0, len(can)+1)
	seen := make(map[string]bool, len(can))
	for _, c := range can {
		s, ok := c.(string)
		if !ok || s == "" || seen[s] {
			continue
		}
		// Everything upstream expresses without a READ_ prefix is a mutation.
		if !canEdit && !strings.HasPrefix(s, "READ_") {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	if !seen[readLessonTopicCap] {
		out = append(out, readLessonTopicCap)
	}
	return out
}

// capsInPeriod rewrites the `can` list of a single decoded period, and for a
// techniker viewing a synthetic event period adds the absence-register
// capabilities the app needs to open the local editor.
func (p *Proxy) capsInPeriod(username string, pd map[string]any) {
	p.periodCapRewriter(username)(pd)
}

// Keep capability decisions local to one response. In particular, a cold
// timetable can contain hundreds of periods but still needs one editor check.
func (p *Proxy) periodCapRewriter(username string) func(map[string]any) {
	canEdit := p.isEditor(username)
	var checkedTechnik, canSeeTechnik, canManageTechnik bool
	return func(pd map[string]any) {
		can, _ := pd["can"].([]any)
		can = viewerCapsWith(canEdit, can)
		if isSyntheticEventPeriod(pd) {
			if !checkedTechnik {
				canSeeTechnik = p.hasTechniker(username)
				canManageTechnik = canSeeTechnik && p.hasTechnikManage(username)
				checkedTechnik = true
			}
			if canManageTechnik {
				can = withAbsenceCaps(can)
			} else if canSeeTechnik {
				// View-only technikers can open the register.
				hasRead := false
				for _, c := range can {
					if s, ok := c.(string); ok && s == readStudAbsenceCap {
						hasRead = true
						break
					}
				}
				if !hasRead {
					can = append(can, readStudAbsenceCap)
				}
			}
		}
		pd["can"] = can
	}
}

// viewerBody applies viewerCaps to every period of a raw getTimetable2017
// answer. A body it cannot parse is passed through unchanged.
func (p *Proxy) viewerBody(username string, b []byte) []byte {
	var doc map[string]json.RawMessage
	if json.Unmarshal(b, &doc) != nil {
		return b
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(doc["result"], &result) != nil {
		return b
	}
	timetable, ok := p.applyViewerCaps(username, result["timetable"])
	if !ok {
		return b
	}
	result["timetable"] = timetable
	raw, err := json.Marshal(result)
	if err != nil {
		return b
	}
	doc["result"] = raw
	out, err := json.Marshal(doc)
	if err != nil {
		return b
	}
	return out
}
