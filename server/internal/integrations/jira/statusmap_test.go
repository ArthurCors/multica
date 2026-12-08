package jira

import "testing"

func TestResolveStatus(t *testing.T) {
	mappings := []Mapping{
		{JiraStatusName: "Resolved", MulticaStatusKey: "in_review"},
		{JiraStatusName: "Closed", MulticaStatusKey: "done"},
	}
	tests := []struct {
		name     string
		status   string
		category string
		want     string
	}{
		// An exact row always wins, including one that disagrees with the category
		// rule — the map is the user's explicit intent.
		{"named row wins over done category", "Resolved", "done", "in_review"},
		{"named row wins for closed", "Closed", "done", "done"},
		// A status in the done category with no row still closes: this is what
		// makes the default survive a renamed workflow.
		{"done category fallback", "Won't Do", "done", "done"},
		{"done category is case-insensitive", "Shipped", "DONE", "done"},
		// Intermediate statuses are left alone.
		{"in progress untouched", "In Progress", "indeterminate", ""},
		{"to do untouched", "To Do", "new", ""},
		{"unknown status untouched", "Blocked", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveStatus(mappings, tc.status, tc.category); got != tc.want {
				t.Fatalf("ResolveStatus(%q, %q) = %q, want %q", tc.status, tc.category, got, tc.want)
			}
		})
	}
}

func TestResolveStatusEmptyMap(t *testing.T) {
	if got := ResolveStatus(nil, "Done", "done"); got != "done" {
		t.Fatalf("empty map should still close on done category, got %q", got)
	}
	// Resolved must reach review even with no map rows: many sites file it under
	// the done category, and closing it instead of reviewing would be wrong.
	if got := ResolveStatus(nil, "Resolved", "done"); got != "in_review" {
		t.Fatalf("empty map should still send Resolved to review, got %q", got)
	}
	if got := ResolveStatus(nil, "In Progress", "indeterminate"); got != "" {
		t.Fatalf("empty map should leave intermediate alone, got %q", got)
	}
}

func TestDefaultMappings(t *testing.T) {
	statuses := []Status{
		{Name: "To Do", Category: "new"},
		{Name: "In Progress", Category: "indeterminate"},
		{Name: "Resolved", Category: "done"},  // done category, but named Resolved
		{Name: "Closed", Category: "done"},
		{Name: "Won't Do", Category: "done"},
		{Name: "In Review", Category: "indeterminate"},
	}
	got := DefaultMappings(statuses)
	byName := make(map[string]string, len(got))
	for _, m := range got {
		byName[m.JiraStatusName] = m.MulticaStatusKey
	}

	if byName["Resolved"] != "in_review" {
		t.Fatalf("Resolved must map to in_review even though it is in the done category, got %q", byName["Resolved"])
	}
	for _, name := range []string{"Closed", "Won't Do"} {
		if byName[name] != "done" {
			t.Fatalf("%q should map to done, got %q", name, byName[name])
		}
	}
	for _, name := range []string{"To Do", "In Progress", "In Review"} {
		if _, ok := byName[name]; ok {
			t.Fatalf("%q should not be mapped by default", name)
		}
	}
}

func TestDefaultMappingsAddsResolvedWhenSiteHasNone(t *testing.T) {
	// A site whose workflow has no status literally named Resolved still gets the
	// review rule, so a later rename behaves as expected.
	got := DefaultMappings([]Status{{Name: "Closed", Category: "done"}})
	found := false
	for _, m := range got {
		if m.JiraStatusName == "Resolved" && m.MulticaStatusKey == "in_review" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected a Resolved -> in_review default even when the site has no such status")
	}
}
