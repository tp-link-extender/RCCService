package main

import (
	"regexp"
	"slices"
	"testing"
)

var placeholderPattern = regexp.MustCompile("_[A-Z][A-Z0-9_]*")

// templatePlaceholders lists the distinct placeholders a template carries, sorted
func templatePlaceholders(template string) (found []string) {
	seen := map[string]bool{}

	for _, p := range placeholderPattern.FindAllString(template, -1) {
		if !seen[p] {
			seen[p] = true
			found = append(found, p)
		}
	}

	slices.Sort(found)

	return
}

// TestTemplatePlaceholders pins which placeholders each template carries, so a template and the code filling it cannot drift apart unnoticed: renaming or dropping a placeholder here, or adding one without a fill, fails this test
func TestTemplatePlaceholders(t *testing.T) {
	cases := map[string]struct {
		template string
		want []string
	}{
		"close.xml": {
			template: closeTemplate,
			want: {"_TASK_ID"},
		},
		"host.xml": {
			template: hostTemplate,
			want: {"_EXPIRATION", "_HOST_SCRIPT", "_TASK_ID"},
		},
		"hostEpilogue": {
			template: hostEpilogue,
			want: {"_PING_URL"},
		},
		"rccHostScript": {
			template: rccHostScript,
			want: {
				"_BASE_URL",
				"_CHECK_PLAYERS_URL",
				"_HOSTPING_URL",
				"_MAP_LOCATION",
				"_PERSISTENCE_TOKEN",
				"_PLACE_ID",
				"_PRESENCE_PING",
				"_PROFILE_MARKER",
				"_PROFILE_ROOT",
				"_SERVER_PORT",
				"_SERVER_TICKET",
				"_VALIDATE_JOIN_URL",
			},
		},
		"render.xml": {
			template: renderTemplate,
			want: {"_RENDER_SCRIPT", "_TASK_ID"},
		},
		"renew.xml": {
			template: renewTemplate,
			want: {"_RENEW_SECONDS", "_TASK_ID"},
		},
	}

	for name, tc := range cases {
		if got := templatePlaceholders(tc.template); !slices.Equal(got, tc.want) {
			t.Errorf("%s placeholders = %v, want %v", name, got, tc.want)
		}
	}
}
