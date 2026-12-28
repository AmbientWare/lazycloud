package duration

import (
	"testing"
	"time"
)

func TestHoursAndMinutes(t *testing.T) {
	if parsed, err := Parse("1h30m"); err != nil || parsed != 90*time.Minute {
		t.Errorf("got %v, %v", parsed, err)
	}
}
