package store

import (
	"testing"
	"time"
)

func TestClearUserDataKeepsAccount(t *testing.T) {
	st := openTestStore(t)
	const user = "clear-me"
	if err := st.SetDefaultSchool("testschool"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUser(&User{
		Username: user, School: "testschool", Admin: true, Method: "key",
		Password: "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP",
		PersonID: 7, PersonType: 5, ClassID: 5000, ClassName: "10a",
		Email: "test@example.invalid", DisplayName: "Test Name",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertSecret(user, "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetAccountPassword(user, "secret-password"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPerm(user, FeatureRecon, true); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSession("sid-clear", user, 5000, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAccountLinks("testschool", user, 7, []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddWebhook(&Webhook{School: "testschool", URL: "https://example.invalid/hook", CreatedBy: user}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddNtfyTopic(&NtfyTopic{School: "testschool", Topic: "topic", CreatedBy: user}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO homework_done (school, username, hw_id, done_at) VALUES ('testschool',?,1,1)`,
		`INSERT INTO absence_notes (school, username, absence_key, note, updated_at) VALUES ('testschool',?,'k','n',1)`,
		`INSERT INTO class_tokens (token, school, class_id, person_id, element_type, element_id, timezone, days, created_at, last_access, created_by)
		 VALUES ('tok','testschool',0,7,'CLASS',5000,'UTC',1,1,1,?)`,
	} {
		if _, err := st.db.Exec(q, user); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}

	n, err := st.ClearUserData(user)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("ClearUserData reported no affected rows")
	}
	u, err := st.GetUser(user)
	if err != nil || u == nil {
		t.Fatalf("ClearUserData removed the account: %v %v", u, err)
	}
	if !u.Admin || u.School != "testschool" || u.Password != "" || u.Method != "password" ||
		u.PersonID != 0 || u.ClassID != 0 || u.ClassName != "" || u.Email != "" || u.DisplayName != "" {
		t.Fatalf("account row was not cleanly reset: %+v", u)
	}
	secret, password, err := st.GetCredential(user)
	if err != nil || secret != "" || password != "" {
		t.Fatalf("credentials survived ClearUserData: %q %q %v", secret, password, err)
	}
	var rows int
	for _, q := range []string{
		`SELECT COUNT(*) FROM perms WHERE username=?`,
		`SELECT COUNT(*) FROM proxy_sessions WHERE username=?`,
		`SELECT COUNT(*) FROM homework_done WHERE username=?`,
		`SELECT COUNT(*) FROM absence_notes WHERE username=?`,
		`SELECT COUNT(*) FROM account_person_links WHERE username=?`,
		`SELECT COUNT(*) FROM webhooks WHERE created_by=?`,
		`SELECT COUNT(*) FROM ntfy_topics WHERE created_by=?`,
		`SELECT COUNT(*) FROM class_tokens WHERE created_by=?`,
		`SELECT COUNT(*) FROM class_tokens WHERE person_id=7 AND class_id=0 AND school='testschool'`,
	} {
		if err := st.db.QueryRow(q, user).Scan(&rows); err != nil {
			t.Fatalf("count %q: %v", q, err)
		}
		if rows != 0 {
			t.Fatalf("%d rows survived ClearUserData for %q", rows, q)
		}
	}
}

func TestIncompleteAccounts(t *testing.T) {
	st := openTestStore(t)
	const (
		complete   = "complete-user"
		incomplete = "incomplete-user"
		clean      = "clean-user"
	)
	for _, u := range []*User{
		{Username: complete, School: "testschool", Password: "replayable", Method: "key", PersonID: 7, ClassID: 5000},
		{Username: incomplete, School: "testschool", PersonID: 8, ClassID: 5001},
		{Username: clean, School: "testschool"},
	} {
		if err := st.UpsertUser(u); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertSecret(complete, "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPerm(incomplete, FeatureRecon, true); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSession("sid-incomplete", incomplete, 5001, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	names, err := st.IncompleteAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != incomplete {
		t.Fatalf("IncompleteAccounts = %v, want [%s]", names, incomplete)
	}
	if _, err := st.RepairIncompleteUser(incomplete); err != nil {
		t.Fatal(err)
	}
	names, err = st.IncompleteAccounts()
	if err != nil || len(names) != 0 {
		t.Fatalf("IncompleteAccounts after repair = %v (%v), want empty", names, err)
	}
	u, err := st.GetUser(incomplete)
	if err != nil || u == nil || u.PersonID != 8 || u.ClassID != 0 || u.Password != "" {
		t.Fatalf("repair lost identity or kept the class: %+v %v", u, err)
	}
	allowed, err := st.HasPerm(incomplete, FeatureRecon)
	if err != nil || !allowed {
		t.Fatalf("repair wiped the user's permissions: %v %v", allowed, err)
	}
	var sessions int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM proxy_sessions WHERE username=?`, incomplete).Scan(&sessions); err != nil || sessions != 0 {
		t.Fatalf("repair left %d active sessions (%v)", sessions, err)
	}
}

func TestLoginUpsertDoesNotWipeExistingCredential(t *testing.T) {
	st := openTestStore(t)
	const user = "credential-keeper"
	if err := st.SetDefaultSchool("testschool"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUser(&User{
		Username: user, School: "testschool", Password: "existing-key", Method: "key",
		PersonID: 7, ClassID: 5000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveLoginCredential("testschool", user, "existing-key", "existing-password"); err != nil {
		t.Fatal(err)
	}
	// An OTP-only app login carries no reusable credential.
	if err := st.UpsertLoginUser(&User{
		Username: user, School: "testschool", PersonID: 7, ClassID: 5000,
	}); err != nil {
		t.Fatal(err)
	}
	u, err := st.GetUser(user)
	if err != nil || u == nil || u.Password != "existing-key" || u.Method != "key" {
		t.Fatalf("login wiped the stored credential: %+v %v", u, err)
	}
	key, password, err := st.SchoolCredential("testschool", user)
	if err != nil || key != "existing-key" || password != "existing-password" {
		t.Fatalf("secrets row lost credential: %q %q %v", key, password, err)
	}
	// SaveLoginCredential with an empty secret (OTP-only login) must not clear
	// either stored column or lose the school association.
	if err := st.SaveLoginCredential("testschool", user, "", ""); err != nil {
		t.Fatal(err)
	}
	key, password, err = st.SchoolCredential("testschool", user)
	if err != nil || key != "existing-key" || password != "existing-password" {
		t.Fatalf("credential-binding write lost stored credential: %q %q %v", key, password, err)
	}
}

func TestNormalizeUsernamesPreservesCredentialSchool(t *testing.T) {
	st := openTestStore(t)
	if err := st.SetDefaultSchool("testschool"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUser(&User{Username: "MixedCase", School: "testschool", Password: "key-1", Method: "key"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveLoginCredential("testschool", "MixedCase", "key-1", "password-1"); err != nil {
		t.Fatal(err)
	}
	// Upserting the lowercase canonical name triggers the case-variant merge.
	if err := st.UpsertUser(&User{Username: "mixedcase", School: "testschool", PersonID: 7}); err != nil {
		t.Fatal(err)
	}
	key, password, err := st.SchoolCredential("testschool", "mixedcase")
	if err != nil || key != "key-1" || password != "password-1" {
		t.Fatalf("case merge lost credentials or school binding: %q %q %v", key, password, err)
	}
}
