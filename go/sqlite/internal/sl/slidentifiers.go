package sl

import (
	"fmt"
	"regexp"
	"strings"
)

func Quote(identifier string) (string, error) {
	if identifier == "" || strings.ContainsRune(identifier, 0) {
		return "", fmt.Errorf("illegal SQLite identifier: %q", identifier)
	}
	return QuoteIdentifier(identifier), nil
}

// ScratchName returns <target>__rcl_<12 hex>; SQLite has no small identifier
// length limit relevant to this fixed suffix.
func ScratchName(targetNamespace string, seed uint64) string {
	suffix := fmt.Sprintf("__rcl_%012x", seed&0xffffffffffff)
	prefix := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			return r
		}
		return '_'
	}, strings.ToLower(targetNamespace))
	if len(prefix)+len(suffix) > 200 {
		return prefix[:200-len(suffix)] + suffix
	}
	return prefix + suffix
}

var scratchNameRE = regexp.MustCompile(`^[a-z0-9_]*__rcl_[0-9a-f]{12}$`)

// IsScratchName tells the name of a scratch namespace from one a user chose.
func IsScratchName(namespace string) bool { return scratchNameRE.MatchString(namespace) }
