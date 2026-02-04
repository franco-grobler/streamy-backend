package services

import (
	"crypto/ecdsa"
	"time"

	"github.com/Franco-from-Owlish/streamy-backend/internal/auth"
	keyreplacer "github.com/Franco-from-Owlish/streamy-backend/internal/key-replacer"
	"github.com/Franco-from-Owlish/streamy-backend/pkg/fs"
	"github.com/Franco-from-Owlish/streamy-backend/pkg/jwt"
)

var (
	_ jwt.AuthJwtService   = (*JwtService)(nil)
	_ jwt.ClientJwtService = (*JwtService)(nil)
)

type JwtService struct {
	privateKeys *[]ecdsa.PrivateKey
}

func NewJwtService() (*JwtService, error) {
	fileSystem := fs.NewLocal()
	config := auth.GetConfig()
	privateKeys, err := keyreplacer.GetPrivateKeys(fileSystem, config.Jwt.Secrets.Directory)
	if err != nil {
		return nil, err
	}
	return &JwtService{
		privateKeys: privateKeys,
	}, nil
}

// KeySet implements jwt.ClientJwtService.
func (j *JwtService) KeySet() (*jwt.VerificationKeySet, error) {
	return jwt.NewVerificationKeySet(j.privateKeys)
}

// CreateToken implements jwt.AuthJwtService.
func (j *JwtService) CreateToken(
	userID string,
	audience []string,
	tokenType jwt.TokenType,
) (string, error) {
	config := auth.GetConfig()
	return jwt.CreateToken(
		jwt.NewClaims(
			userID,
			config.Jwt.Issuer,
			audience,
			tokenType,
			time.Duration(config.Jwt.Lifetime.Access),
		),
		&(*j.privateKeys)[0],
	)
}

// VerifyToken implements jwt.AuthJwtService.
func (j *JwtService) VerifyToken(token string) (jwt.Claims, error) {
	jwt.VerifyToken(token, j.KeySet)
}
