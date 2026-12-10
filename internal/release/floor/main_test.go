package main

import "testing"

func TestBelow(t *testing.T) {
	for _, c := range []struct {
		floor, want string
		below       bool
	}{
		{"0.12.0", "0.12.4", true},  // raised to the rule's floor
		{"0.12.0", "0.13.1", true},  // across a minor
		{"0.13.1", "0.13.1", false}, // already there
		{"0.14.0", "0.13.1", false}, // set higher by hand: stays, and passes the check
		{"1.0.0", "0.13.1", false},
		{"0.9.10", "0.10.0", true}, // numeric, not lexical
	} {
		if got := below(c.floor, c.want); got != c.below {
			t.Errorf("below(%s, %s) = %v, want %v", c.floor, c.want, got, c.below)
		}
	}
}

func TestFloorFor(t *testing.T) {
	tags := []string{"v0.9.0", "v0.12.0", "v0.12.3", "v0.13.0", "v0.13.1", "v1.0.0", "v1.0.1", "v0.12.10", "v0.14.0-rc.1", "nightly"}
	for _, c := range []struct {
		cut, want string
		ok        bool
	}{
		{"v0.13.2", "0.12.10", true}, // same-minor releases are skipped, the previous minor's newest patch taken
		{"v0.13.0", "0.12.10", true},
		{"v0.14.0", "0.13.1", true},
		{"v1.0.2", "0.13.1", true}, // across the major boundary
		{"v1.1.0", "1.0.1", true},
		{"v2.5.0", "1.0.1", true},
		{"v0.9.5", "", false}, // nothing of an earlier minor: the floor stays
	} {
		got, ok := floorFor(tags, c.cut)
		if got != c.want || ok != c.ok {
			t.Errorf("floorFor(%s) = %q, %v; want %q, %v", c.cut, got, ok, c.want, c.ok)
		}
	}
}
