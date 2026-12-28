package pagination

import "testing"

func TestFullPages(t *testing.T) {
	if pages, err := PageCount(40, 20); err != nil || pages != 2 {
		t.Errorf("got %d, %v", pages, err)
	}
}
