package mysql

import (
	"errors"
	"strings"
	"testing"
)

// The password policy itself is tested in pkg/drivers/password.
func TestGeneratePassword(t *testing.T) {
	p, err := generatePassword()
	if err != nil {
		t.Fatal(err)
	}
	if len(p) != passwordLen {
		t.Fatalf("generated password has %d characters", len(p))
	}
	if err := validatePassword(p); err != nil {
		t.Fatalf("generated password rejected: %v", err)
	}
}

func TestRedact(t *testing.T) {
	err := redact(errors.New("near 'Secret-Value-123' at line 1"), "Secret-Value-123")
	if strings.Contains(err.Error(), "Secret-Value-123") || !strings.Contains(err.Error(), "<redacted>") {
		t.Fatalf("redact = %v", err)
	}
	orig := errors.New("unrelated")
	if redact(orig, "x-y-z") != orig {
		t.Fatal("redact replaced an error without the secret")
	}
	if redact(nil, "x") != nil {
		t.Fatal("redact(nil)")
	}
}
