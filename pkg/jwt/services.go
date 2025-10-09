package jwt

// AuthJwtService defines the interface for authentication JWT services.
type AuthJwtService interface {
	CreateToken(userID string) (string, error)
	VerifyToken(token string) (Claims, error)
}

// ClientJwtService defines the interface for client JWT services.
type ClientJwtService interface {
	KeySet() *VerificationKeySet
	VerifyToken(token string) (Claims, error)
}
