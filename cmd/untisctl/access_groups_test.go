package main

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"untis-proxy/internal/access"
	"untis-proxy/internal/store"
)

func TestAccessTUICombinesAndAssignsGroups(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const school, user = "testschool", "reader"
	if err := st.UpsertUser(&store.User{Username: user, School: school, PersonType: 5}); err != nil {
		t.Fatal(err)
	}
	ntfy, err := st.SavePermissionGroup(0, school, "Ntfy", "", map[string]int{string(access.CapNotifyNtfyCreate): 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	calendar, err := st.SavePermissionGroup(0, school, "Calendar", "", map[string]int{string(access.CapCalendarClassMint): 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	input := fmt.Sprintf("3\n%d %d\nEveryday\ny\n0\n", ntfy, calendar)
	if err := runAccessTUI(st, school, strings.NewReader(input), &output); err != nil ||
		!strings.Contains(output.String(), "Created unassigned group") {
		t.Fatalf("group creation failed: %v\n%s", err, output.String())
	}
	groups, err := st.ListCapGroups(school)
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	for _, group := range groups {
		if group.Name == "Everyday" {
			id = group.ID
		}
	}
	_, grants, err := st.GetCapGroup(id)
	if err != nil || len(grants) != 2 {
		t.Fatalf("invalid saved rules: %v (%v)", grants, err)
	}
	for _, step := range []struct {
		action   int
		expected bool
	}{{4, true}, {5, false}} {
		input := fmt.Sprintf("%d\n%d\n%s\n0\n", step.action, id, user)
		if err := runAccessTUI(st, school, strings.NewReader(input), io.Discard); err != nil {
			t.Fatal(err)
		}
		assigned, err := st.ListUserCapGroups(school, user)
		if err != nil || slices.ContainsFunc(assigned, func(group store.CapGroup) bool { return group.ID == id }) != step.expected {
			t.Fatalf("unexpected assignments: %v (%v)", assigned, err)
		}
	}
}
