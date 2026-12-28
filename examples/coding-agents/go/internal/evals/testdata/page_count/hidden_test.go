package pagination

import "testing"

func TestAPartialLastPageCounts(t *testing.T) {
	if pages, err := PageCount(41, 20); err != nil || pages != 3 {
		t.Errorf("got %d, %v", pages, err)
	}
}

func TestNoItemsNeedNoPages(t *testing.T) {
	if pages, err := PageCount(0, 20); err != nil || pages != 0 {
		t.Errorf("got %d, %v", pages, err)
	}
}

func TestPageSizeBelowOneIsRejected(t *testing.T) {
	if pages, err := PageCount(10, 0); err == nil {
		t.Errorf("got %d without an error", pages)
	}
}
