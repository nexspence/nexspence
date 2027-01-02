package pub

import (
	"cmp"
	"strconv"
	"strings"
)

// compareVersions orders versions as pub does: semver precedence, except that
// build metadata counts too (1.0.0 < 1.0.0+1 < 1.0.0+2).
func compareVersions(a, b string) int {
	aCore, aPre, aBuild := splitVersion(a)
	bCore, bPre, bBuild := splitVersion(b)
	if c := compareParts(aCore, bCore); c != 0 {
		return c
	}
	// A release is newer than its pre-releases.
	if (aPre == "") != (bPre == "") {
		if aPre == "" {
			return 1
		}
		return -1
	}
	if c := compareParts(aPre, bPre); c != 0 {
		return c
	}
	return compareParts(aBuild, bBuild)
}

func splitVersion(v string) (core, pre, build string) {
	v, build, _ = strings.Cut(v, "+")
	core, pre, _ = strings.Cut(v, "-")
	return core, pre, build
}

// compareParts compares dot-separated identifiers: numbers numerically and
// below words, and a shorter list below a longer one it is a prefix of.
func compareParts(a, b string) int {
	as, bs := parts(a), parts(b)
	for i := range min(len(as), len(bs)) {
		an, aerr := strconv.Atoi(as[i])
		bn, berr := strconv.Atoi(bs[i])
		var c int
		switch {
		case aerr == nil && berr == nil:
			c = cmp.Compare(an, bn)
		case aerr == nil:
			c = -1
		case berr == nil:
			c = 1
		default:
			c = strings.Compare(as[i], bs[i])
		}
		if c != 0 {
			return c
		}
	}
	return cmp.Compare(len(as), len(bs))
}

func parts(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ".")
}
