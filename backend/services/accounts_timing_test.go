package services

import (
	"bytes"
	"errors"
	"testing"

	"golang.org/x/crypto/bcrypt"
	"oneimg/backend/models"
)

func TestAuthenticateUnknownUserRunsDummyCompare(t *testing.T) {
	db := newServiceTestDB(t)
	user := createServiceTestUser(t, db, "known", "right-password", models.RoleAdmin)
	accounts := NewAccountService(db)
	if cost, err := bcrypt.Cost(dummyHash); err != nil || cost != bcrypt.DefaultCost {
		t.Fatalf("dummy hash cost %d: %v", cost, err)
	}
	var compared [][]byte
	real := accounts.compare
	recording := func(hash, password []byte) error {
		compared = append(compared, hash)
		return real(hash, password)
	}
	accounts.compare = recording

	if _, err := accounts.Authenticate("nobody", "guess"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatal(err)
	}
	if len(compared) != 1 || !bytes.Equal(compared[0], dummyHash) {
		t.Fatalf("unknown user: %d comparisons", len(compared))
	}

	accounts.compare = func(_, _ []byte) error { return nil }
	if _, err := accounts.Authenticate("nobody", "guess"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("unknown user logged in with the password of the dummy hash: %v", err)
	}

	accounts.compare = recording
	compared = nil
	if _, err := accounts.Authenticate("known", "guess"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatal(err)
	}
	if len(compared) != 1 || string(compared[0]) != user.Password {
		t.Fatalf("wrong password: %d comparisons", len(compared))
	}
}
