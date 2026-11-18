package hashers_test

import (
	"testing"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	"github.com/franco-grobler/streamy-backend/internal/auth/hashers"
)

// configured is the hasher as the service builds it, from config/auth.yaml,
// so the benchmarks measure the cost the builds run at.
func configured(b *testing.B) *hashers.Argon2ID {
	b.Chdir("../../..")
	h := auth.GetConfig().Hasher

	return hashers.NewArgon2ID(h.Memory, h.Iterations, h.Parallelism, h.SaltLength, h.KeyLength)
}

func BenchmarkCreateHash(b *testing.B) {
	hasher := configured(b)
	password := "password"
	for b.Loop() {
		_, err := hasher.CreateHash(password)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCompareHashAndPassword(b *testing.B) {
	hasher := configured(b)
	password := "password"
	hash, err := hasher.CreateHash(password)
	if err != nil {
		b.Fatal(err)
	}

	for b.Loop() {
		hasher.CompareHashAndPassword(hash, password)
	}
}
