package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

	var buf bytes.Buffer
	origOut := log.Writer()
	origFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(origOut)
		log.SetFlags(origFlags)
	})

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

func TestHTTPListImagesPropagatesCanceledContextAndLogs500WithRequestID(t *testing.T) {
	server, user := setupTestServer(t, 0)

	var buf bytes.Buffer
	origOut := log.Writer()
	origFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(origOut)
		log.SetFlags(origFlags)
	})

	// 1. Canceled HTTP request context must abort the DB query in listImages.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/images", nil).WithContext(canceledCtx)
	c.Set(contextRequestID, "req-cancel-test")
	setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
	server.listImages(c)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("canceled listImages status = %d, want 500, body = %s", rec.Code, rec.Body.String())
	}
	logged := buf.String()
	if !strings.Contains(logged, "req-cancel-test") || !strings.Contains(logged, "image_list_failed") || !strings.Contains(logged, "context canceled") {
		t.Fatalf("canceled request log = %q, want request_id + image_list_failed + context canceled", logged)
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
