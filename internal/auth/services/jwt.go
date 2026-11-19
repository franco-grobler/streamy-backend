package services

import (
	"crypto/ecdsa"
	"sync"
	"time"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	keyreplacer "github.com/franco-grobler/streamy-backend/internal/key-replacer"
	"github.com/franco-grobler/streamy-backend/pkg/fs"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

var (
	_ jwt.AuthJwtService   = (*JwtService)(nil)
	_ jwt.ClientJwtService = (*JwtService)(nil)
)

// signingDelay is how long a new key waits before it signs. Every holder of
// the key set learns of a new key within the auth module's reload interval
// (30 minutes), plus a JWKS refresh (5 minutes) for a micro-service; a key
// that signed sooner would make tokens that some of them reject.
const signingDelay = time.Hour

// JwtService signs and verifies tokens using the ECDSA keys maintained by the
// key replacer. Keys are held in memory and can be reloaded while running, so
// a rotation does not require a restart.
type JwtService struct {
	fileSystem fs.FileSystem
	keyPath    string

	// issuer and the lifetimes are read once at construction, so minting a
	// token does not re-read configuration on every request.
	issuer          string
	accessLifetime  time.Duration
	refreshLifetime time.Duration

	// mutex guards the fields below, which Reload replaces wholesale.
	mutex       sync.RWMutex
	keyring     []keyreplacer.Key
	privateKeys *[]ecdsa.PrivateKey
	keyFunc     jwt.Keyfunc
}

// NewJwtService creates a JwtService with the keys currently on disk.
func NewJwtService() (*JwtService, error) {
	config := auth.GetConfig()
	service := &JwtService{
		fileSystem: fs.NewLocal(),
		keyPath:    config.Jwt.Secrets.Directory,
		issuer:     config.Jwt.Issuer,
		// Lifetimes are configured in seconds.
		accessLifetime:  time.Duration(config.Jwt.Lifetime.Access) * time.Second,
		refreshLifetime: time.Duration(config.Jwt.Lifetime.Refresh) * time.Second,
	}

	if err := service.Reload(); err != nil {
		return nil, err
	}

	return service, nil
}

// Reload re-reads the signing keys from disk, picking up any rotation
// performed by the key replacer.
func (j *JwtService) Reload() error {
	keys, err := keyreplacer.GetKeys(j.fileSystem, j.keyPath)
	if err != nil {
		return err
	}

	privateKeys := make([]ecdsa.PrivateKey, len(keys))
	for i, key := range keys {
		privateKeys[i] = key.PrivateKey
	}

	keyFunc, err := jwt.NewKeyfunc(&privateKeys)
	if err != nil {
		return err
	}

	j.mutex.Lock()
	defer j.mutex.Unlock()
	j.keyring = keys
	j.privateKeys = &privateKeys
	j.keyFunc = keyFunc

	return nil
}

// keys returns the current key material without holding the lock any longer
// than the read itself takes.
func (j *JwtService) keys() (*[]ecdsa.PrivateKey, jwt.Keyfunc) {
	j.mutex.RLock()
	defer j.mutex.RUnlock()
	return j.privateKeys, j.keyFunc
}

// signingKey returns the key new tokens are signed with.
func (j *JwtService) signingKey() (*ecdsa.PrivateKey, error) {
	j.mutex.RLock()
	keys := j.keyring
	j.mutex.RUnlock()

	return pickSigningKey(keys, time.Now())
}

// pickSigningKey chooses the newest key that is at least signingDelay old, so
// that every process verifying tokens holds it by now. GetKeys orders keys
// newest first. When every key is younger, as on a fresh deployment, the
// oldest signs: it is the one most likely to be known everywhere.
func pickSigningKey(keys []keyreplacer.Key, now time.Time) (*ecdsa.PrivateKey, error) {
	if len(keys) == 0 {
		return nil, jwt.ErrNoKeys
	}

	for i := range keys {
		if now.Sub(keys[i].Written) >= signingDelay {
			return &keys[i].PrivateKey, nil
		}
	}

	return &keys[len(keys)-1].PrivateKey, nil
}

// KeySet implements jwt.ClientJwtService.
func (j *JwtService) KeySet() (*jwt.VerificationKeySet, error) {
	privateKeys, _ := j.keys()
	return jwt.NewVerificationKeySet(privateKeys)
}

// JSONWebKeySet returns the public half of every key held, for publication on
// the JWKS endpoint.
func (j *JwtService) JSONWebKeySet() ([]jwt.JSONWebKey, error) {
	privateKeys, _ := j.keys()
	return jwt.NewJSONWebKeySet(privateKeys)
}

// lifetime resolves the configured lifetime for a token type.
func (j *JwtService) lifetime(tokenType jwt.TokenType) time.Duration {
	if tokenType == jwt.Refresh {
		return j.refreshLifetime
	}
	return j.accessLifetime
}

// CreateToken implements jwt.AuthJwtService.
func (j *JwtService) CreateToken(
	userID string,
	audience []string,
	tokenType jwt.TokenType,
) (string, error) {
	return j.createToken(
		userID,
		audience,
		[]jwt.AuthenticationMethod{jwt.Password},
		tokenType,
	)
}

// CreateTokenPair implements jwt.AuthJwtService. Both tokens describe the same
// authentication event, so they share the authentication methods that produced
// them and differ only in type and lifetime.
func (j *JwtService) CreateTokenPair(
	userID string,
	audience []string,
	method []jwt.AuthenticationMethod,
) (string, string, error) {
	access, err := j.createToken(userID, audience, method, jwt.Access)
	if err != nil {
		return "", "", err
	}

	refresh, err := j.createToken(userID, audience, method, jwt.Refresh)
	if err != nil {
		return "", "", err
	}

	return access, refresh, nil
}

func (j *JwtService) createToken(
	userID string,
	audience []string,
	method []jwt.AuthenticationMethod,
	tokenType jwt.TokenType,
) (string, error) {
	privateKey, err := j.signingKey()
	if err != nil {
		return "", err
	}

	return jwt.CreateToken(
		jwt.NewClaims(
			userID,
			j.issuer,
			audience,
			method,
			tokenType,
			j.lifetime(tokenType),
		),
		privateKey,
	)
}

// VerifyToken implements jwt.AuthJwtService.
func (j *JwtService) VerifyToken(token string) (*jwt.Claims, error) {
	_, keyFunc := j.keys()
	if keyFunc == nil {
		return nil, jwt.ErrNoKeys
	}
	return jwt.VerifyToken(token, keyFunc)
}
