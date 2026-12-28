package services

import (
	"errors"
	"strings"
	"testing"

	"oneimg/backend/models"
)

func createServiceAdminWithCodes(t *testing.T, dbUser *UserService, username string, codes []string) models.User {
	t.Helper()
	user := models.User{
		Username:   username,
		Password:   "unused-hash",
		Role:       models.RoleAdmin,
		Permission: models.Permission{Codes: codes, Buckets: []int{}},
	}
	if err := dbUser.db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	return user
}

func TestPasswordByteLimit72(t *testing.T) {
	db := newServiceTestDB(t)
	if err := db.Create(&models.Settings{StartRegister: true}).Error; err != nil {
		t.Fatal(err)
	}
	users := NewUserService(db)
	accounts := NewAccountService(db)
	superAdmin := createServiceAdminWithCodes(t, users, "superadmin-pwd", []string{})

	pass72ASCII := strings.Repeat("a", 72)
	pass73ASCII := strings.Repeat("a", 73)
	pass72UTF8 := strings.Repeat("密", 24) // 24 * 3 = 72 bytes
	pass75UTF8 := strings.Repeat("密", 25) // 25 * 3 = 75 bytes

	if _, err := users.Create(superAdmin, "user-72-ascii", pass72ASCII, models.RoleUser); err != nil {
		t.Fatalf("Create 72-byte ASCII failed: %v", err)
	}
	if _, err := users.Create(superAdmin, "user-72-utf8", pass72UTF8, models.RoleUser); err != nil {
		t.Fatalf("Create 72-byte UTF-8 failed: %v", err)
	}
	if _, err := users.Create(superAdmin, "user-73-ascii", pass73ASCII, models.RoleUser); !errors.Is(err, ErrPasswordInvalid) {
		t.Fatalf("Create 73-byte ASCII err = %v, want ErrPasswordInvalid", err)
	}
	if _, err := users.Create(superAdmin, "user-75-utf8", pass75UTF8, models.RoleUser); !errors.Is(err, ErrPasswordInvalid) {
		t.Fatalf("Create 75-byte UTF-8 err = %v, want ErrPasswordInvalid", err)
	}

	registered, err := accounts.Register("reg-72-ascii", pass72ASCII)
	if err != nil {
		t.Fatalf("Register 72-byte ASCII failed: %v", err)
	}
	if _, err := accounts.Register("reg-73-ascii", pass73ASCII); !errors.Is(err, ErrPasswordInvalid) {
		t.Fatalf("Register 73-byte ASCII err = %v, want ErrPasswordInvalid", err)
	}
	if _, err := accounts.Update(registered.ID, pass72ASCII, nil, &pass73ASCII, "", registered.AuthVersion); !errors.Is(err, ErrPasswordInvalid) {
		t.Fatalf("Update 73-byte ASCII err = %v, want ErrPasswordInvalid", err)
	}
	if _, err := accounts.Update(registered.ID, pass72ASCII, nil, &pass72UTF8, "", registered.AuthVersion); err != nil {
		t.Fatalf("Update 72-byte UTF-8 failed: %v", err)
	}
}
