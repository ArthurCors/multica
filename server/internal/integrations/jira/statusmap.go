package jira

import "strings"

// ResolveStatus maps a Jira issue onto the Multica status key it should take,
// or "" for "leave the issue alone".
//
// The map is consulted first and matched by the Jira status name, because status
// names are whatever the site's workflow calls them. The category fallback is
// what makes the shipped Done rule survive a rename: any status Jira itself
// files under the done category closes the issue, so editing a workflow does not
// silently stop tickets from closing.
//
// A row in the map always wins, including one that points at a status the
// category rule would not have chosen — the map is the user's explicit intent.
func ResolveStatus(mappings []Mapping, jiraStatusName, jiraCategory string) string {
	for _, m := range mappings {
		if m.JiraStatusName == jiraStatusName {
			return m.MulticaStatusKey
		}
	}
	// Resolved is the common workflow step meaning "work delivered, waiting on a
	// human", which is in_review rather than done. Many sites file it under the
	// done category, so without this rule a connection saved without loading the
	// map would close the issue instead of asking for review.
	if strings.EqualFold(jiraStatusName, "Resolved") {
		return "in_review"
	}
	if strings.EqualFold(jiraCategory, "done") {
		return "done"
	}
	return ""
}

// Mapping is one row of the editable status map.
type Mapping struct {
	JiraStatusName   string
	MulticaStatusKey string
}

// DefaultMappings builds the map a fresh connection starts with: every status
// the site files under the done category closes the issue, and a status literally
// named "Resolved" moves it to review instead.
//
// Resolved is the common workflow step that means "work delivered, waiting on a
// human", which is exactly Multica's in_review, so it is not a closing status
// even though many sites put it in the done category. Because Resolved is listed
// in the map it wins over the category rule below.
func DefaultMappings(statuses []Status) []Mapping {
	out := make([]Mapping, 0, len(statuses)+1)
	seen := make(map[string]bool, len(statuses))
	for _, s := range statuses {
		if s.Name == "" || seen[s.Name] {
			continue
		}
		seen[s.Name] = true
		if strings.EqualFold(s.Name, "Resolved") {
			out = append(out, Mapping{JiraStatusName: s.Name, MulticaStatusKey: "in_review"})
			continue
		}
		if strings.EqualFold(s.Category, "done") {
			out = append(out, Mapping{JiraStatusName: s.Name, MulticaStatusKey: "done"})
		}
	}
	// A site that has no status named Resolved still gets the review rule, so a
	// ticket whose status is later renamed to it behaves as the user expects.
	if !seen["Resolved"] {
		out = append(out, Mapping{JiraStatusName: "Resolved", MulticaStatusKey: "in_review"})
	}
	return out
}
