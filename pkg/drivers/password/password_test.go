package password

import (
	"strings"
	"testing"
)

func TestGenerate(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		p, err := Generate()
		if err != nil {
			t.Fatal(err)
		}
		if len(p) != Len || !re.MatchString(p) || !hasAllClasses(p) {
			t.Fatalf("generated password %d does not meet the policy", i)
		}
		if err := Validate(p); err != nil {
			t.Fatalf("generated password rejected: %v", err)
		}
		if seen[p] {
			t.Fatal("generated password repeated")
		}
		seen[p] = true
	}
}

func TestValidate(t *testing.T) {
	if err := Validate("Abcdefgh-1234567"); err != nil {
		t.Errorf("16 safe characters: %v", err)
	}
	bad := []string{
		"", "short-1A", strings.Repeat("a", 129),
		"Abcdefgh-123456'", `Abcdefgh-123456\`, "Abcdefgh-123456 ", "Abcdefgh-123456@",
		"Abcdefgh-123456;", "Abcdefgh-123456`", "Abcdefgh-123456ä", "Abcdefgh-123456\n",
		`Abcdefgh-123456"`,
	}
	for _, p := range bad {
		err := Validate(p)
		if err == nil {
			t.Errorf("password %d accepted", len(p))
			continue
		}
		if p != "" && strings.Contains(err.Error(), p) {
			t.Errorf("validation error echoes the password")
		}
	}
}
