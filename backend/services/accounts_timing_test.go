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
	if cost, err := bcrypt.Cost(accounts.dummyHash); err != nil || cost != bcrypt.DefaultCost {
		t.Fatalf("dummy hash cost %d: %v", cost, err)
	}
	var compared [][]byte
	real := accounts.compare
	accounts.compare = func(hash, password []byte) error {
		compared = append(compared, hash)
		return real(hash, password)
	}

	if _, err := accounts.Authenticate("nobody", "guess"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatal(err)
	}
	if len(compared) != 1 || !bytes.Equal(compared[0], accounts.dummyHash) {
		t.Fatalf("unknown user: %d comparisons", len(compared))
	}

	compared = nil
	if _, err := accounts.Authenticate("known", "guess"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatal(err)
	}
	if len(compared) != 1 || string(compared[0]) != user.Password {
		t.Fatalf("wrong password: %d comparisons", len(compared))
	}
}
