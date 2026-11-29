package gui

import (
	"reflect"
	"testing"
)

func TestFilterGuiFontDisplayChoices(t *testing.T) {
	choices := []string{"DejaVu Sans Mono", "Noto Sans", "Liberation Mono"}
	for _, tc := range []struct {
		name  string
		query string
		want  []string
	}{
		{name: "empty query copies all choices", want: choices},
		{name: "trimmed case-insensitive substring", query: "  mOnO ", want: []string{"DejaVu Sans Mono", "Liberation Mono"}},
		{name: "no match is empty", query: "serif", want: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := filterGuiFontDisplayChoices(choices, tc.query)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("filterGuiFontDisplayChoices(%q) = %v, want %v", tc.query, got, tc.want)
			}
		})
	}
}

func TestGuiFontComboShouldCloseMenu(t *testing.T) {
	for _, tc := range []struct {
		text  string
		count int
		want  bool
	}{
		{text: "  ", count: 4, want: true},
		{text: "unknown", count: 0, want: true},
		{text: "Mono", count: 2, want: false},
	} {
		if got := guiFontComboShouldCloseMenu(tc.text, tc.count); got != tc.want {
			t.Errorf("guiFontComboShouldCloseMenu(%q, %d) = %v, want %v", tc.text, tc.count, got, tc.want)
		}
	}
}

func TestConfigureGuiFontComboAcceptsNil(t *testing.T) {
	ConfigureGuiFontCombo(nil, []string{"Mono"})
}
