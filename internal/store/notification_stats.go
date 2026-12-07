package store

import "time"

type NotificationTiming struct {
	Queued      int      `json:"queued"`
	Sent        int      `json:"sent"`
	Dead        int      `json:"dead"`
	MeanSeconds *float64 `json:"meanSeconds"`
	MaxSeconds  *int     `json:"maxSeconds"`
}

func (s *Store) NotificationTiming(school string, since time.Time) (NotificationTiming, error) {
	var out NotificationTiming
	err := s.db.QueryRow(`SELECT count(*),
		count(CASE WHEN state='sent' THEN 1 END),
		count(CASE WHEN state='dead' THEN 1 END),
		avg(CASE WHEN state='sent' THEN max(0,next_attempt_at-created_at) END),
		max(CASE WHEN state='sent' THEN max(0,next_attempt_at-created_at) END)
		FROM notification_outbox WHERE school=? AND created_at>=?`, school, since.Unix()).
		Scan(&out.Queued, &out.Sent, &out.Dead, &out.MeanSeconds, &out.MaxSeconds)
	return out, err
}
