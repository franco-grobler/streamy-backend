package jwt

var _ error = (*ParseError)(nil)

type ParseError struct{}

// Error implements error.
func (p *ParseError) Error() string {
	return "failed to parse JWT token"
}
