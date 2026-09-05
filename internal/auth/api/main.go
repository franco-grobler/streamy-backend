package api

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	"github.com/franco-grobler/streamy-backend/internal/auth/models"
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

var _ StrictServerInterface = (*Server)(nil)

// Server represents the API server.
type Server struct {
	userService models.UserService
	jwtService  TokenIssuer
	// audience is stamped onto every token this service mints.
	audience []string
}

// NewServer creates a new Server instance.
func NewServer(
	userService models.UserService,
	jwtService TokenIssuer,
	audience []string,
) *Server {
	return &Server{
		userService: userService,
		jwtService:  jwtService,
		audience:    audience,
	}
}

// CreateToken implements StrictServerInterface.
func (s *Server) CreateToken(
	ctx context.Context,
	request CreateTokenRequestObject,
) (CreateTokenResponseObject, error) {
	if request.Body == nil {
		return CreateToken400JSONResponse{Message: "a request body is required"}, nil
	}

	user, err := s.userService.GetUserByUsername(request.Body.Username)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Still compare a password so that an unknown username costs the
			// same time as a wrong password, and cannot be spotted by timing.
			s.userService.ComparePassword(nil, request.Body.Password)
			return unauthorised(ErrInvalidCredentials), nil
		}
		auth.Logger.ErrorContext(ctx, "failed to look up user", "error", err)
		return nil, err
	}

	if !s.userService.ComparePassword(user, request.Body.Password) {
		return unauthorised(ErrInvalidCredentials), nil
	}

	access, refresh, err := s.jwtService.CreateTokenPair(
		user.UUID.String(),
		s.audience,
		[]jwt.AuthenticationMethod{jwt.Password},
	)
	if err != nil {
		auth.Logger.ErrorContext(ctx, "failed to issue token pair", "error", err)
		return nil, err
	}

	if err := s.userService.RecordLogin(user.UUID); err != nil {
		// The user is authenticated either way; a lost last_login timestamp is
		// not worth failing the request over.
		auth.Logger.WarnContext(ctx, "failed to record login", "error", err)
	}

	return CreateToken200JSONResponse{Access: access, Refresh: refresh}, nil
}

// RefreshToken implements StrictServerInterface.
func (s *Server) RefreshToken(
	ctx context.Context,
	request RefreshTokenRequestObject,
) (RefreshTokenResponseObject, error) {
	if request.Body == nil {
		return RefreshToken400JSONResponse{Message: "a request body is required"}, nil
	}

	claims, err := s.jwtService.VerifyToken(request.Body.Refresh)
	if err != nil {
		return RefreshToken401JSONResponse{Message: ErrInvalidRefreshToken.Error()}, nil
	}

	// An access token must not buy a new token pair, or a leaked access token
	// would grant indefinite access.
	if claims.Type != jwt.Refresh {
		return RefreshToken401JSONResponse{Message: ErrInvalidRefreshToken.Error()}, nil
	}

	userUUID, err := uuid.Parse(claims.Subject)
	if err != nil {
		return RefreshToken401JSONResponse{Message: ErrInvalidRefreshToken.Error()}, nil
	}

	// The user may have been removed since the token was issued.
	user, err := s.userService.GetUserByUUID(userUUID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RefreshToken401JSONResponse{Message: ErrInvalidRefreshToken.Error()}, nil
		}
		auth.Logger.ErrorContext(ctx, "failed to look up user", "error", err)
		return nil, err
	}

	access, refresh, err := s.jwtService.CreateTokenPair(
		user.UUID.String(),
		s.audience,
		claims.Method,
	)
	if err != nil {
		auth.Logger.ErrorContext(ctx, "failed to issue token pair", "error", err)
		return nil, err
	}

	return RefreshToken200JSONResponse{Access: access, Refresh: refresh}, nil
}

// GetJwks implements StrictServerInterface.
func (s *Server) GetJwks(
	ctx context.Context,
	_ GetJwksRequestObject,
) (GetJwksResponseObject, error) {
	keys, err := s.jwtService.JSONWebKeySet()
	if err != nil {
		auth.Logger.ErrorContext(ctx, "failed to build JWK set", "error", err)
		return GetJwks500JSONResponse{Message: "the key set is unavailable"}, nil
	}

	response := GetJwks200JSONResponse{Keys: make([]JsonWebKey, 0, len(keys))}
	for _, key := range keys {
		response.Keys = append(response.Keys, JsonWebKey{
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

// unauthorised renders an error as a 401 for the token endpoint.
func unauthorised(err error) CreateToken401JSONResponse {
	return CreateToken401JSONResponse{Message: err.Error()}
}
