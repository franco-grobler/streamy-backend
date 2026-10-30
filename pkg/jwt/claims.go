package jwt

import "github.com/golang-jwt/jwt/v5"

// TokenType Allowed token types for the JWT claims.
type TokenType string

// Token type values
const (
	Access  TokenType = "access"
	Refresh TokenType = "refresh"
)

// AuthenticationMethod represents the method used for authentication.
// Described in https://www.rfc-editor.org/rfc/rfc8176.html#section-2
type AuthenticationMethod string

// AMR claim values
const (
	Face            AuthenticationMethod = "face"
	Fingerprint     AuthenticationMethod = "fpt"
	GeoLocation     AuthenticationMethod = "geo"
	Hardware        AuthenticationMethod = "hwk"
	Iris            AuthenticationMethod = "iris"
	Knowledge       AuthenticationMethod = "kba"
	MultiChannel    AuthenticationMethod = "mca"
	MultiFactor     AuthenticationMethod = "mfa"
	OneTimePassword AuthenticationMethod = "otp"
	PersonalIDNum   AuthenticationMethod = "pin"
	Password        AuthenticationMethod = "pwd"
	Reset           AuthenticationMethod = "rba"
	Retina          AuthenticationMethod = "retina"
	SmartCard       AuthenticationMethod = "sc"
	SMS             AuthenticationMethod = "sms"
	SoftwareKey     AuthenticationMethod = "swk"
	Telephone       AuthenticationMethod = "tel"
	User            AuthenticationMethod = "user"
	VoicePrint      AuthenticationMethod = "vbm"
	WindowsHello    AuthenticationMethod = "wia"
)

// Claims JWT claims structure
type Claims struct {
	// The 'amr' (Authentication Methods References) claim. See https://www.rfc-editor.org/rfc/rfc8176.html
	Method []AuthenticationMethod `json:"amr,omitempty"`
	// Differentiate between token types
	Type TokenType `json:"typ,omitempty"`

	jwt.RegisteredClaims
}
