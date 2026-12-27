package slug

import "testing"

func TestTitlesBecomeSlugs(t *testing.T) {
	for title, want := range map[string]string{
		"Crème Brûlée":               "creme-brulee",
		"  --Rock & Roll!!  2024-- ": "rock-roll-2024",
		"!!!":                        "",
	} {
		if slug := Slugify(title); slug != want {
			t.Errorf("%q: got %q, want %q", title, slug, want)
		}
	}
}
