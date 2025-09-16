package services

import (
	"database/sql"

	"github.com/google/uuid"

	"github.com/Franco-from-Owlish/streamy-backend/internal/auth/models"
)

var _ models.UserService = (*UserService)(nil)

type UserService struct {
	DB *sql.DB
}

// CreateUser implements models.UserService.
func (u *UserService) CreateUser(username string, password string) (*models.User, error) {
	u.DB.Query("INSERT")
	panic("unimplemented")
}

// GetUserByUUID implements models.UserService.
func (u *UserService) GetUserByUUID(uuid uuid.UUID) (*models.User, error) {
	panic("unimplemented")
}

// GetUserByUsername implements models.UserService.
func (u *UserService) GetUserByUsername(username string) (*models.User, error) {
	panic("unimplemented")
}

// UpdatePassword implements models.UserService.
func (u *UserService) UpdatePassword(raw string) error {
	panic("unimplemented")
}

// UpdateUser implements models.UserService.
func (u *UserService) UpdateUser(user *models.User) error {
	panic("unimplemented")
}
