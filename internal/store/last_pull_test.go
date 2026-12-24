package store

import "testing"

func TestTouchPullAndLastPulls(t *testing.T) {
	st := openTestStore(t)
	for _, name := range []string{"alice", "bob"} {
		if err := st.UpsertUser(&User{Username: name, School: "testschool", Password: "key", Method: "key",
			PersonType: 5, PersonID: 10, ClassID: 5000}); err != nil {
			t.Fatal(err)
		}
	}
	pulls, err := st.LastPulls()
	if err != nil || len(pulls) != 2 || pulls["alice"] != 0 || pulls["bob"] != 0 {
		t.Fatalf("initial LastPulls = %v (%v), want two zeros", pulls, err)
	}
	before, err := st.GetUser("alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.TouchPull("ALICE"); err != nil {
		t.Fatal(err)
	}
	pulls, err = st.LastPulls()
	if err != nil || pulls["alice"] <= 0 || pulls["bob"] != 0 {
		t.Fatalf("LastPulls after TouchPull = %v (%v)", pulls, err)
	}
	u, err := st.GetUser("alice")
	if err != nil || !u.LastSeen.Equal(before.LastSeen) {
		t.Fatalf("TouchPull must not change last_seen: %v -> %v (%v)", before.LastSeen, u.LastSeen, err)
	}
	if err := st.Touch("alice"); err != nil {
		t.Fatal(err)
	}
	seen, err := st.LastPulls()
	if err != nil || seen["alice"] != pulls["alice"] {
		t.Fatalf("Touch changed last_pull: %v -> %v (%v)", pulls, seen, err)
	}
}

func TestLastPullClearedByCleanup(t *testing.T) {
	st := openTestStore(t)
	if err := st.UpsertUser(&User{Username: "wiped", School: "testschool", Password: "key", Method: "key",
		PersonType: 5, PersonID: 11, ClassID: 5001}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUser(&User{Username: "broken", School: "testschool",
		PersonType: 5, PersonID: 12, ClassID: 5002}); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchPull("wiped"); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchPull("broken"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClearUserData("wiped"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RepairIncompleteUser("broken"); err != nil {
		t.Fatal(err)
	}
	pulls, err := st.LastPulls()
	if err != nil || pulls["wiped"] != 0 || pulls["broken"] != 0 {
		t.Fatalf("LastPulls after cleanup = %v (%v), want zeros", pulls, err)
	}
}
