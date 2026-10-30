package dbschema

import (
	"testing"
)

func TestCanonicalRadio(t *testing.T) {
	for in, want := range map[string]string{
		"869.4320068,62.5,7,5": "869.432,62.5,7,5",
		" 869.618,62.50,8,8 ":  "869.618,62.5,8,8",
		"910.5250244,250,11,5": "910.525,250,11,5",
		"869.618, 62.5, 8, 8":  "869.618,62.5,8,8",
		"433.175000,125.0,9,6": "433.175,125,9,6",
		"SX1262":               "SX1262",
		"869.432,62.5,seven,5": "869.432,62.5,seven,5",
		"869.432,,7,5":         "869.432,,7,5",
		"NaN,62.5,7,5":         "NaN,62.5,7,5",
		"Inf,62.5,7,5":         "Inf,62.5,7,5",
		"":                     "",
	} {
		if got := CanonicalRadio(in); got != want {
			t.Errorf("CanonicalRadio(%q) = %q, want %q", in, got, want)
		}
	}
}
