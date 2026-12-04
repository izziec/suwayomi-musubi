package api

import (
	"slices"
	"strconv"
	"strings"

	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
	"google.golang.org/protobuf/proto"
)

// Filter IDs encode where a filter sits in Suwayomi's list, which is how
// Suwayomi addresses filter changes:
//
//	"3"    the filter at position 3
//	"3.1"  child 1 of the group at position 3
//	"3/c"  the group at position 3, shown as choices of check boxes
//	"3/t"  the group at position 3, shown as choices of tri-states

type filterKind int

const (
	kindHeader filterKind = iota
	kindSeparator
	kindCheckBox
	kindTriState
	kindText
	kindSelect
	kindSort
	kindGroup
)

// rawFilter flattens the per-level types genqlient generates.
type rawFilter struct {
	kind          filterKind
	name          string
	checkDefault  bool
	triDefault    suwayomi.TriState
	textDefault   string
	values        []string
	selectDefault int
	hasSort       bool
	sortIndex     int
	sortAscending bool
	children      []rawFilter
}

func sourceFilters(filters []suwayomi.SourceFiltersSourceSourceTypeFiltersFilter) []rawFilter {
	out := make([]rawFilter, 0, len(filters))
	for _, f := range filters {
		var r rawFilter
		switch f := f.(type) {
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersHeaderFilter:
			r = rawFilter{kind: kindHeader, name: f.Name}
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersCheckBoxFilter:
			r = rawFilter{kind: kindCheckBox, name: f.Name, checkDefault: f.CheckBoxDefault}
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersTriStateFilter:
			r = rawFilter{kind: kindTriState, name: f.Name, triDefault: f.TriStateDefault}
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersTextFilter:
			r = rawFilter{kind: kindText, name: f.Name, textDefault: f.TextDefault}
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersSelectFilter:
			r = rawFilter{kind: kindSelect, name: f.Name, values: f.Values, selectDefault: f.SelectDefault}
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersSortFilter:
			r = rawFilter{kind: kindSort, name: f.Name, values: f.Values}
			if f.SortDefault != nil {
				r.hasSort, r.sortIndex, r.sortAscending = true, f.SortDefault.Index, f.SortDefault.Ascending
			}
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersGroupFilter:
			r = rawFilter{kind: kindGroup, name: f.Name, children: groupFilters(f.Filters)}
		default:
			r = rawFilter{kind: kindSeparator}
		}
		out = append(out, r)
	}
	return out
}

func groupFilters(filters []suwayomi.SourceFiltersSourceSourceTypeFiltersGroupFilterFiltersFilter) []rawFilter {
	out := make([]rawFilter, 0, len(filters))
	for _, f := range filters {
		var r rawFilter
		switch f := f.(type) {
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersGroupFilterFiltersCheckBoxFilter:
			r = rawFilter{kind: kindCheckBox, name: f.Name, checkDefault: f.CheckBoxDefault}
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersGroupFilterFiltersTriStateFilter:
			r = rawFilter{kind: kindTriState, name: f.Name, triDefault: f.TriStateDefault}
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersGroupFilterFiltersTextFilter:
			r = rawFilter{kind: kindText, name: f.Name, textDefault: f.TextDefault}
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersGroupFilterFiltersSelectFilter:
			r = rawFilter{kind: kindSelect, name: f.Name, values: f.Values, selectDefault: f.SelectDefault}
		case *suwayomi.SourceFiltersSourceSourceTypeFiltersGroupFilterFiltersSortFilter:
			r = rawFilter{kind: kindSort, name: f.Name, values: f.Values}
			if f.SortDefault != nil {
				r.hasSort, r.sortIndex, r.sortAscending = true, f.SortDefault.Index, f.SortDefault.Ascending
			}
		default:
			r = rawFilter{kind: kindSeparator}
		}
		out = append(out, r)
	}
	return out
}

// choiceKind reports whether a group can be shown as one choices filter: all
// check boxes, or all tri-states.
func choiceKind(group rawFilter) (filterKind, bool) {
	if len(group.children) == 0 {
		return 0, false
	}
	kind := group.children[0].kind
	if kind != kindCheckBox && kind != kindTriState {
		return 0, false
	}
	for _, c := range group.children {
		if c.kind != kind {
			return 0, false
		}
	}
	return kind, true
}

// filterGroups arranges Suwayomi's flat filter list into groups: a header
// starts one, a separator ends one, and a Suwayomi group that is not a plain
// list of choices becomes a group of its own.
func filterGroups(filters []rawFilter) []*musubiv1.FilterGroup {
	var sections []*musubiv1.FilterGroup
	current := &musubiv1.FilterGroup{}
	flush := func() {
		if len(current.Filters) > 0 {
			sections = append(sections, current)
		}
		current = &musubiv1.FilterGroup{}
	}

	for i, f := range filters {
		id := strconv.Itoa(i)
		switch f.kind {
		case kindHeader:
			flush()
			current.Title = proto.String(f.name)
		case kindSeparator:
			if len(current.Filters) > 0 {
				flush()
			}
		case kindGroup:
			if kind, ok := choiceKind(f); ok {
				current.Filters = append(current.Filters, choicesFilter(id, f, kind))
				continue
			}
			flush()
			current.Title = proto.String(f.name)
			for j, child := range f.children {
				if leaf := leafFilter(id+"."+strconv.Itoa(j), child); leaf != nil {
					current.Filters = append(current.Filters, leaf)
				}
			}
			flush()
		default:
			if leaf := leafFilter(id, f); leaf != nil {
				current.Filters = append(current.Filters, leaf)
			}
		}
	}
	flush()
	return sections
}

func choicesFilter(id string, group rawFilter, kind filterKind) *musubiv1.Filter {
	choices := &musubiv1.FilterChoices{AllowExclude: proto.Bool(kind == kindTriState)}
	suffix := "/c"
	if kind == kindTriState {
		suffix = "/t"
	}
	for j, child := range group.children {
		optionID := strconv.Itoa(j)
		choices.Options = append(choices.Options, option(optionID, child.name))
		switch {
		case kind == kindCheckBox && child.checkDefault, kind == kindTriState && child.triDefault == suwayomi.TriStateInclude:
			choices.DefaultIncludedIds = append(choices.DefaultIncludedIds, optionID)
		case kind == kindTriState && child.triDefault == suwayomi.TriStateExclude:
			choices.DefaultExcludedIds = append(choices.DefaultExcludedIds, optionID)
		}
	}
	return &musubiv1.Filter{
		Id:    proto.String(id + suffix),
		Label: proto.String(group.name),
		Kind:  &musubiv1.Filter_Choices{Choices: choices},
	}
}

func leafFilter(id string, f rawFilter) *musubiv1.Filter {
	filter := &musubiv1.Filter{Id: proto.String(id), Label: proto.String(f.name)}
	switch f.kind {
	case kindCheckBox:
		filter.Kind = &musubiv1.Filter_Toggle{Toggle: &musubiv1.FilterToggle{DefaultValue: proto.Bool(f.checkDefault)}}
	case kindTriState:
		ts := &musubiv1.FilterTriState{}
		if state := triState(f.triDefault); state != musubiv1.TriState_TRI_STATE_UNSPECIFIED {
			ts.DefaultValue = state.Enum()
		}
		filter.Kind = &musubiv1.Filter_TriState{TriState: ts}
	case kindText:
		filter.Kind = &musubiv1.Filter_Text{Text: &musubiv1.FilterText{DefaultValue: proto.String(f.textDefault)}}
	case kindSelect:
		filter.Kind = &musubiv1.Filter_Select{Select: &musubiv1.FilterSelect{
			Options:         options(f.values),
			DefaultOptionId: proto.String(strconv.Itoa(f.selectDefault)),
		}}
	case kindSort:
		sort := &musubiv1.FilterSort{Options: options(f.values)}
		if f.hasSort {
			sort.DefaultValue = &musubiv1.SortValue{
				OptionId:  proto.String(strconv.Itoa(f.sortIndex)),
				Ascending: proto.Bool(f.sortAscending),
			}
		}
		filter.Kind = &musubiv1.Filter_Sort{Sort: sort}
	default:
		return nil
	}
	return filter
}

func options(values []string) []*musubiv1.FilterOption {
	out := make([]*musubiv1.FilterOption, len(values))
	for i, v := range values {
		out[i] = option(strconv.Itoa(i), v)
	}
	return out
}

func option(id, label string) *musubiv1.FilterOption {
	return &musubiv1.FilterOption{Id: proto.String(id), Label: proto.String(label)}
}

// A tri-state's true is Suwayomi's include, and its false is exclude.
func triState(s suwayomi.TriState) musubiv1.TriState {
	switch s {
	case suwayomi.TriStateInclude:
		return musubiv1.TriState_TRI_STATE_TRUE
	case suwayomi.TriStateExclude:
		return musubiv1.TriState_TRI_STATE_FALSE
	default:
		return musubiv1.TriState_TRI_STATE_UNSPECIFIED
	}
}

func suwayomiTriState(s musubiv1.TriState) suwayomi.TriState {
	switch s {
	case musubiv1.TriState_TRI_STATE_TRUE:
		return suwayomi.TriStateInclude
	case musubiv1.TriState_TRI_STATE_FALSE:
		return suwayomi.TriStateExclude
	default:
		return suwayomi.TriStateIgnore
	}
}

// filterChanges turns filter values into Suwayomi filter changes. filters is
// the source's current filter list, which choices need to set every option.
func filterChanges(values []*musubiv1.FilterValue, filters []rawFilter) ([]suwayomi.FilterChangeInput, error) {
	var changes []suwayomi.FilterChangeInput
	for _, v := range values {
		id := v.GetFilterId()

		if position, kind, ok := strings.Cut(id, "/"); ok {
			i, err := parseID("filter", position)
			if err != nil || i >= len(filters) || filters[i].kind != kindGroup || (kind != "c" && kind != "t") {
				return nil, invalid("unknown filter %q", id)
			}
			ck, ok := choiceKind(filters[i])
			if !ok || (kind == "c" && ck != kindCheckBox) || (kind == "t" && ck != kindTriState) {
				return nil, invalid("unknown filter %q", id)
			}
			choice, ok := v.Value.(*musubiv1.FilterValue_Choices)
			if !ok || choice.Choices == nil {
				return nil, invalid("filter %q takes choices", id)
			}
			if kind == "c" && len(choice.Choices.GetExcludedIds()) > 0 {
				return nil, invalid("filter %q does not allow exclusions", id)
			}
			for _, optID := range choice.Choices.GetIncludedIds() {
				n, err := parseID("option", optID)
				if err != nil || n >= len(filters[i].children) {
					return nil, invalid("unknown option %q for filter %q", optID, id)
				}
			}
			for _, optID := range choice.Choices.GetExcludedIds() {
				n, err := parseID("option", optID)
				if err != nil || n >= len(filters[i].children) {
					return nil, invalid("unknown option %q for filter %q", optID, id)
				}
				if slices.Contains(choice.Choices.GetIncludedIds(), optID) {
					return nil, invalid("option %q cannot be both included and excluded", optID)
				}
			}
			for j := range filters[i].children {
				optionID := strconv.Itoa(j)
				child := suwayomi.FilterChangeInput{Position: j}
				included := slices.Contains(choice.Choices.GetIncludedIds(), optionID)
				if kind == "c" {
					child.CheckBoxState = proto.Bool(included)
				} else {
					state := suwayomi.TriStateIgnore
					if included {
						state = suwayomi.TriStateInclude
					} else if slices.Contains(choice.Choices.GetExcludedIds(), optionID) {
						state = suwayomi.TriStateExclude
					}
					child.TriState = &state
				}
				changes = append(changes, suwayomi.FilterChangeInput{Position: i, GroupChange: &child})
			}
			continue
		}

		position, childPosition, inGroup := strings.Cut(id, ".")
		i, err := parseID("filter", position)
		if err != nil || i >= len(filters) {
			return nil, invalid("unknown filter %q", id)
		}
		def := filters[i]
		change := suwayomi.FilterChangeInput{Position: i}
		target := &change
		if inGroup {
			j, err := parseID("filter", childPosition)
			if err != nil || def.kind != kindGroup || j >= len(def.children) {
				return nil, invalid("unknown filter %q", id)
			}
			if _, isChoices := choiceKind(def); isChoices {
				return nil, invalid("unknown filter %q", id)
			}
			def = def.children[j]
			change.GroupChange = &suwayomi.FilterChangeInput{Position: j}
			target = change.GroupChange
		}

		switch value := v.Value.(type) {
		case *musubiv1.FilterValue_Toggle:
			if def.kind != kindCheckBox {
				return nil, invalid("filter %q does not take a toggle", id)
			}
			target.CheckBoxState = proto.Bool(value.Toggle)
		case *musubiv1.FilterValue_TriState:
			if def.kind != kindTriState {
				return nil, invalid("filter %q does not take a tri-state", id)
			}
			state := suwayomiTriState(value.TriState)
			target.TriState = &state
		case *musubiv1.FilterValue_Text:
			if def.kind != kindText {
				return nil, invalid("filter %q does not take text", id)
			}
			target.TextState = proto.String(value.Text)
		case *musubiv1.FilterValue_SelectOptionId:
			if def.kind != kindSelect {
				return nil, invalid("filter %q does not take a selection", id)
			}
			n, err := parseID("option", value.SelectOptionId)
			if err != nil || n >= len(def.values) {
				return nil, invalid("unknown option %q for filter %q", value.SelectOptionId, id)
			}
			target.SelectState = &n
		case *musubiv1.FilterValue_Sort:
			if def.kind != kindSort || value.Sort == nil {
				return nil, invalid("filter %q does not take a sort", id)
			}
			n, err := parseID("option", value.Sort.GetOptionId())
			if err != nil || n >= len(def.values) {
				return nil, invalid("unknown option %q for filter %q", value.Sort.GetOptionId(), id)
			}
			target.SortState = &suwayomi.SortSelectionInput{Index: n, Ascending: value.Sort.GetAscending()}
		default:
			return nil, invalid("filter %q has no value", id)
		}
		changes = append(changes, change)
	}
	return changes, nil
}
