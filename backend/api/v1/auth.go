package v1

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"oneimg/backend/middlewares/sessionstore"
	"oneimg/backend/models"
	"oneimg/backend/services"

	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
	gsessions "github.com/gorilla/sessions"
	"gorm.io/gorm"
)

type userDTO struct {
	ID                            int           `json:"id"`
	Username                      string        `json:"username"`
	AvatarURL                     *string       `json:"avatar_url"`
	Role                          int           `json:"role"`
	Permission                    permissionDTO `json:"permission"`
	CreatedAt                     time.Time     `json:"created_at"`
	UpdatedAt                     time.Time     `json:"updated_at"`
	PasswordChangeRequired        bool          `json:"password_change_required"`
	BootstrapVerificationRequired bool          `json:"bootstrap_verification_required"`
}

type permissionDTO struct {
	Codes     []string `json:"codes"`
	BucketIDs []int    `json:"bucket_ids"`
}

func toUserDTO(user models.User) userDTO {
	var avatarURL *string
	if version := services.AvatarVersion(user); version != "" {
		value := "/api/v1/users/" + itoa(user.ID) + "/avatar?v=" + version
		avatarURL = &value
	}
	return userDTO{
		ID: user.ID, Username: user.Username, AvatarURL: avatarURL, Role: user.Role,
		Permission: permissionDTO{Codes: user.Permission.Codes, BucketIDs: user.Permission.Buckets},
		CreatedAt:  user.CreatedAt.UTC(), UpdatedAt: user.UpdatedAt.UTC(),
		PasswordChangeRequired: user.PasswordChangeRequired, BootstrapVerificationRequired: user.BootstrapCodeHash != nil,
	}
}

func (s *Server) publicConfig(c *gin.Context) {
	setting, err := s.svc(c).Settings.Get()
	if err != nil {
		writeInternalProblem(c, "settings_unavailable", "无法读取公开配置", err)
		return
	}
	writeData(c, http.StatusOK, gin.H{
		"registration_enabled": setting.StartRegister,
		"passkey_available":    passkeysAvailable(),
		"site": gin.H{
			"title":           setting.SEOTitle,
			"description":     setting.SEODescription,
			"keywords":        setting.SEOKeywords,
			"icp":             setting.SEOICP,
			"public_security": setting.PublicSecurity,
			"icon":            setting.SEOicon,
		},
	}, nil)
}

func (s *Server) randomImagesPlaceholder(c *gin.Context) {
	writeProblem(c, http.StatusNotImplemented, "random_images_not_implemented", "随机图片能力将在后续版本实现")
}

func (s *Server) login(c *gin.Context) {
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !bindJSON(c, &input) {
		return
	}
	if input.Username == "" || input.Password == "" {
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", "用户名和密码不能为空")
		return
	}
	// The parsed body can be 1 MiB; release it before the request may be parked.
	c.Request.Body = http.NoBody
	account := loginDelayKey(input.Username)
	if err := s.loginDelay.wait(c.Request.Context(), account); err != nil {
		writeInternalProblem(c, "login_wait_failed", "登录请求已中断", err)
		return
	}
	user, err := s.svc(c).Accounts.Authenticate(input.Username, input.Password)
	if errors.Is(err, services.ErrInvalidCredentials) {
		s.loginDelay.recordFailure(account)
		writeProblem(c, http.StatusUnauthorized, "invalid_credentials", "用户名或密码错误")
		return
	}
	if errors.Is(err, services.ErrAccountDisabled) {
		writeProblem(c, http.StatusForbidden, "invalid_account_role", "账户角色无效")
		return
	}
	if err != nil {
		writeInternalProblem(c, "account_read_failed", "无法读取账户", err)
		return
	}
	if err := s.establishSession(c, &user); err != nil {
		writeInternalProblem(c, "session_save_failed", "无法保存登录会话", err)
		return
	}
	if err := s.issueCSRFCookie(c); err != nil {
		writeInternalProblem(c, "csrf_token_failed", "无法初始化安全会话", err)
		return
	}
	writeData(c, http.StatusOK, toUserDTO(user), nil)
}

func (s *Server) register(c *gin.Context) {
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !bindJSON(c, &input) {
		return
	}
	user, err := s.svc(c).Accounts.Register(input.Username, input.Password)
	switch {
	case errors.Is(err, services.ErrRegistrationDisabled):
		writeProblem(c, http.StatusForbidden, "registration_disabled", "当前未开放注册")
		return
	case errors.Is(err, services.ErrUsernameInvalid):
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", "用户名长度必须为 3-50 个字符")
		return
	case errors.Is(err, services.ErrPasswordInvalid):
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", "密码长度必须为 6-72 个字节")
		return
	case errors.Is(err, services.ErrUsernameConflict):
		writeProblem(c, http.StatusConflict, "username_conflict", "用户名已存在")
		return
	case err != nil:
		writeInternalProblem(c, "account_create_failed", "无法创建账户", err)
		return
	}
	c.Header("Location", "/api/v1/users/"+itoa(user.ID))
	writeData(c, http.StatusCreated, toUserDTO(user), nil)
}

func (s *Server) logout(c *gin.Context) {
	session := sessions.Default(c)
	session.Clear()
	session.Options(sessions.Options{MaxAge: -1, Path: "/", HttpOnly: true, Secure: strings.HasPrefix(strings.ToLower(s.services.Config.AppURL), "https://"), SameSite: http.SameSiteStrictMode})
	if err := session.Save(); err != nil {
		writeInternalProblem(c, "session_clear_failed", "无法退出登录", err)
		return
	}
	c.SetSameSite(http.SameSiteStrictMode)
	c.SetCookie(csrfCookieName, "", -1, "/", "", strings.HasPrefix(strings.ToLower(s.services.Config.AppURL), "https://"), false)
	writeNoContent(c)
}

func (s *Server) me(c *gin.Context) {
	user, err := currentUser(c)
	if err != nil {
		writeProblem(c, http.StatusUnauthorized, "authentication_required", "请先登录")
		return
	}
	if principal, _ := principalFrom(c); principal != nil && principal.IsSession() {
		if _, err := c.Cookie(csrfCookieName); err != nil {
			_ = s.issueCSRFCookie(c)
		}
	}
	writeData(c, http.StatusOK, toUserDTO(*user), nil)
}

func (s *Server) updateMe(c *gin.Context) {
	principal, _ := principalFrom(c)
	if principal == nil || !principal.IsSession() {
		writeProblem(c, http.StatusForbidden, "session_required", "账户凭据只能通过浏览器会话修改")
		return
	}
	var input struct {
		CurrentPassword string  `json:"current_password"`
		Username        *string `json:"username"`
		Password        *string `json:"password"`
		BootstrapCode   string  `json:"bootstrap_code"`
	}
	if !bindJSON(c, &input) {
		return
	}
	updated, err := s.svc(c).Accounts.Update(principal.User.ID, input.CurrentPassword, input.Username, input.Password, input.BootstrapCode, principal.User.AuthVersion)
	switch {
	case errors.Is(err, services.ErrAuthVersion):
		writeProblem(c, http.StatusUnauthorized, "invalid_session", "登录会话已失效")
		return
	case errors.Is(err, services.ErrPasswordChangeRequired):
		writeProblem(c, http.StatusForbidden, "password_change_required", "受限账户必须修改密码")
		return
	case errors.Is(err, services.ErrInvalidBootstrapCode):
		writeProblem(c, http.StatusForbidden, "invalid_bootstrap_code", "本地一次性校验码无效")
		return
	case errors.Is(err, services.ErrAccountFieldsRequired):
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", "至少需要修改一个字段")
		return
	case errors.Is(err, services.ErrCurrentPassword):
		writeProblem(c, http.StatusUnauthorized, "current_password_invalid", "当前密码错误")
		return
	case errors.Is(err, services.ErrUsernameChangeForbidden):
		writeProblem(c, http.StatusForbidden, "username_change_forbidden", "普通用户不能修改用户名")
		return
	case errors.Is(err, services.ErrUsernameInvalid):
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", "用户名长度必须为 3-50 个字符")
		return
	case errors.Is(err, services.ErrPasswordInvalid):
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", "新密码无效：长度必须为 6-72 个字节，不能是 123456，也不能和当前密码相同")
		return
	case errors.Is(err, services.ErrUsernameConflict):
		writeProblem(c, http.StatusConflict, "username_conflict", "用户名已存在")
		return
	case errors.Is(err, gorm.ErrRecordNotFound):
		writeProblem(c, http.StatusNotFound, "user_not_found", "用户不存在")
		return
	case err != nil:
		writeInternalProblem(c, "account_update_failed", "无法更新账户", err)
		return
	}
	session := sessions.Default(c)
	session.Clear()
	session.Options(sessions.Options{MaxAge: -1, Path: "/", HttpOnly: true, Secure: strings.HasPrefix(strings.ToLower(s.services.Config.AppURL), "https://"), SameSite: http.SameSiteStrictMode})
	_ = session.Save()
	c.SetSameSite(http.SameSiteStrictMode)
	c.SetCookie(csrfCookieName, "", -1, "/", "", strings.HasPrefix(strings.ToLower(s.services.Config.AppURL), "https://"), false)
	writeData(c, http.StatusOK, gin.H{"user": toUserDTO(updated), "reauthentication_required": true}, nil)
}

// gorillaBacked is implemented by gin-contrib's session; its Session method is not on the public interface.
type gorillaBacked interface{ Session() *gsessions.Session }

func sessionStore(c *gin.Context) (*gsessions.Session, *sessionstore.Store) {
	gs := sessions.Default(c).(gorillaBacked).Session()
	return gs, gs.Store().(*sessionstore.Store)
}

// establishSession issues a fresh session ID, so only IDs created at authentication carry a login.
func (s *Server) establishSession(c *gin.Context, user *models.User) error {
	gs, store := sessionStore(c)
	store.Regenerate(gs)
	session := sessions.Default(c)
	session.Set("user_id", user.ID)
	session.Set("user_role", user.Role)
	session.Set("username", user.Username)
	session.Set("logged_in", true)
	session.Set("auth_version", user.AuthVersion)
	session.Options(sessions.Options{MaxAge: 24 * 60 * 60, HttpOnly: true,
		Secure:   strings.HasPrefix(strings.ToLower(s.services.Config.AppURL), "https://"),
		SameSite: http.SameSiteStrictMode, Path: "/"})
	return session.Save()
}
