package store

import (
	"path/filepath"
	"testing"
)

func TestLiveAccessResultRoundTrip(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "live-access.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, found, err := st.LiveAccessResult("testschool", "learner"); err != nil || found {
		t.Fatalf("unexpected initial live access: found=%v err=%v", found, err)
	}
	want := LiveAccessResult{
		CredentialStatus:    "valid",
		CredentialCheckedAt: "2026-12-29T20:00:00Z",
		PersonalStatus:      "observed_nonempty",
		PersonalPeriods:     6,
		PersonalCheckedAt:   "2026-12-29T20:00:00Z",
		RoomsStatus:         "upstream_access_denied",
		TeachersStatus:      "empty_in_window",
		ViewsCheckedAt:      "2026-12-29T20:00:00Z",
	}
	if err := st.SaveLiveAccessResult("testschool", "Learner", want); err != nil {
		t.Fatal(err)
	}
	got, found, err := st.LiveAccessResult("testschool", "learner")
	if err != nil || !found || got != want {
		t.Fatalf("live access round trip = (%+v, %v, %v), want %+v", got, found, err, want)
	}
	other, found, err := st.LiveAccessResult("otherschool", "learner")
	if err != nil || found || other != (LiveAccessResult{}) {
		t.Fatalf("live access leaked across schools: %+v %v %v", other, found, err)
	}
}

func TestNegativePersonIDNeverPersists(t *testing.T) {
	st := openTestStore(t)
	if err := st.UpsertUser(&User{Username: "generic", School: "testschool", PersonID: -1, PersonType: 16}); err != nil {
		t.Fatal(err)
	}
	u, err := st.GetUser("generic")
	if err != nil || u == nil || u.PersonID != 0 {
		t.Fatalf("stored user = %+v (%v), want person id 0", u, err)
	}
}

func TestAccountReviewRoundTrip(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "review.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, found, err := st.AccountReview("testschool", "generic"); err != nil || found {
		t.Fatalf("unexpected initial review: found=%v err=%v", found, err)
	}
	want := AccountReview{Note: "No school person upstream", ReviewedAt: "2026-12-29T21:00:00Z"}
	if err := st.SaveAccountReview("testschool", "Generic", want); err != nil {
		t.Fatal(err)
	}
	got, found, err := st.AccountReview("testschool", "generic")
	if err != nil || !found || got != want {
		t.Fatalf("review round trip = (%+v, %v, %v), want %+v", got, found, err, want)
	}
	if err := st.ClearAccountReview("testschool", "generic"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := st.AccountReview("testschool", "generic"); found {
		t.Fatal("review was not cleared")
	}
}
