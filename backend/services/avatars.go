package services

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"oneimg/backend/models"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/storageobject"

	"gorm.io/gorm"
)

var ErrAvatarNotFound = errors.New("avatar does not exist")

// Only names that the server generates may be joined into a path, whatever the
// database holds.
var avatarFilePattern = regexp.MustCompile(`^[0-9a-f]{32}\.webp$`)

// AvatarService keeps avatars in the data directory rather than in a bucket, so
// they count toward no quota or statistics.
type AvatarService struct {
	db      *gorm.DB
	dir     string
	encoder *images.ImageService
	// mu serialises changes of the avatar column: a concurrent replacement or
	// user deletion would otherwise leave an orphaned file.
	mu *sync.Mutex
}

func NewAvatarService(db *gorm.DB, dir string) *AvatarService {
	return &AvatarService{db: db, dir: dir, encoder: &images.ImageService{}, mu: &sync.Mutex{}}
}

func (s *AvatarService) WithContext(ctx context.Context) *AvatarService {
	if s == nil {
		return nil
	}
	cp := *s
	cp.db = s.db.WithContext(ctx)
	return &cp
}

// AvatarVersion changes with every new avatar and invalidates caches as part of
// the avatar URL. It is empty for a user without an avatar.
func AvatarVersion(user models.User) string {
	if user.Avatar == nil || !avatarFilePattern.MatchString(*user.Avatar) {
		return ""
	}
	return strings.TrimSuffix(*user.Avatar, ".webp")
}

// Set accepts a ctx that already holds the slot from images.AcquireProcessing.
func (s *AvatarService) Set(ctx context.Context, userID int, data []byte) (models.User, error) {
	s = s.WithContext(ctx)
	encoded, err := s.encoder.EncodeAvatar(ctx, data)
	if err != nil {
		return models.User{}, err
	}
	id, err := images.NewObjectID()
	if err != nil {
		return models.User{}, err
	}
	name := id + ".webp"
	if err := s.writeFile(name, encoded); err != nil {
		return models.User{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var user models.User
	if err := s.db.First(&user, userID).Error; err != nil {
		s.removeFile(name)
		return models.User{}, err
	}
	// Copied first: the GORM update overwrites the string behind the pointer.
	previous := ""
	if user.Avatar != nil {
		previous = *user.Avatar
	}
	result := s.db.Model(&user).Update("avatar", name)
	if result.Error == nil && result.RowsAffected == 0 {
		result.Error = gorm.ErrRecordNotFound
	}
	if result.Error != nil {
		s.removeFile(name)
		return models.User{}, result.Error
	}
	if previous != "" {
		s.removeFile(previous)
	}
	user.Avatar = &name
	return user, nil
}

func (s *AvatarService) Remove(userID int) (models.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var user models.User
	if err := s.db.First(&user, userID).Error; err != nil {
		return models.User{}, err
	}
	if user.Avatar == nil {
		return user, nil
	}
	previous := *user.Avatar
	if err := s.db.Model(&user).Update("avatar", nil).Error; err != nil {
		return models.User{}, err
	}
	s.removeFile(previous)
	user.Avatar = nil
	return user, nil
}

// Open returns gorm.ErrRecordNotFound for an unknown user and ErrAvatarNotFound
// for a user without an avatar.
func (s *AvatarService) Open(userID int) (*os.File, string, error) {
	var user models.User
	if err := s.db.Select("id", "avatar").First(&user, userID).Error; err != nil {
		return nil, "", err
	}
	version := AvatarVersion(user)
	if version == "" {
		return nil, "", ErrAvatarNotFound
	}
	file, err := os.Open(filepath.Join(s.dir, *user.Avatar))
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", ErrAvatarNotFound
	}
	return file, version, err
}

func (s *AvatarService) writeFile(name string, data []byte) error {
	return storageobject.WriteNewFile(filepath.Join(s.dir, name), bytes.NewReader(data))
}

func (s *AvatarService) removeFile(name string) {
	if !avatarFilePattern.MatchString(name) {
		return
	}
	if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("删除头像文件失败，需核查孤儿文件 name=%q: %v", name, err)
	}
}
