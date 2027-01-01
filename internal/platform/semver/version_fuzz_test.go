package semver

import "testing"

func FuzzParseRoundTrip(f *testing.F) {
	f.Add("2.4.0")
	f.Add("v2.4.1-rc1")
	f.Add("2.7.0-rc.2+build.1")
	f.Add("")
	f.Fuzz(func(t *testing.T, input string) {
		v, err := Parse(input)
		if err != nil {
			return
		}
		canonical := v.String()
		again, err := Parse(canonical)
		if err != nil {
			t.Fatalf("Parse(%q) failed after normalizing %q: %v", canonical, input, err)
		}
		if again.String() != canonical {
			t.Fatalf("normalizing %q twice changed %q to %q", input, canonical, again.String())
		}
	})
}
