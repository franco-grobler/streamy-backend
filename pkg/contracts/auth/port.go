// Package auth is the published contract of the auth module: the two
// operations users calls to mint and remove a credential, and the event auth
// publishes when an account holder deletes their account.
//
// It is narrower than the module's internal models.UserService on purpose.
// UpdatePassword and ComparePassword stay inside the module, because a caller
// that could compare a password could mount an offline attack against one.
// That is why account deletion starts in auth, the one module that can check
// the password it asks for, and reaches users as an event rather than a call:
// users already calls auth, and the port graph stays acyclic. Tokens are
// verified offline against the published key set, so no module calls auth on
// a request path.
package auth

import "context"

// Port is the interface users holds for auth. The monolith satisfies it with a
// local adapter over the module's service, the micro-services build with a gRPC
// client; users cannot tell which it has.
type Port interface {
	CreateCredential(
		ctx context.Context,
		req *CreateCredentialRequest,
	) (*CreateCredentialResponse, error)
	DeleteCredential(
		ctx context.Context,
		req *DeleteCredentialRequest,
	) (*DeleteCredentialResponse, error)
}

// SubjectAccountDeleted carries an AuthAccountDeleted. It is published only
// when an account holder deletes their account, never by DeleteCredential.
const SubjectAccountDeleted = "streamy.auth.account.deleted"
