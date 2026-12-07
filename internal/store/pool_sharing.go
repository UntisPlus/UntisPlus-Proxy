package store

import (
	"database/sql"
	"encoding/json"
	"slices"

	"untis-proxy/internal/access"
)

const poolShare = access.CapPoolTimetableShare

// Only rules for sharing are needed for a pool lookup. Load the person-level
// inputs together, from the same read snapshot as the candidate accounts.
const sharingRulesSQL = `SELECT
	coalesce(links.active_person_id,0), links.persons_json,
	coalesce((SELECT effect FROM user_cap_grants
		WHERE username=?1 AND school IN ('',?2) AND capability=?3 ORDER BY school DESC LIMIT 1),0),
	coalesce((SELECT opted_in FROM user_cap_prefs
		WHERE username=?1 AND school IN ('',?2) AND capability=?3 ORDER BY school DESC LIMIT 1),1),
	(SELECT value FROM settings WHERE key=?4),
	(SELECT CASE WHEN min(grants.effect)<0 THEN -1 WHEN max(grants.effect)>0 THEN 1 ELSE 0 END
		FROM user_cap_groups ug JOIN cap_groups g ON ug.group_id=g.id
		JOIN cap_group_grants grants ON grants.group_id=g.id AND grants.capability=?3
		WHERE ug.username=?1 AND ug.school IN ('',?2) AND g.school IN ('',?2))
	FROM (SELECT 1) LEFT JOIN account_person_links links ON links.school=?2 AND links.username=?1`

type poolSharing struct {
	*permissionScope
	rules *sql.Stmt
}

func newPoolSharing(tx *sql.Tx, school string) (*poolSharing, error) {
	scope, err := newPermissionScope(tx, school)
	if err != nil {
		return nil, err
	}
	rules, err := tx.Prepare(sharingRulesSQL)
	if err != nil {
		return nil, err
	}
	return &poolSharing{scope, rules}, nil
}

func (p *poolSharing) allows(user *User) (bool, error) {
	username := norm(user.Username)
	var activeID int64
	var linkJSON, policyJSON sql.NullString
	var direct, optedIn, group int
	err := p.rules.QueryRow(username, p.school, poolShare, controlKey("default-groups", p.school, username)).
		Scan(&activeID, &linkJSON, &direct, &optedIn, &policyJSON, &group)
	if err != nil {
		return false, err
	}
	var links AccountLinks
	if linkJSON.Valid {
		links, err = decodeAccountLinks(activeID, linkJSON.String)
		if err != nil {
			return false, err
		}
	}
	policy := DefaultGroupPolicy{Inherit: true}
	if policyJSON.Valid {
		if err := json.Unmarshal([]byte(policyJSON.String), &policy); err != nil {
			return false, err
		}
	}
	if enabled, configured := p.gates[poolShare]; (configured && !enabled) || optedIn == 0 {
		return false, nil
	}
	if direct != 0 {
		return direct > 0, nil
	}
	if group != 0 || !policy.Inherit {
		return group > 0, nil
	}

	role := access.Role("parent")
	if !links.Guardian {
		role, err = p.personTypeRole(user.PersonType)
		if err != nil {
			return false, err
		}
	}
	defaults, err := p.defaultGroups(string(role))
	if err != nil {
		return false, err
	}
	everyone, err := p.defaultGroups("*")
	if err != nil {
		return false, err
	}
	if err := p.loadGroups(defaults, everyone); err != nil {
		return false, err
	}
	allowed := false
	for _, ids := range [][]int64{defaults, everyone} {
		for _, id := range ids {
			if slices.Contains(policy.ExcludedGroupIDs, id) {
				continue
			}
			effect := p.groups[id][poolShare]
			if effect == access.EffectDeny {
				return false, nil
			}
			allowed = allowed || effect == access.EffectAllow
		}
	}
	return allowed, nil
}
