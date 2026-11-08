package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	"github.com/franco-grobler/streamy-backend/internal/auth/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

// TokenIssuer is the part of the JWT service the API depends on.
type TokenIssuer interface {
	CreateTokenPair(
		userID string,
		audience []string,
		method []jwt.AuthenticationMethod,
	) (access string, refresh string, err error)
	VerifyToken(token string) (*jwt.Claims, error)
	JSONWebKeySet() ([]jwt.JSONWebKey, error)
}

var _ Handler = (*Service)(nil)

// Service implements the generated Handler: the business logic behind each
// operation in cmd/auth/api.yaml. Requests reach it decoded and validated.
type Service struct {
	userService models.UserService
	jwtService  TokenIssuer
	// audience is stamped onto every token this service mints.
	audience []string
}

// NewService creates a new Service instance.
func NewService(
	userService models.UserService,
	jwtService TokenIssuer,
	audience []string,
) *Service {
	return &Service{
		userService: userService,
		jwtService:  jwtService,
		audience:    audience,
	}
}

// CreateToken implements Handler.
func (s *Service) CreateToken(
	ctx context.Context,
	req CreateTokenRequest,
) (*CreateTokenResponse, error) {
	user, err := s.userService.GetUserByUsername(req.Body.Username)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Still compare a password so that an unknown username costs the
			// same time as a wrong password, and cannot be spotted by timing.
			s.userService.ComparePassword(nil, req.Body.Password)
			return nil, invalidCredentials()
		}
		return nil, fmt.Errorf("failed to look up user: %w", err)
	}

	if !s.userService.ComparePassword(user, req.Body.Password) {
		return nil, invalidCredentials()
	}

	access, refresh, err := s.jwtService.CreateTokenPair(
		user.UUID.String(),
		s.audience,
		[]jwt.AuthenticationMethod{jwt.Password},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to issue token pair: %w", err)
	}

	if err := s.userService.RecordLogin(user.UUID); err != nil {
		// The user is authenticated either way; a lost last_login timestamp is
		// not worth failing the request over.
		auth.Logger.WarnContext(ctx, "failed to record login", "error", err)
	}

	return &CreateTokenResponse{Access: access, Refresh: refresh}, nil
}

// RefreshToken implements Handler.
func (s *Service) RefreshToken(
	_ context.Context,
	req RefreshTokenRequest,
) (*CreateTokenResponse, error) {
	claims, err := s.jwtService.VerifyToken(req.Body.Refresh)
	if err != nil {
		return nil, invalidRefreshToken()
	}

	// An access token must not buy a new token pair, or a leaked access token
	// would grant indefinite access.
	if claims.Type != jwt.Refresh {
		return nil, invalidRefreshToken()
	}

	userUUID, err := uuid.Parse(claims.Subject)
	if err != nil {
		return nil, invalidRefreshToken()
	}

	// The user may have been removed since the token was issued.
	user, err := s.userService.GetUserByUUID(userUUID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, invalidRefreshToken()
		}
		return nil, fmt.Errorf("failed to look up user: %w", err)
	}

	access, refresh, err := s.jwtService.CreateTokenPair(
		user.UUID.String(),
		s.audience,
		claims.Method,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to issue token pair: %w", err)
	}

	return &CreateTokenResponse{Access: access, Refresh: refresh}, nil
}

// DeleteAccount implements Handler.
//
// A valid access token is not enough to delete an account, since anyone who
// picks up a signed-in session holds one: the password must prove the caller
// holds the account. Only auth can check it, so deletion starts here rather
// than in users, and the published contract still never compares a password.
//
// The credential is disabled at once and streamy.auth.account.deleted is
// published in the same transaction; users erases the profile on it and then
// removes the credential, so nothing here can fail part-way.
func (s *Service) DeleteAccount(
	ctx context.Context,
	req DeleteAccountRequest,
) (*DeleteAccountResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	user, err := s.userService.GetUserByUUID(caller.UserID)
	if errors.Is(err, sql.ErrNoRows) {
		// The credential is disabled or gone, which only a deletion does: a
		// client repeating one whose answer it lost gets the same answer.
		return deletionAccepted(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to look up user: %w", err)
	}

	if !s.userService.ComparePassword(user, req.Body.Password) {
		return nil, wrongPassword()
	}

	if err := s.userService.DeleteAccount(ctx, user.UUID); err != nil {
		return nil, fmt.Errorf("failed to delete account: %w", err)
	}

	return deletionAccepted(), nil
}

func deletionAccepted() *DeleteAccountResponse {
	return &DeleteAccountResponse{
		Message: "The account is being deleted. Its data is erased from every module shortly.",
	}
}

// GetJwks implements Handler.
func (s *Service) GetJwks(
	ctx context.Context,
	_ GetJwksRequest,
) (*GetJwksResponse, error) {
	keys, err := s.jwtService.JSONWebKeySet()
	if err != nil {
		// The problem returned carries its own detail rather than the cause,
		// so the cause is logged here or not at all.
		auth.Logger.ErrorContext(ctx, "failed to build JWK set", "error", err)
		return nil, keySetUnavailable()
	}

	response := &GetJwksResponse{Keys: make([]GetJwksResponseKeysItem, 0, len(keys))}
	for _, key := range keys {
		response.Keys = append(response.Keys, GetJwksResponseKeysItem{
			Kty: key.KeyType,
			Crv: key.Curve,
			X:   key.X,
			Y:   key.Y,
			Kid: key.KeyID,
			Use: key.Use,
			Alg: key.Algorithm,
		})
	}

	return response, nil
}
