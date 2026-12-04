package api

import "testing"

func TestOffers(t *testing.T) {
	all := &API{}
	for _, lang := range []string{"en", "ja", "pt-BR", "all"} {
		if !all.offers(lang) {
			t.Errorf("with no languages configured, %q should be offered", lang)
		}
	}

	some := &API{languages: []string{"en", "PT", "zh-Hant"}}
	cases := map[string]bool{
		"en":              true,
		"en-GB":           true,
		"pt":              true,
		"pt-BR":           true,
		"zh-Hant":         true,
		"zh-Hans":         false,
		"zh":              false,
		"ja":              false,
		"all":             true,
		"localsourcelang": true,
	}
	for lang, want := range cases {
		if got := some.offers(lang); got != want {
			t.Errorf("offers(%q) = %v, want %v", lang, got, want)
		}
	}
}
