package services

import (
	"regexp"
	"strings"
)

// handlePattern is the API's own, repeated because the port takes handles
// from other modules that no request validation has seen.
var (
	handlePattern = regexp.MustCompile(`^@[A-Za-z0-9._-]{3,30}$`)
	alphanumeric  = regexp.MustCompile(`[A-Za-z0-9]`)
)

// NormalizeHandle is the form handles are matched in: lower-cased, with the
// leading @ added when it is missing.
func NormalizeHandle(handle string) string {
	handle = strings.ToLower(strings.TrimSpace(handle))
	if !strings.HasPrefix(handle, "@") {
		handle = "@" + handle
	}

	return handle
}

// ValidHandle reports whether handle may be claimed at all. The pattern
// admits handles made only of punctuation, such as @..., which read as no
// name at all, so a letter or digit is also required.
func ValidHandle(handle string) bool {
	return handlePattern.MatchString(handle) && alphanumeric.MatchString(handle)
}
