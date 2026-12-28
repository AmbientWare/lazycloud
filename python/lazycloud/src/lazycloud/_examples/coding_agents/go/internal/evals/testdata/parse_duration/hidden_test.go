package duration

import (
	"testing"
	"time"
)

func TestUnitsCanBeSkipped(t *testing.T) {
	for text, want := range map[string]time.Duration{"2h5s": 2*time.Hour + 5*time.Second, "45s": 45 * time.Second} {
		if parsed, err := Parse(text); err != nil || parsed != want {
			t.Errorf("%s: got %v, %v", text, parsed, err)
		}
	}
}

func TestMalformedDurationsAreRejected(t *testing.T) {
	for _, text := range []string{"", "0", "5", "5x", "1.5h", "1m1h", "1h1h", "-5s", "h"} {
		if parsed, err := Parse(text); err == nil {
			t.Errorf("%q: got %v without an error", text, parsed)
		}
	}
}
