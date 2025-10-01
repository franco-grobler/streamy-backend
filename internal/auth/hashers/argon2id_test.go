package hashers

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/crypto/argon2"
)

func TestArgon2ID(t *testing.T) {
	t.Parallel()
	hasher := NewArgon2IDWithDefalts()

	testCases := []struct {
		name                 string
		password             string
		comparePassword      string
		expectMatch          bool
		checkDifferentHashes bool
	}{
		{
			name:            "should create a hash and compare it successfully",
			password:        "password",
			comparePassword: "password",
			expectMatch:     true,
		},
		{
			name:            "should return false for wrong password",
			password:        "password",
			comparePassword: "wrongpassword",
			expectMatch:     false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hash, err := hasher.CreateHash(tc.password)
			assert.NoError(t, err)
			assert.NotEmpty(t, hash)

			assert.Equal(t, tc.expectMatch, hasher.CompareHashAndPassword(hash, tc.comparePassword))
		})
	}

	t.Run("should create different hashes for the same password", func(t *testing.T) {
		password := "password"
		hash, err := hasher.CreateHash(password)
		hash2, err2 := hasher.CreateHash(password)
		assert.NoError(t, err)
		assert.NoError(t, err2)
		assert.NotEmpty(t, hash2)
		assert.NotEqual(t, hash, hash2)
	})
}

func TestNewArgon2ID(t *testing.T) {
	t.Parallel()
	hasher := NewArgon2ID(1, 2, 3, 4, 5)
	assert.Equal(t, uint32(1), hasher.params.memory)
	assert.Equal(t, uint32(2), hasher.params.iterations)
	assert.Equal(t, uint8(3), hasher.params.parallelism)
	assert.Equal(t, uint32(4), hasher.params.saltLength)
	assert.Equal(t, uint32(5), hasher.params.keyLength)
}

func TestDecodeHash(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		hash      string
		wantErr   bool
		errString string
	}{
		{
			name:    "invalid hash format",
			hash:    "invalidhash",
			wantErr: true,
		},
		{
			name: "incompatible version",
			hash: fmt.Sprintf(
				"$%s$v=%d$m=%d,t=%d,p=%d$%s$%s",
				Identifier,
				argon2.Version+1,
				1, 2, 3, "salt", "hash",
			),
			wantErr:   true,
			errString: "incompatible version",
		},
		{
			name: "invalid version format",
			hash: fmt.Sprintf(
				"$%s$v=%s$m=%d,t=%d,p=%d$%s$%s",
				Identifier,
				"invalid",
				1, 2, 3, "salt", "hash",
			),
			wantErr: true,
		},
		{
			name: "invalid params format",
			hash: fmt.Sprintf(
				"$%s$v=%d$m=%s,t=%d,p=%d$%s$%s",
				Identifier,
				argon2.Version,
				"invalid", 2, 3, "salt", "hash",
			),
			wantErr: true,
		},
		{
			name: "invalid salt encoding",
			hash: fmt.Sprintf(
				"$%s$v=%d$m=%d,t=%d,p=%d$%s$%s",
				Identifier,
				argon2.Version,
				1, 2, 3, "!!!", "hash",
			),
			wantErr: true,
		},
		{
			name: "invalid hash encoding",
			hash: fmt.Sprintf(
				"$%s$v=%d$m=%d,t=%d,p=%d$%s$%s",
				Identifier,
				argon2.Version,
				1, 2, 3, "c2FsdA==", "!!!",
			),
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, _, err := decodeHash(tc.hash)
			if tc.wantErr {
				assert.Error(t, err)
				if tc.errString != "" {
					assert.Contains(t, err.Error(), tc.errString)
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCompareHashAndPassword_Error(t *testing.T) {
	t.Parallel()
	hasher := NewArgon2IDWithDefalts()
	t.Run("should return false on decode error", func(t *testing.T) {
		t.Parallel()
		assert.False(t, hasher.CompareHashAndPassword("invalid", "password"))
	})
}

func BenchmarkCreateHash(b *testing.B) {
	hasher := NewArgon2IDWithDefalts()
	password := "password"
	for b.Loop() {
		_, err := hasher.CreateHash(password)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCompareHashAndPassword(b *testing.B) {
	hasher := NewArgon2IDWithDefalts()
	password := "password"
	hash, err := hasher.CreateHash(password)
	if err != nil {
		b.Fatal(err)
	}

	for b.Loop() {
		hasher.CompareHashAndPassword(hash, password)
	}
}
