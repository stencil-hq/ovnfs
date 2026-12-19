package base

import "testing"

func TestLocatorCountsDistinctBindings(t *testing.T) {
	var c Caches
	for range 2 {
		c.locator.memo.put(1, "src/a")
		c.locator.memo.put(1, "src/b")
		c.name("src/c")
	}
	if n := c.LocatorEntries(); n != 3 {
		t.Fatalf("got %d path bindings for three names; aliases must count once", n)
	}
}
