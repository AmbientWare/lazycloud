package slug

import "testing"

func TestWordsBecomeLowercaseAndHyphenated(t *testing.T) {
	if slug := Slugify("Hello World"); slug != "hello-world" {
		t.Errorf("got %q", slug)
	}
}
