package enrichment

import (
	"regexp"
	"strings"
)

// pep440Pattern follows the public and local version grammar in PEP 440.
var pep440Pattern = regexp.MustCompile(`(?i)^\s*v?([0-9]+!)?([0-9]+(?:\.[0-9]+)*)(?:[-_.]?(a|b|c|rc|alpha|beta|pre|preview)[-_.]?([0-9]*))?(?:(-[0-9]+)|(?:[-_.]?(post|rev|r)[-_.]?([0-9]*)))?(?:[-_.]?(dev)[-_.]?([0-9]*))?(?:\+([a-z0-9]+(?:[-_.][a-z0-9]+)*))?\s*$`)

type pepVersion struct {
	epoch          string
	release        []string
	preRank        int
	pre, post, dev string
	local          []string
}

func parsePEP440(s string) (pepVersion, bool) {
	m := pep440Pattern.FindStringSubmatch(strings.ToLower(s))
	if m == nil {
		return pepVersion{}, false
	}
	v := pepVersion{epoch: strings.TrimSuffix(m[1], "!"), release: strings.Split(m[2], "."), preRank: 3}
	if m[3] != "" {
		switch m[3] {
		case "a", "alpha":
			v.preRank = 0
		case "b", "beta":
			v.preRank = 1
		default:
			v.preRank = 2
		}
		v.pre = m[4]
	} else if m[8] != "" && m[5] == "" && m[6] == "" {
		v.preRank = -1
	}
	if m[5] != "" {
		v.post = strings.TrimPrefix(m[5], "-")
	} else if m[6] != "" {
		v.post = m[7]
		if v.post == "" {
			v.post = "0"
		}
	}
	if m[8] != "" {
		v.dev = m[9]
		if v.dev == "" {
			v.dev = "0"
		}
	}
	if m[10] != "" {
		v.local = strings.FieldsFunc(m[10], func(r rune) bool { return r == '.' || r == '-' || r == '_' })
	}
	return v, true
}

func compareNumber(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return strings.Compare(a, b)
}

func numeric(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Compare compares PEP 440 versions. Invalid legacy versions sort before valid
// versions and use case-insensitive lexical ordering among themselves.
func Compare(a, b string) int {
	x, okx := parsePEP440(a)
	y, oky := parsePEP440(b)
	if !okx || !oky {
		if okx {
			return 1
		}
		if oky {
			return -1
		}
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	}
	if c := compareNumber(x.epoch, y.epoch); c != 0 {
		return c
	}
	n := len(x.release)
	if len(y.release) > n {
		n = len(y.release)
	}
	for i := 0; i < n; i++ {
		var a, b string
		if i < len(x.release) {
			a = x.release[i]
		}
		if i < len(y.release) {
			b = y.release[i]
		}
		if c := compareNumber(a, b); c != 0 {
			return c
		}
	}
	if x.preRank < y.preRank {
		return -1
	}
	if x.preRank > y.preRank {
		return 1
	}
	if c := compareNumber(x.pre, y.pre); c != 0 {
		return c
	}
	if x.post == "" && y.post != "" {
		return -1
	}
	if x.post != "" && y.post == "" {
		return 1
	}
	if c := compareNumber(x.post, y.post); c != 0 {
		return c
	}
	if x.dev == "" && y.dev != "" {
		return 1
	}
	if x.dev != "" && y.dev == "" {
		return -1
	}
	if c := compareNumber(x.dev, y.dev); c != 0 {
		return c
	}
	if len(x.local) == 0 && len(y.local) > 0 {
		return -1
	}
	if len(x.local) > 0 && len(y.local) == 0 {
		return 1
	}
	for i := 0; i < len(x.local) && i < len(y.local); i++ {
		a, b := x.local[i], y.local[i]
		an, bn := numeric(a), numeric(b)
		if an && !bn {
			return 1
		}
		if !an && bn {
			return -1
		}
		var c int
		if an {
			c = compareNumber(a, b)
		} else {
			c = strings.Compare(a, b)
		}
		if c != 0 {
			return c
		}
	}
	if len(x.local) < len(y.local) {
		return -1
	}
	if len(x.local) > len(y.local) {
		return 1
	}
	return 0
}
