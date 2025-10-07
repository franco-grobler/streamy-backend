package api

import (
	"context"

	services "github.com/Franco-from-Owlish/streamy-backend/internal/auth/services"
)

var _ StrictServerInterface = (*Server)(nil)

// Server represents the API server.
type Server struct {
	userService services.UserService
}

// NewServer creates a new Server instance.
func NewServer() Server {
	return Server{}
}

// PostAuthToken implements StrictServerInterface.
func (s *Server) PostAuthToken(
	_ context.Context,
	request PostAuthTokenRequestObject,
) (PostAuthTokenResponseObject, error) {
	user, err := s.userService.GetUserByUsername(request.Body.Username)
	if err != nil {
		return nil, err
	}
	if !s.userService.ComparePassword(user, request.Body.Password) {
		return nil, ErrInvalidCredentials
	}

	return PostAuthToken200JSONResponse(TokenPair{
		Access:  "",
		Refresh: "",
	}), nil
}
