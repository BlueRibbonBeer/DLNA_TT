package player

import "testing"

func TestParseMPVMinor(t *testing.T) {
	cases := map[string]int{
		"mpv 0.35.1":             35,
		"mpv 0.38.0-123-gabcdef": 38,
		"mpv 0.42.0":             42,
		"v0.37.0":                37,
		"mpv 1.2.0":              1001,
		"":                       0,
		"garbage":                0,
	}
	for in, want := range cases {
		if got := ParseMPVMinor(in); got != want {
			t.Errorf("ParseMPVMinor(%q) = %d, want %d", in, got, want)
		}
	}
}
