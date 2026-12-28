package v1

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestWriteInternalProblemLogsRequestIDAndRedactsSecrets(t *testing.T) {
	buf := captureLog(t)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/images", nil)
	c.Set(contextRequestID, "req-500-test")

	leakyErr := errors.New(
		"upstream failed pat=oneimg_pat_abc123456789_secretXYZ " +
			"cipher=enc:v1:dGVzdC1jaXBoZXJ0ZXh0 " +
			"dsn=postgres://user:pass@host/db?sslmode=disable " +
			"auth=Bearer super-secret-bearer " +
			"password=my-plain-password",
	)
	writeInternalProblem(c, "image_list_failed", "读取图片列表失败", leakyErr)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var problem Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Code != "image_list_failed" || problem.RequestID != "req-500-test" {
		t.Fatalf("problem = %+v", problem)
	}

	logged := buf.String()
	for _, want := range []string{"req-500-test", "image_list_failed", "GET", "/api/v1/images", "[REDACTED_PAT]", "[REDACTED_SECRET]", "[REDACTED_DSN]"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log %q missing %q", logged, want)
		}
	}
	for _, secret := range []string{
		"oneimg_pat_abc123456789_secretXYZ",
		"enc:v1:dGVzdC1jaXBoZXJ0ZXh0",
		"postgres://user:pass@host/db",
		"user:pass",
		"super-secret-bearer",
		"my-plain-password",
	} {
		if strings.Contains(logged, secret) {
			t.Fatalf("log leaked secret %q: %s", secret, logged)
		}
	}
}

func TestRedactErrorSummarizesKnownErrors(t *testing.T) {
	if got := redactError(&pgconn.PgError{Code: "23505", Message: "duplicate value secret-row"}); got != "db(23505)" {
		t.Errorf("PgError: %q, want only the SQLSTATE", got)
	}
	if got := redactError(nil); got != "unknown" {
		t.Errorf("nil: %q, want unknown", got)
	}
}

func TestRedactSensitiveText(t *testing.T) {
	for _, tt := range []struct{ name, in, want string }{
		{"JSON field", `body {"username":"u","password":"hunter2 x","role":1}`, `body {"username":"u","password":[REDACTED],"role":1}`},
		{"JSON field with an escaped quote", `{"new_password": "hun\"ter2"}`, `{"new_password": [REDACTED]}`},
		{"JSON field cut short", `{"password":"hunter2 x`, `{"password":[REDACTED]`},
		{"JSON inside a quoted string", fmt.Sprintf("%q", `{"password":"hun\"ter2 x","role":1}`), `"{\"password\":[REDACTED],\"role\":1}"`},
		{"JSON credential", `{"signature":"c2ln","id":"a"}`, `{"signature":[REDACTED],"id":"a"}`},
		{"prefixed secret key", "s3_secret_key=hunter2 region=auto", "s3_secret_key=[REDACTED] region=auto"},
		{"prefixed pass", "ftp_pass=hunter2; host=h", "ftp_pass=[REDACTED]; host=h"},
		{"prefixed pass with a colon", "webdav_pass: hunter2", "webdav_pass: [REDACTED]"},
		{"camel case", "accessKeyId=AKIA secretAccessKey=hunter2", "accessKeyId=[REDACTED] secretAccessKey=[REDACTED]"},
		{"password hash", "password_hash=$2a$10$abc", "password_hash=[REDACTED]"},
		{"environment variable", "CONFIG_SECRET='hunter2 x' TZ=UTC", "CONFIG_SECRET=[REDACTED] TZ=UTC"},
		{"signed URL", `Get "https://s3/b?X-Amz-Date=1&X-Amz-Signature=abc": dial tcp: timeout`, `Get "https://s3/b?X-Amz-Date=1&X-Amz-Signature=[REDACTED] dial tcp: timeout`},
		{"signed URL credential", "https://s3/b?X-Amz-Credential=AKIA%2F2026&X-Amz-Expires=60 failed", "https://s3/b?X-Amz-Credential=[REDACTED] failed"},
		{"session token header", "X-Amz-Security-Token: abc failed", "X-Amz-Security-Token: [REDACTED] failed"},
		{"basic authorization", "Authorization: Basic dTpwYXNz failed", "Authorization: [REDACTED] failed"},
		{"bearer authorization", "Authorization: Bearer abc.def failed", "Authorization: [REDACTED] failed"},
		{"proxy authorization", "Proxy-Authorization: basic dTpwYXNz", "Proxy-Authorization: [REDACTED]"},
		{"JSON authorization", `{"Authorization":"Basic dTpwYXNz"}`, `{"Authorization":[REDACTED]}`},
		{"dumped header", "map[Accept:[*/*] Authorization:[Basic dTpwYXNz]]", "map[Accept:[*/*] Authorization:[REDACTED]]]"},
		{"AWS authorization", "Authorization: AWS4-HMAC-SHA256 Credential=AKIA/s3, SignedHeaders=host, Signature=abc", "Authorization: [REDACTED], SignedHeaders=host, Signature=[REDACTED]"},
		{"token inside a secret field", "token=oneimg_pat_abc.def", "token=[REDACTED]"},
	} {
		if got := redactSensitiveText(tt.in); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
	for _, message := range []string{
		"open data/avatars/a.webp: permission denied",
		"UNIQUE constraint failed: users.username",
		"webauthn: invalid signature: key mismatch",
		"cannot find credential: unknown ID",
		"passkey: ceremony expired",
		"second pass: 3 rows, bypass=true, token_id=5, max_tokens=8",
		"duplicate key: images.url",
		"basic authentication is required",
	} {
		if got := redactSensitiveText(message); got != message {
			t.Errorf("ordinary message changed: %q => %q", message, got)
		}
	}
}

func TestListImagesClientAbortIsQuiet499(t *testing.T) {
	server, user := setupTestServer(t, 0)
	buf := captureLog(t)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/images", nil).WithContext(canceledCtx)
	c.Set(contextRequestID, "req-cancel-test")
	setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
	server.listImages(c)

	if status := c.Writer.Status(); status != statusClientClosedRequest || rec.Body.Len() != 0 {
		t.Fatalf("canceled listImages status = %d, want 499 without a body, body = %s", status, rec.Body.String())
	}
	if buf.Len() != 0 {
		t.Fatalf("client abort was logged: %q", buf.String())
	}
}

func TestListImagesDatabaseFailureIsLogged500(t *testing.T) {
	server, user := setupTestServer(t, 0)
	buf := captureLog(t)
	if err := database.GetDB().DB.Migrator().DropTable(&models.Image{}); err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	engine.Use(RequestIDMiddleware())
	engine.GET("/api/v1/images", func(c *gin.Context) {
		setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
		server.listImages(c)
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/images", nil)
	req.Header.Set("X-Request-ID", "req-500-test")
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("dropped-table listImages status = %d, want 500, body = %s", rec.Code, rec.Body.String())
	}
	logged := buf.String()
	if !strings.Contains(logged, "req-500-test") || !strings.Contains(logged, "image_list_failed") {
		t.Fatalf("500 log = %q, want req-500-test and image_list_failed", logged)
	}
}

func TestWriteInternalProblemOnCanceledRequestLogsOnlyUnrelatedErrors(t *testing.T) {
	buf := captureLog(t)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tt := range []struct {
		name   string
		ctx    context.Context
		err    error
		status int
		logged bool
	}{
		{"query aborted by the client", canceled, fmt.Errorf("query: %w", context.Canceled), 499, false},
		{"transaction rolled back by the client's disconnect", canceled, sql.ErrTxDone, 499, false},
		{"real failure while the client left", canceled, errors.New("disk full"), 499, true},
		{"internal cancellation with the client connected", t.Context(), context.Canceled, 500, true},
		{"deadline with the client connected", t.Context(), context.DeadlineExceeded, 500, true},
	} {
		buf.Reset()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequestWithContext(tt.ctx, http.MethodGet, "/api/v1/images", nil)
		writeInternalProblem(c, "image_list_failed", "读取图片列表失败", tt.err)
		if status := c.Writer.Status(); status != tt.status || strings.Contains(buf.String(), "internal error") != tt.logged {
			t.Errorf("%s: status %d, log %q", tt.name, status, buf.String())
		}
	}
}

func TestCanceledRequestReplacesOnlyServerFailures(t *testing.T) {
	buf := captureLog(t)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tt := range []struct {
		name   string
		write  func(*gin.Context)
		status int
		logged bool
	}{
		{"direct 5xx", func(c *gin.Context) {
			writeProblem(c, http.StatusGatewayTimeout, "storage_delete_timeout", "超时")
		}, 499, false},
		{"storage call aborted by the client", func(c *gin.Context) {
			writeStorageFailure(c, "storage_delete_failed", "删除失败", fmt.Errorf("delete: %w", context.Canceled))
		}, 499, false},
		{"storage failure while the client left", func(c *gin.Context) {
			writeStorageFailure(c, "storage_delete_failed", "删除失败", io.ErrUnexpectedEOF)
		}, 499, true},
		{"import aborted by the client", func(c *gin.Context) { writeImportProblem(c, context.Canceled) }, 499, false},
		{"4xx", func(c *gin.Context) { writeProblem(c, http.StatusNotFound, "image_not_found", "不存在") }, 404, false},
	} {
		buf.Reset()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequestWithContext(canceled, http.MethodDelete, "/api/v1/images/1", nil)
		tt.write(c)
		if status := c.Writer.Status(); status != tt.status || (status == 499) != (rec.Body.Len() == 0) || (buf.Len() > 0) != tt.logged {
			t.Errorf("%s: status %d, body %q, log %q", tt.name, status, rec.Body.String(), buf.String())
		}
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	out, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	return &buf
}
