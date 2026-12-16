package update

import "strings"

// Version is a semantic version. Build metadata is accepted and ignored, so
// the pseudo-versions that Go stamps on local builds can be compared too.
type Version struct {
	Major, Minor, Patch int
	// Pre holds the dot-separated pre-release identifiers. Empty for a
	// stable release.
	Pre string
}

// Parse accepts an optional leading v. It reports false for anything a
// release tag or a stamped build could not have produced.
func Parse(s string) (Version, bool) {
	var v Version
	if len(s) > 128 {
		return v, false
	}
	s = strings.TrimPrefix(s, "v")
	if core, build, ok := strings.Cut(s, "+"); ok {
		if !identifiers(build, false) {
			return v, false
		}
		s = core
	}
	core, pre, hasPre := strings.Cut(s, "-")
	if hasPre && !identifiers(pre, true) {
		return v, false
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return v, false
	}
	var n [3]int
	for i, part := range parts {
		if !numeric(part) || len(part) > 9 || len(part) > 1 && part[0] == '0' {
			return v, false
		}
		for _, c := range []byte(part) {
			n[i] = n[i]*10 + int(c-'0')
		}
	}
	return Version{n[0], n[1], n[2], pre}, true
}

func (v Version) Stable() bool { return v.Pre == "" }

// Compare orders two versions by semantic version precedence. It returns a
// negative number if a is older than b, zero if they rank equally and a
// positive number if a is newer.
func Compare(a, b Version) int {
	for _, d := range [...]int{a.Major - b.Major, a.Minor - b.Minor, a.Patch - b.Patch} {
		if d != 0 {
			return d
		}
	}
	switch {
	case a.Pre == b.Pre:
		return 0
	case a.Pre == "":
		return 1
	case b.Pre == "":
		return -1
	}
	x, y := strings.Split(a.Pre, "."), strings.Split(b.Pre, ".")
	for i := 0; i < len(x) && i < len(y); i++ {
		if d := compareIdentifier(x[i], y[i]); d != 0 {
			return d
		}
	}
	return len(x) - len(y)
}

// Numeric identifiers rank below alphanumeric ones and compare as numbers.
func compareIdentifier(a, b string) int {
	an, bn := numeric(a), numeric(b)
	switch {
	case an && !bn:
		return -1
	case !an && bn:
		return 1
	case an && len(a) != len(b):
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}

func numeric(s string) bool {
	for _, c := range []byte(s) {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

func identifiers(s string, strict bool) bool {
	for id := range strings.SplitSeq(s, ".") {
		if id == "" || strict && len(id) > 1 && id[0] == '0' && numeric(id) {
			return false
		}
		for _, c := range []byte(id) {
			if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' {
				return false
			}
		}
	}
	return true
}
