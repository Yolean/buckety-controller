// Package password generates and checks the passwords drivers mint
// for per-access accounts (mysql users, kadm SCRAM credentials).
//
// Passwords are drawn from the URL-unreserved characters: they need
// no escaping in a SQL string literal, a mysql:// URL, a JAAS config
// line, a shell heredoc or an env var. Generated ones contain all
// four character classes so password-policy plugins
// (simple_password_check) accept them.
package password

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"regexp"
	"strings"
)

const (
	// Len is the length of a generated password: about 190 bits
	// from crypto/rand.
	Len = 32
	// MinLen and MaxLen bound a password read back from a Secret.
	MinLen   = 16
	MaxLen   = 128
	specials = "-._~"
	alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789" + specials
)

var re = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

// Generate returns a new random password of Len characters.
func Generate() (string, error) {
	max := big.NewInt(int64(len(alphabet)))
	b := make([]byte, Len)
	for {
		for i := range b {
			n, err := rand.Int(rand.Reader, max)
			if err != nil {
				return "", fmt.Errorf("generate password: %w", err)
			}
			b[i] = alphabet[n.Int64()]
		}
		if hasAllClasses(string(b)) {
			return string(b), nil
		}
	}
}

func hasAllClasses(s string) bool {
	return strings.ContainsAny(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") &&
		strings.ContainsAny(s, "abcdefghijklmnopqrstuvwxyz") &&
		strings.ContainsAny(s, "0123456789") &&
		strings.ContainsAny(s, specials)
}

// Validate checks a password taken from an access Secret. The error
// never contains the value.
func Validate(p string) error {
	if len(p) < MinLen || len(p) > MaxLen || !re.MatchString(p) {
		return fmt.Errorf("password must be %d-%d characters of A-Z a-z 0-9 and %s", MinLen, MaxLen, specials)
	}
	return nil
}
