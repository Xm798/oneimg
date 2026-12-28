package services

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strings"
	"unicode/utf8"

	"oneimg/backend/models"
	"oneimg/backend/utils/localsecret"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

var (
	ErrInvalidCredentials      = errors.New("invalid credentials")
	ErrAccountDisabled         = errors.New("account is disabled")
	ErrRegistrationDisabled    = errors.New("registration is disabled")
	ErrAccountFieldsRequired   = errors.New("at least one account field is required")
	ErrUsernameChangeForbidden = errors.New("username change is forbidden")
	ErrCurrentPassword         = errors.New("current password is incorrect")
)

type AccountService struct {
	db           *gorm.DB
	recoveryPath string
	compare      func(hash, password []byte) error
	// dummyHash is compared for unknown usernames so a miss costs the same bcrypt work as a wrong password.
	dummyHash []byte
}

func NewAccountService(db *gorm.DB) *AccountService {
	dummy, err := bcrypt.GenerateFromPassword([]byte(rand.Text()), bcrypt.DefaultCost)
	if err != nil {
		panic(err)
	}
	return &AccountService{db: db, compare: bcrypt.CompareHashAndPassword, dummyHash: dummy}
}

func (s *AccountService) WithContext(ctx context.Context) *AccountService {
	if s == nil {
		return nil
	}
	cp := *s
	cp.db = s.db.WithContext(ctx)
	return &cp
}

func (s *AccountService) Get(id int) (models.User, error) {
	var user models.User
	err := s.db.First(&user, id).Error
	return user, err
}

func (s *AccountService) GetActive(id int) (models.User, error) {
	user, err := s.Get(id)
	if err != nil {
		return models.User{}, err
	}
	if !activeRole(user.Role) {
		return models.User{}, ErrAccountDisabled
	}
	return user, nil
}

func (s *AccountService) Authenticate(username, password string) (models.User, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return models.User{}, ErrInvalidCredentials
	}
	var user models.User
	if err := s.db.Where("username = ?", username).First(&user).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return models.User{}, err
		}
		_ = s.compare(s.dummyHash, []byte(password))
		return models.User{}, ErrInvalidCredentials
	}
	if s.compare([]byte(user.Password), []byte(password)) != nil {
		return models.User{}, ErrInvalidCredentials
	}
	if !activeRole(user.Role) {
		return models.User{}, ErrAccountDisabled
	}
	return user, nil
}

func (s *AccountService) Register(username, password string) (models.User, error) {
	var setting models.Settings
	if err := s.db.First(&setting).Error; err != nil {
		return models.User{}, err
	}
	if !setting.StartRegister {
		return models.User{}, ErrRegistrationDisabled
	}
	username = strings.TrimSpace(username)
	if utf8.RuneCountInString(username) < 3 || utf8.RuneCountInString(username) > 50 {
		return models.User{}, ErrUsernameInvalid
	}
	if err := validatePassword(password); err != nil {
		return models.User{}, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return models.User{}, err
	}
	user := models.User{
		Username:   username,
		Password:   string(hash),
		Role:       models.RoleUser,
		Permission: models.Permission{Codes: []string{}, Buckets: []int{}},
	}
	if err := s.db.Create(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return models.User{}, ErrUsernameConflict
		}
		return models.User{}, err
	}
	return user, nil
}

func (s *AccountService) VerifyPassword(userID int, password string) (models.User, error) {
	user, err := s.GetActive(userID)
	if err != nil {
		return models.User{}, err
	}
	if bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(password)) != nil {
		return models.User{}, ErrCurrentPassword
	}
	return user, nil
}

func (s *AccountService) Update(userID int, currentPassword string, username, password *string, bootstrapCode string, authVersion int64) (models.User, error) {
	if username == nil && password == nil {
		return models.User{}, ErrAccountFieldsRequired
	}
	user, err := s.VerifyPassword(userID, currentPassword)
	if err != nil {
		return models.User{}, err
	}
	if authVersion <= 0 || user.AuthVersion != authVersion {
		return models.User{}, ErrAuthVersion
	}
	if user.PasswordChangeRequired && password == nil {
		return models.User{}, ErrPasswordChangeRequired
	}
	recovering := user.BootstrapCodeHash != nil
	if recovering && !localsecret.Matches(bootstrapCode, *user.BootstrapCodeHash) {
		return models.User{}, ErrInvalidBootstrapCode
	}
	updates := map[string]any{}
	if username != nil {
		if user.Role != models.RoleAdmin {
			return models.User{}, ErrUsernameChangeForbidden
		}
		name := strings.TrimSpace(*username)
		if utf8.RuneCountInString(name) < 3 || utf8.RuneCountInString(name) > 50 {
			return models.User{}, ErrUsernameInvalid
		}
		updates["username"] = name
		updates["username_search"] = models.SearchKey(name)
	}
	if password != nil {
		if err := validatePassword(*password); err != nil {
			return models.User{}, err
		}
		if *password == "123456" || bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(*password)) == nil {
			return models.User{}, ErrPasswordInvalid
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(*password), bcrypt.DefaultCost)
		if err != nil {
			return models.User{}, err
		}
		updates["password"] = string(hash)
		updates["password_change_required"] = false
		updates["bootstrap_code_hash"] = nil
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		var current models.User
		if err := tx.First(&current, userID).Error; err != nil {
			return err
		}
		if current.AuthVersion != authVersion || current.Password != user.Password {
			return ErrAuthVersion
		}
		if password != nil {
			if err := rotatePassword(tx, &current, updates["password"].(string), updates); err != nil {
				return err
			}
			if recovering {
				return tx.Where("user_id = ?", userID).Delete(&models.PasskeyCredential{}).Error
			}
			return nil
		}
		return tx.Model(&current).Updates(updates).Error
	}); err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return models.User{}, ErrUsernameConflict
		}
		return models.User{}, err
	}
	if err := s.db.First(&user, userID).Error; err != nil {
		return models.User{}, err
	}
	if recovering && s.recoveryPath != "" {
		_ = os.Remove(s.recoveryPath)
	}
	return user, nil
}

func activeRole(role int) bool {
	return role == models.RoleAdmin || role == models.RoleUser
}
