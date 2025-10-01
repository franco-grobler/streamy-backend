package hashers

import "strings"

// Hasher represents a gereneric interface for hashing algorithms.
type Hasher interface {
	// CreateHash creates a hash from a raw string.
	// The returned string should be in the [PHC format](https://github.com/P-H-C/phc-string-format/blob/master/phc-sf-spec.md):
	// $algorithm$parameters$salt$hash
	// e.g. $argon2id$v=19$m=65536,t=3,p=2$c29tZXNhbHQ$RdescudvJCsgt3ub+b+dWRWJTmaaJObG
	CreateHash(raw string) (string, error)
	CompareHashAndPassword(hash string, raw string) bool
}

// GetAlgorithm extracts the algorithm name from a PHC formatted hash string.
func GetAlgorithm(hash string) string {
	return strings.Split(hash[1:], "$")[0]
}
