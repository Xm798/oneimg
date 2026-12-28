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
	gin.SetMode(gin.TestMode)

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

	// PostgreSQL errors must be collapsed to SQLSTATE code only.
	pgSummary := redactError(&pgconn.PgError{Code: "23505", Message: "duplicate value secret-row"})
	if pgSummary != "db(23505)" {
		t.Fatalf("redactError(PgError) = %q, want db(23505)", pgSummary)
	}
	if got := redactError(nil); got != "unknown" {
		t.Fatalf("redactError(nil) = %q, want unknown", got)
	}
}

func TestHTTPListImagesSeparatesClientAbortFromServerFailure(t *testing.T) {
	server, user := setupTestServer(t, 0)

	buf := captureLog(t)

	// 1. Canceled HTTP request context must abort the DB query in listImages.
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

	// 2. End-to-end 500 via RequestIDMiddleware when DB table is missing.
	buf.Reset()
	if err := database.GetDB().DB.Migrator().DropTable(&models.Image{}); err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	engine.Use(RequestIDMiddleware())
	engine.GET("/api/v1/images", func(c *gin.Context) {
		setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
		server.listImages(c)
	})

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/images", nil)
	req2.Header.Set("X-Request-ID", "req-500-test")
	engine.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusInternalServerError {
		t.Fatalf("dropped-table listImages status = %d, want 500, body = %s", rec2.Code, rec2.Body.String())
	}
	logged2 := buf.String()
	if !strings.Contains(logged2, "req-500-test") || !strings.Contains(logged2, "image_list_failed") {
		t.Fatalf("500 log = %q, want req-500-test and image_list_failed", logged2)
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
