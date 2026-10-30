package jwt

// AuthJwtService defines the interface for authentication JWT services.
type AuthJwtService interface {
	CreateToken(userID string, audience []string, tokenType TokenType) (string, error)
	CreateTokenPair(
		userID string,
		audience []string,
		method []AuthenticationMethod,
	) (access string, refresh string, err error)
	VerifyToken(token string) (*Claims, error)
}

// ClientJwtService defines the interface for client JWT services.
type ClientJwtService interface {
	KeySet() (*VerificationKeySet, error)
	VerifyToken(token string) (*Claims, error)
}
