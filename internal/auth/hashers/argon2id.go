package hashers

import (
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Identifier is the unique identifier for the Argon2ID hasher.
const Identifier = "argon2id"

var _ Hasher = (*Argon2ID)(nil)

type argonParams struct {
	memory      uint32
	iterations  uint32
	parallelism uint8
	saltLength  uint32
	keyLength   uint32
}

// Argon2ID implements the Argon2id hashing algorithm.
type Argon2ID struct {
	params argonParams
}

// NewArgon2ID creates a new Argon2ID hasher with the given parameters.
func NewArgon2ID(
	memory uint32,
	iterations uint32,
	parallelism uint8,
	saltLength uint32,
	keyLength uint32,
) *Argon2ID {
	return &Argon2ID{
		params: argonParams{
			memory:      memory,
			iterations:  iterations,
			parallelism: parallelism,
			saltLength:  saltLength,
			keyLength:   keyLength,
		},
	}
}

// NewArgon2IDWithDefaults creates a new Argon2ID hasher with the default parameters.
// 64 MB memory, 3 iterations, 2 threads, 16 bytes salt, 32 bytes key
func NewArgon2IDWithDefaults() *Argon2ID {
	return NewArgon2ID(64*1024, 3, 2, 16, 32)
}

// CompareHashAndPassword implements Hasher.
func (a *Argon2ID) CompareHashAndPassword(hash string, raw string) bool {
	p, salt, key, err := decodeHash(hash)
	if err != nil {
		return false
	}

	otherKey := argon2.IDKey([]byte(raw), salt, p.iterations, p.memory, p.parallelism, p.keyLength)

	return subtle.ConstantTimeCompare(key, otherKey) == 1
}

// CreateHash implements Hasher.
func (a *Argon2ID) CreateHash(raw string) (string, error) {
	p := a.params
	salt, err := generateRandomBytes(p.saltLength)
	if err != nil {
		return "", err
	}

	hash := argon2.IDKey([]byte(raw), salt, p.iterations, p.memory, p.parallelism, p.keyLength)

	// Base64 encode the salt and hashed password.
	b64Salt := base64.RawStdEncoding.EncodeToString(salt)
	b64Hash := base64.RawStdEncoding.EncodeToString(hash)

	// Return a string using the standard encoded hash representation.
	encodedHash := fmt.Sprintf(
		"$%s$v=%d$m=%d,t=%d,p=%d$%s$%s",
		Identifier,
		argon2.Version,
		p.memory,
		p.iterations,
		p.parallelism,
		b64Salt,
		b64Hash,
	)

	return encodedHash, nil
}

func decodeHash(encodedHash string) (p *argonParams, salt, hash []byte, err error) {
	vals := strings.Split(encodedHash, "$")
	if len(vals) != 6 {
		return nil, nil, nil, fmt.Errorf("%s: invalid hash format", Identifier)
	}

	var version int
	_, err = fmt.Sscanf(vals[2], "v=%d", &version)
	if err != nil {
		return nil, nil, nil, err
	}
	if version != argon2.Version {
		return nil, nil, nil, fmt.Errorf("%s: incompatible version", Identifier)
	}

	p = &argonParams{}
	_, err = fmt.Sscanf(vals[3], "m=%d,t=%d,p=%d", &p.memory, &p.iterations, &p.parallelism)
	if err != nil {
		return nil, nil, nil, err
	}

	salt, err = base64.RawStdEncoding.DecodeString(vals[4])
	if err != nil {
		return nil, nil, nil, err
	}
	p.saltLength = uint32(len(salt))

	hash, err = base64.RawStdEncoding.DecodeString(vals[5])
	if err != nil {
		return nil, nil, nil, err
	}
	p.keyLength = uint32(len(hash))

	return p, salt, hash, nil
}
