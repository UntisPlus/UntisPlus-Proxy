package store

import (
	"encoding/json"
	"sort"
)

type SchoolUserCount struct {
	Total      int
	Incomplete int
}

// A usable identity or stored credential is sufficient. Code-only accounts
// with a known identity and manually enrolled administrators are protected.
const completeSchoolAccount = `(u.person_id > 0 OR u.admin <> 0 OR trim(u.password) <> ''
	OR trim(coalesce(c.secret,'')) <> '' OR trim(coalesce(c.password,'')) <> '')`

const userSchoolKey = `coalesce(nullif(lower(trim(u.school)),''),lower(trim(?)))`

func (s *Store) SchoolUserCounts(defaultSchool string) (map[string]SchoolUserCount, error) {
	rows, err := s.db.Query(`SELECT `+userSchoolKey+`, count(*), sum(CASE WHEN `+completeSchoolAccount+` THEN 0 ELSE 1 END)
		FROM users u LEFT JOIN secrets c ON c.username=u.username
		WHERE u.username <> '#anonymous#' GROUP BY 1`, defaultSchool)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]SchoolUserCount{}
	for rows.Next() {
		var school string
		var count SchoolUserCount
		if err := rows.Scan(&school, &count.Total, &count.Incomplete); err != nil {
			return nil, err
		}
		counts[school] = count
	}
	return counts, rows.Err()
}

// CleanUnusedSchools rechecks eligibility in the delete statement so a
// completed login between preview and confirmation protects its school.
func (s *Store) CleanUnusedSchools(defaultSchool string, names []string) ([]string, error) {
	requested, err := json.Marshal(names)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`DELETE FROM schools
		WHERE school IN (SELECT value FROM json_each(?))
		AND lower(trim(school)) <> lower(trim(?))
		AND NOT EXISTS (
			SELECT 1 FROM users u LEFT JOIN secrets c ON c.username=u.username
			WHERE u.username <> '#anonymous#' AND `+userSchoolKey+`=lower(trim(schools.school))
				AND `+completeSchoolAccount+`
		) RETURNING school`, string(requested), defaultSchool, defaultSchool)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	removed := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		removed = append(removed, name)
	}
	sort.Strings(removed)
	return removed, rows.Err()
}
