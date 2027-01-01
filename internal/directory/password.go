package directory

import (
	"errors"

	"github.com/woodleighschool/goodies/auth/v3/authn"
)

// ErrWeakPassword indicates a password below the application's minimum length.
var ErrWeakPassword = errors.New("password must be at least 12 characters")

func hashPassword(password string) (string, error) {
	if len(password) < 12 {
		return "", ErrWeakPassword
	}
	return authn.HashPassword(password)
}
