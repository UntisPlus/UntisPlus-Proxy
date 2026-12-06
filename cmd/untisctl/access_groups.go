package main

import (
	"bufio"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"untis-proxy/internal/store"
)

func printAccessGroups(out io.Writer, groups []store.CapGroup) {
	fmt.Fprintf(out, "%-5s %-20s %-30s %s\n", "ID", "SCHOOL", "NAME", "DESCRIPTION")
	for _, g := range groups {
		fmt.Fprintf(out, "%-5d %-20s %-30s %s\n", g.ID, g.School, g.Name, g.Description)
	}
}

func parseAccessGroupIDs(values []string) ([]int64, error) {
	ids := make([]int64, 0, len(values))
	for _, value := range values {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid group ID %q", value)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func printPermissionRules(out io.Writer, grants map[string]int, conflicts []string) {
	for _, key := range slices.Sorted(maps.Keys(grants)) {
		effect := "Allow"
		if grants[key] < 0 {
			effect = "Block"
		}
		fmt.Fprintf(out, "%-5s  %s\n", effect, key)
	}
	if len(conflicts) > 0 {
		fmt.Fprintln(out, "Block won for:", strings.Join(conflicts, ", "))
	}
}

func cmdCombineCapGroups(st *store.Store, args []string) {
	if len(args) < 4 || (args[0] == "combine" && len(args) < 5) {
		fatal("use access groups combine-preview SCHOOL GROUP_ID GROUP_ID... or combine SCHOOL NAME GROUP_ID GROUP_ID...")
	}
	school := strings.TrimSpace(args[1])
	preview := args[0] == "combine-preview"
	values := args[2:]
	if !preview {
		values = args[3:]
	}
	ids, err := parseAccessGroupIDs(values)
	if err != nil {
		fatal("%v", err)
	}
	result, err := st.CombinePermissionGroups(school, ids)
	if err != nil {
		fatal("combine groups: %v", err)
	}
	if preview {
		printPermissionRules(os.Stdout, result.Grants, result.Conflicts)
		return
	}
	id, err := st.SavePermissionGroup(0, school, args[2], "", result.Grants, "")
	if err != nil {
		fatal("save combined group: %v", err)
	}
	printPermissionRules(os.Stdout, result.Grants, result.Conflicts)
	fmt.Printf("Created unassigned group %q (ID %d).\n", strings.TrimSpace(args[2]), id)
}

func runAccessTUI(st *store.Store, school string, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	prompt := func(label string) string {
		fmt.Fprint(out, label)
		if !scanner.Scan() {
			return ""
		}
		return strings.TrimSpace(scanner.Text())
	}
	fmt.Fprintf(out, "Permission groups for %s\n", school)
	for {
		fmt.Fprintln(out, "\n1. List groups\n2. Show group rules\n3. Combine groups\n4. Assign a group\n5. Unassign a group\n6. Show a person's groups\n0. Exit")
		choice := prompt("Choose an action: ")
		if choice == "" || choice == "0" {
			return scanner.Err()
		}
		if err := accessTUIAction(st, school, choice, prompt, out); err != nil {
			fmt.Fprintln(out, err)
		}
	}
}

func accessTUIAction(st *store.Store, school, choice string, prompt func(string) string, out io.Writer) error {
	switch choice {
	case "1":
		groups, err := st.ListCapGroups(school)
		if err != nil {
			return err
		}
		printAccessGroups(out, groups)
	case "2", "4", "5":
		ids, err := parseAccessGroupIDs([]string{prompt("Group ID: ")})
		if err != nil {
			return err
		}
		group, grants, err := st.GetCapGroup(ids[0])
		if err != nil {
			return err
		}
		if group == nil || (group.School != "" && group.School != school) {
			return fmt.Errorf("group is unavailable in this school")
		}
		if choice == "2" {
			rules := map[string]int{}
			for _, grant := range grants {
				rules[grant.Capability] = grant.Effect
			}
			fmt.Fprintln(out, group.Name)
			printPermissionRules(out, rules, nil)
			return nil
		}
		user := prompt("Username: ")
		account, err := st.GetUser(user)
		if err != nil {
			return err
		}
		if account == nil || !strings.EqualFold(account.School, school) {
			return fmt.Errorf("account is unavailable in this school")
		}
		if choice == "4" {
			err = st.AssignUserCapGroup(school, account.Username, group.ID)
		} else {
			err = st.UnassignUserCapGroup(school, account.Username, group.ID)
		}
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "Saved direct group assignments.")
	case "3":
		ids, err := parseAccessGroupIDs(strings.Fields(prompt("Group IDs separated by spaces: ")))
		if err != nil {
			return err
		}
		result, err := st.CombinePermissionGroups(school, ids)
		if err != nil {
			return err
		}
		printPermissionRules(out, result.Grants, result.Conflicts)
		name := prompt("New group name (blank cancels): ")
		if name == "" || !strings.EqualFold(prompt("Save as a new unassigned group? [y/N]: "), "y") {
			return nil
		}
		id, err := st.SavePermissionGroup(0, school, name, "", result.Grants, "")
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Created unassigned group %q (ID %d).\n", name, id)
	case "6":
		user := prompt("Username: ")
		groups, err := st.ListUserCapGroups(school, user)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "Directly assigned groups")
		printAccessGroups(out, groups)
	default:
		fmt.Fprintln(out, "Choose one of the numbered actions.")
	}
	return nil
}
