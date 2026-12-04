// Package account holds the rules and cryptography for optional visitor
// accounts: email syntax, encryption at rest, password hashing and tokens.
// Email addresses are never verified, so nothing may be granted on the
// strength of an address alone.
package account

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Password length limits, in characters.
const (
	MinPassword = 10
	MaxPassword = 128
)

var (
	localRe = regexp.MustCompile("^[a-z0-9!#$%&'*+/=?^_`{|}~-]+(\\.[a-z0-9!#$%&'*+/=?^_`{|}~-]+)*$")
	labelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// ErrEmail means the address is not syntactically valid.
var ErrEmail = errors.New("invalid email address")

// NormalizeEmail trims and lowercases an address and checks its syntax.
func NormalizeEmail(s string) (string, error) {
	s = strings.TrimSpace(s)
	// ASCII only, checked before lowercasing so no other letter can fold into it.
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return "", ErrEmail
		}
	}
	s = strings.ToLower(s)
	local, domain, ok := strings.Cut(s, "@")
	if !ok || len(s) > 254 || len(local) > 64 || !localRe.MatchString(local) {
		return "", ErrEmail
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return "", ErrEmail
	}
	for _, l := range labels {
		if !labelRe.MatchString(l) {
			return "", ErrEmail
		}
	}
	if tld := labels[len(labels)-1]; len(tld) < 2 || tld[0] < 'a' || tld[0] > 'z' {
		return "", ErrEmail
	}
	return s, nil
}

// Passwords of acceptable length that are guessed first.
var common = map[string]bool{
	"1234567890": true, "0123456789": true, "12345678910": true, "123456789a": true, "1q2w3e4r5t": true,
	"qwertyuiop": true, "qwerty12345": true, "qwerty123456": true, "password12": true, "password123": true,
	"password1234": true, "passw0rd123": true, "iloveyou123": true, "abcdefghij": true, "abc1234567": true,
	"1111111111": true, "0000000000": true, "letmein1234": true, "welcome123": true, "admin12345": true,
}

// CheckPassword returns a message for the visitor if the password is not acceptable.
func CheckPassword(password, email string) string {
	n := utf8.RuneCountInString(password)
	switch {
	case !utf8.ValidString(password):
		return "The password contains invalid characters."
	case n < MinPassword:
		return fmt.Sprintf("Use a password of at least %d characters.", MinPassword)
	case n > MaxPassword:
		return fmt.Sprintf("Use a password of at most %d characters.", MaxPassword)
	}
	low := strings.ToLower(password)
	local, _, _ := strings.Cut(email, "@")
	if common[low] || low == email || low == local || strings.Count(low, low[:1]) == len(low) {
		return "That password is too easy to guess. Please choose another."
	}
	return ""
}

// argon2id parameters (OWASP baseline: 19 MiB, 2 passes).
const (
	argonMemory = 19 * 1024
	argonTime   = 2
	argonKeyLen = 32
)

// Hasher hashes passwords, a few at a time so memory use stays bounded.
type Hasher struct{ slots chan struct{} }

// NewHasher allows n concurrent hash computations.
func NewHasher(n int) *Hasher { return &Hasher{slots: make(chan struct{}, n)} }

func (h *Hasher) key(ctx context.Context, password string, salt []byte) ([]byte, error) {
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return argon2.IDKey([]byte(password), salt, argonTime, argonMemory, 1, argonKeyLen), nil
}

var b64 = base64.RawStdEncoding

// Hash returns "argon2id$<salt>$<key>".
func (h *Hasher) Hash(ctx context.Context, password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := h.key(ctx, password, salt)
	if err != nil {
		return "", err
	}
	return "argon2id$" + b64.EncodeToString(salt) + "$" + b64.EncodeToString(key), nil
}

// Verify reports whether password matches a stored hash. An empty hash (no such
// account) costs the same time and never matches.
func (h *Hasher) Verify(ctx context.Context, password, stored string) (bool, error) {
	salt, want := make([]byte, 16), []byte(nil)
	if stored != "" {
		parts := strings.Split(stored, "$")
		if len(parts) != 3 || parts[0] != "argon2id" {
			return false, errors.New("malformed password hash")
		}
		var err1, err2 error
		salt, err1 = b64.DecodeString(parts[1])
		want, err2 = b64.DecodeString(parts[2])
		if err := errors.Join(err1, err2); err != nil {
			return false, err
		}
	}
	got, err := h.key(ctx, password, salt)
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// Vault protects addresses at rest: AES-256-GCM for the value and a keyed hash
// to look an account up without decrypting.
type Vault struct {
	aead     cipher.AEAD
	indexKey []byte
}

// NewVault takes two independent 32-byte keys written as hex.
func NewVault(encryptionKeyHex, indexKeyHex string) (*Vault, error) {
	ek, err1 := hex.DecodeString(encryptionKeyHex)
	ik, err2 := hex.DecodeString(indexKeyHex)
	// The decode errors are dropped on purpose: they quote bytes of the key.
	if err1 != nil || err2 != nil || len(ek) != 32 || len(ik) != 32 {
		return nil, errors.New("email keys must each be 64 hex characters")
	}
	if hmac.Equal(ek, ik) {
		return nil, errors.New("email keys must differ")
	}
	block, err := aes.NewCipher(ek)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &Vault{aead: aead, indexKey: ik}, nil
}

// Index is the lookup value of a normalised address.
func (v *Vault) Index(email string) []byte {
	m := hmac.New(sha256.New, v.indexKey)
	m.Write([]byte(email))
	return m.Sum(nil)
}

// Seal encrypts an address, bound to its lookup value.
func (v *Vault) Seal(email string) []byte {
	return v.aead.Seal(nil, nil, []byte(email), v.Index(email))
}

// Open decrypts an address sealed with the given lookup value.
func (v *Vault) Open(sealed, index []byte) (string, error) {
	b, err := v.aead.Open(nil, nil, sealed, index)
	return string(b), err
}

// NewToken returns a random session token and the hash that is stored.
func NewToken() (token string, hash []byte, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, HashToken(token), nil
}

// HashToken is how a session token is looked up.
func HashToken(token string) []byte {
	s := sha256.Sum256([]byte(token))
	return s[:]
}
