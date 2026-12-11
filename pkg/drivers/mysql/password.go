package mysql

import (
	"errors"
	"fmt"
	"strings"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/Yolean/buckety-controller/pkg/drivers/password"
)

func generatePassword() (string, error) {
	p, err := password.Generate()
	if err != nil {
		return "", fmt.Errorf("mysql: %w", err)
	}
	return p, nil
}

// validatePassword checks a password taken from an access Secret.
// The error never contains the value.
func validatePassword(p string) error { return password.Validate(p) }

// passwordLen is the length of a generated password.
const passwordLen = password.Len

// redact removes secret from an error's text. Server errors can
// quote the statement, and the statement can carry a password.
func redact(err error, secret string) error {
	if err == nil || secret == "" || !strings.Contains(err.Error(), secret) {
		return err
	}
	return redactedError(strings.ReplaceAll(err.Error(), secret, "<redacted>"))
}

// statementError describes an error from a statement that carried a
// password. A server error keeps only its number: messages such as
// a parse error's "near '...'" quote the statement and may cut it
// mid-password, which redact cannot catch.
func statementError(err error, password string) error {
	var me *gomysql.MySQLError
	if errors.As(err, &me) {
		hint := ""
		switch me.Number {
		case 1819:
			hint = ": the server's password policy rejected the password"
		case 1227:
			hint = ": the controller's account lacks the CREATE USER privilege"
		}
		return redactedError(fmt.Sprintf("server error %d%s", me.Number, hint))
	}
	return redact(err, password)
}

type redactedError string

func (e redactedError) Error() string { return string(e) }
