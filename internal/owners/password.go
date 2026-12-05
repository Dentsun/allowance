// Package owners holds owner sign-in: password hashing, session tokens and input rules.
package owners

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"
)

// Parameters for new hashes (ADR 0023). Stored hashes carry their own, so these can be raised later.
const (
	argonMemoryKiB = 19456
	argonTime      = 2
	argonThreads   = 1
	saltLen        = 16
	keyLen         = 32

	// Bounds on parameters read back from a stored hash, so a corrupt row cannot ask for gigabytes.
	maxMemoryKiB = 262144
	maxTime      = 10
	maxThreads   = 4

	maxConcurrentHashes = 4
)

var (
	// hashSlots caps argon2id runs process-wide: each holds argonMemoryKiB of memory.
	hashSlots = make(chan struct{}, maxConcurrentHashes)

	errBadHash = errors.New("owners: stored password hash is not usable")

	b64 = base64.RawStdEncoding
)

func acquire(ctx context.Context) (release func(), err error) {
	select {
	case hashSlots <- struct{}{}:
		return func() { <-hashSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// HashPassword returns an argon2id PHC string for password.
func HashPassword(ctx context.Context, password string) (string, error) {
	release, err := acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("owners: read random salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemoryKiB, argonThreads, keyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemoryKiB, argonTime, argonThreads, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// VerifyPassword reports whether password matches the PHC string hash. A hash it cannot use is an error.
func VerifyPassword(ctx context.Context, password, hash string) (bool, error) {
	salt, want, mem, time, threads, err := parsePHC(hash)
	if err != nil {
		return false, err
	}
	release, err := acquire(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	got := argon2.IDKey([]byte(password), salt, time, mem, threads, uint32(len(want))) //nolint:gosec // length bounded by parsePHC
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

func parsePHC(hash string) (salt, key []byte, mem, time uint32, threads uint8, err error) {
	parts := strings.Split(hash, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return nil, nil, 0, 0, 0, errBadHash
	}
	params := strings.Split(parts[3], ",")
	if len(params) != 3 {
		return nil, nil, 0, 0, 0, errBadHash
	}
	m, okM := paramValue(params[0], "m=", 8, maxMemoryKiB)
	t, okT := paramValue(params[1], "t=", 1, maxTime)
	p, okP := paramValue(params[2], "p=", 1, maxThreads)
	if !okM || !okT || !okP {
		return nil, nil, 0, 0, 0, errBadHash
	}
	if salt, err = b64.DecodeString(parts[4]); err != nil || len(salt) < 8 {
		return nil, nil, 0, 0, 0, errBadHash
	}
	if key, err = b64.DecodeString(parts[5]); err != nil || len(key) < 4 || len(key) > 64 {
		return nil, nil, 0, 0, 0, errBadHash
	}
	return salt, key, uint32(m), uint32(t), uint8(p), nil //nolint:gosec // bounded above
}

func paramValue(s, prefix string, lo, hi uint64) (uint64, bool) {
	v, ok := strings.CutPrefix(s, prefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 32)
	if err != nil || n < lo || n > hi {
		return 0, false
	}
	return n, true
}

var dummyHash = sync.OnceValue(func() string {
	h, err := HashPassword(context.Background(), "dummy password for timing")
	if err != nil {
		panic(err)
	}
	return h
})

// VerifyAgainstDummy costs what a real verification costs. Login calls it for an unknown email so that
// unknown email and wrong password take the same time.
func VerifyAgainstDummy(ctx context.Context, password string) error {
	_, err := VerifyPassword(ctx, password, dummyHash())
	return err
}

// WarmUp computes the dummy hash now, so the first login for an unknown email does not pay for two hashes.
func WarmUp() { dummyHash() }
