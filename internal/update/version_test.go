package update

import "testing"

func TestParse(t *testing.T) {
	for _, s := range []string{
		"0.2.1", "v0.2.1", "10.20.30", "0.3.0-rc.1", "v1.0.0-alpha", "1.0.0-0.3.7", "1.0.0-x.7.z.92",
		"0.2.2-0.20261215141416-4ca66bf365a9", "0.2.2-0.20261215141416-4ca66bf365a9+dirty", "0.0.0-dev.4ca66bf", "1.2.3+build.5",
	} {
		if _, ok := Parse(s); !ok {
			t.Errorf("rejected %q", s)
		}
	}
	for _, s := range []string{
		"", "v", "dev", "test-version", "1", "1.2", "1.2.3.4", "01.2.3", "1.02.3", "1.2.03", "1.2.x", "-1.2.3", "1.2.-3",
		"1.2.3-", "1.2.3-rc..1", "1.2.3-01", "1.2.3+", "1.2.3-rc_1", "1.2.3 ", " 1.2.3", "1.2.3/..", "vv1.2.3",
		"1.2.3\n", "1.2.3-é", "1234567890.0.0", "1.2.3-" + string(make([]byte, 200)),
	} {
		if v, ok := Parse(s); ok {
			t.Errorf("accepted %q as %+v", s, v)
		}
	}
	if v, _ := Parse("v1.20.300-rc.1+build"); v != (Version{1, 20, 300, "rc.1"}) || v.Stable() {
		t.Fatalf("%+v", v)
	}
	if v, _ := Parse("0.2.1"); !v.Stable() {
		t.Fatal("0.2.1 is stable")
	}
	for _, s := range []string{"1.2.3+build", "banana", "1.2"} {
		if Valid(s) {
			t.Errorf("%q cannot name a release", s)
		}
	}
	if !Valid("v0.3.0-rc.1") || !Valid("0.2.1") {
		t.Fatal("release names rejected")
	}
}

func TestCompare(t *testing.T) {
	// Each version is older than the next one.
	ordered := []string{
		"0.0.0-dev.4ca66bf", "0.1.0", "0.2.0", "0.2.1", "0.2.2-0.20261215141416-4ca66bf365a9", "0.2.2", "0.2.10", "0.10.0",
		"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0",
		"1.0.1", "2.0.0",
	}
	for i, a := range ordered {
		for j, b := range ordered {
			x, _ := Parse(a)
			y, _ := Parse(b)
			if got := Compare(x, y); got < 0 != (i < j) || got > 0 != (i > j) {
				t.Errorf("Compare(%s, %s) = %d", a, b, got)
			}
		}
	}
	a, _ := Parse("v1.2.3+one")
	b, _ := Parse("1.2.3+two")
	if Compare(a, b) != 0 {
		t.Fatal("build metadata changed the order")
	}
}
