package api

import (
	"testing"

	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
	"google.golang.org/protobuf/proto"
)

var testFilters = []rawFilter{
	{kind: kindCheckBox, name: "Completed"},
	{kind: kindHeader, name: "Content"},
	{kind: kindGroup, name: "Genres", children: []rawFilter{
		{kind: kindTriState, name: "Action", triDefault: suwayomi.TriStateInclude},
		{kind: kindTriState, name: "Drama"},
	}},
	{kind: kindSeparator},
	{kind: kindGroup, name: "Advanced", children: []rawFilter{
		{kind: kindText, name: "Author"},
		{kind: kindSelect, name: "Mode", values: []string{"And", "Or"}, selectDefault: 1},
	}},
	{kind: kindSort, name: "Sort", values: []string{"Title", "Date"}, hasSort: true, sortIndex: 1},
}

func TestFilterGroups(t *testing.T) {
	sections := filterGroups(testFilters)

	type section struct {
		title string
		ids   []string
	}
	want := []section{
		{"", []string{"0"}},
		{"Content", []string{"2/t"}},
		{"Advanced", []string{"4.0", "4.1"}},
		{"", []string{"5"}},
	}
	if len(sections) != len(want) {
		t.Fatalf("got %d sections, want %d: %v", len(sections), len(want), sections)
	}
	for i, s := range sections {
		var ids []string
		for _, f := range s.GetFilters() {
			ids = append(ids, f.GetId())
		}
		if s.GetTitle() != want[i].title || len(ids) != len(want[i].ids) {
			t.Errorf("section %d = %q %v, want %q %v", i, s.GetTitle(), ids, want[i].title, want[i].ids)
			continue
		}
		for j := range ids {
			if ids[j] != want[i].ids[j] {
				t.Errorf("section %d = %v, want %v", i, ids, want[i].ids)
			}
		}
	}

	genres := sections[1].GetFilters()[0].GetChoices()
	if !genres.GetAllowExclude() || len(genres.GetOptions()) != 2 || len(genres.GetDefaultIncludedIds()) != 1 || genres.GetDefaultIncludedIds()[0] != "0" {
		t.Errorf("genres = %v", genres)
	}
	if mode := sections[2].GetFilters()[1].GetSelect(); mode.GetDefaultOptionId() != "1" {
		t.Errorf("mode default = %q", mode.GetDefaultOptionId())
	}

	// Headers without filters and empty groups do not produce empty sections.
	sparse := filterGroups([]rawFilter{
		{kind: kindHeader, name: "Note only"},
		{kind: kindHeader, name: "Real"},
		{kind: kindCheckBox, name: "Completed"},
		{kind: kindGroup, name: "Empty"},
		{kind: kindHeader, name: "Trailing"},
	})
	if len(sparse) != 1 || sparse[0].GetTitle() != "Real" || len(sparse[0].GetFilters()) != 1 {
		t.Errorf("sparse sections = %v, want single 'Real' section", sparse)
	}
}

func TestFilterChanges(t *testing.T) {
	values := []*musubiv1.FilterValue{
		{FilterId: proto.String("0"), Value: &musubiv1.FilterValue_Toggle{Toggle: true}},
		{FilterId: proto.String("2/t"), Value: &musubiv1.FilterValue_Choices{Choices: &musubiv1.ChoicesValue{ExcludedIds: []string{"1"}}}},
		{FilterId: proto.String("4.0"), Value: &musubiv1.FilterValue_Text{Text: "Oda"}},
		{FilterId: proto.String("5"), Value: &musubiv1.FilterValue_Sort{Sort: &musubiv1.SortValue{OptionId: proto.String("0"), Ascending: proto.Bool(true)}}},
	}
	changes, err := filterChanges(values, testFilters)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 5 {
		t.Fatalf("got %d changes, want 5: %+v", len(changes), changes)
	}

	if c := changes[0]; c.Position != 0 || c.CheckBoxState == nil || !*c.CheckBoxState {
		t.Errorf("toggle change = %+v", c)
	}
	// Every option of a choices group is set, so a default the user cleared
	// is cleared upstream too.
	if c := changes[1]; c.Position != 2 || c.GroupChange.Position != 0 || *c.GroupChange.TriState != suwayomi.TriStateIgnore {
		t.Errorf("first genre change = %+v %+v", c, c.GroupChange)
	}
	if c := changes[2]; c.Position != 2 || c.GroupChange.Position != 1 || *c.GroupChange.TriState != suwayomi.TriStateExclude {
		t.Errorf("second genre change = %+v %+v", c, c.GroupChange)
	}
	if c := changes[3]; c.Position != 4 || c.GroupChange.Position != 0 || *c.GroupChange.TextState != "Oda" {
		t.Errorf("text change = %+v %+v", c, c.GroupChange)
	}
	if c := changes[4]; c.Position != 5 || c.SortState.Index != 0 || !c.SortState.Ascending {
		t.Errorf("sort change = %+v", c)
	}

	for _, bad := range []*musubiv1.FilterValue{
		{FilterId: proto.String("9/t"), Value: &musubiv1.FilterValue_Choices{Choices: &musubiv1.ChoicesValue{}}},
		{FilterId: proto.String("4/c"), Value: &musubiv1.FilterValue_Choices{Choices: &musubiv1.ChoicesValue{}}},
		{FilterId: proto.String("2/c"), Value: &musubiv1.FilterValue_Choices{Choices: &musubiv1.ChoicesValue{}}},
		{FilterId: proto.String("2/t"), Value: &musubiv1.FilterValue_Choices{Choices: &musubiv1.ChoicesValue{IncludedIds: []string{"9"}}}},
		{FilterId: proto.String("2/t"), Value: &musubiv1.FilterValue_Choices{Choices: &musubiv1.ChoicesValue{IncludedIds: []string{"0"}, ExcludedIds: []string{"0"}}}},
		{FilterId: proto.String("2/t"), Value: &musubiv1.FilterValue_Toggle{Toggle: true}},
		{FilterId: proto.String("2.0"), Value: &musubiv1.FilterValue_TriState{TriState: musubiv1.TriState_TRI_STATE_TRUE}},
		{FilterId: proto.String("99"), Value: &musubiv1.FilterValue_Toggle{Toggle: true}},
		{FilterId: proto.String("4.9"), Value: &musubiv1.FilterValue_Text{Text: "x"}},
		{FilterId: proto.String("0"), Value: &musubiv1.FilterValue_Text{Text: "x"}},
		{FilterId: proto.String("4.1"), Value: &musubiv1.FilterValue_SelectOptionId{SelectOptionId: "9"}},
		{FilterId: proto.String("5"), Value: &musubiv1.FilterValue_Sort{Sort: &musubiv1.SortValue{OptionId: proto.String("9")}}},
		{FilterId: proto.String("x"), Value: &musubiv1.FilterValue_Toggle{Toggle: true}},
		{FilterId: proto.String("0")},
	} {
		if _, err := filterChanges([]*musubiv1.FilterValue{bad}, testFilters); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
