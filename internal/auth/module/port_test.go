package module

import (
	"errors"
	"testing"
	"uuid"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/internal/auth/models"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
)

// fakeUsers records what the port asks of the service.
type fakeUsers struct {
	models.UserService

	created   *models.User
	createErr error
	deleted   []uuid.UUID
	deleteErr error
}

func (f *fakeUsers) CreateUser(username, _ string) (*models.User, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.created = &models.User{UUID: uuid.NewV7(), Username: username}
	return f.created, nil
}

func (f *fakeUsers) DeleteUser(id uuid.UUID) error {
	f.deleted = append(f.deleted, id)
	return f.deleteErr
}

func TestCreateCredential(t *testing.T) {
	users := &fakeUsers{}

	res, err := port{users: users}.CreateCredential(t.Context(),
		&authcontract.CreateCredentialRequest{Username: "ada", Password: "a long enough password"})
	require.NoError(t, err)
	assert.Equal(
		t,
		users.created.UUID.String(),
		res.GetUserId(),
		"the public UUID, which users keys profiles on",
	)
}

func TestCreateCredentialFailures(t *testing.T) {
	cases := map[string]struct {
		req  *authcontract.CreateCredentialRequest
		err  error
		code codes.Code
	}{
		"missing username": {
			req:  &authcontract.CreateCredentialRequest{Password: "p"},
			code: codes.InvalidArgument,
		},
		"missing password": {
			req:  &authcontract.CreateCredentialRequest{Username: "u"},
			code: codes.InvalidArgument,
		},
		"taken username": {
			req:  &authcontract.CreateCredentialRequest{Username: "u", Password: "p"},
			err:  &pq.Error{Code: "23505"},
			code: codes.AlreadyExists,
		},
		"database down": {
			req:  &authcontract.CreateCredentialRequest{Username: "u", Password: "p"},
			err:  errors.New("connection refused"),
			code: codes.Internal,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := port{
				users: &fakeUsers{createErr: tc.err},
			}.CreateCredential(
				t.Context(),
				tc.req,
			)
			assert.Equal(t, tc.code, status.Code(err))
		})
	}
}

func TestDeleteCredential(t *testing.T) {
	users := &fakeUsers{}
	id := uuid.NewV7()

	_, err := port{
		users: users,
	}.DeleteCredential(
		t.Context(),
		&authcontract.DeleteCredentialRequest{UserId: id.String()},
	)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{id}, users.deleted)

	_, err = port{
		users: users,
	}.DeleteCredential(
		t.Context(),
		&authcontract.DeleteCredentialRequest{UserId: "nope"},
	)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = port{users: &fakeUsers{deleteErr: errors.New("down")}}.DeleteCredential(t.Context(),
		&authcontract.DeleteCredentialRequest{UserId: id.String()})
	assert.Equal(t, codes.Internal, status.Code(err))
}
