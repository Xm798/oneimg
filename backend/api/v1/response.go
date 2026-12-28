package v1

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"

	"oneimg/backend/database"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

type responseEnvelope struct {
	Data any   `json:"data"`
	Meta *Meta `json:"meta,omitempty"`
}

type Meta struct {
	Pagination *Pagination `json:"pagination,omitempty"`
}

type Pagination struct {
	Page       int   `json:"page"`
	PageSize   int   `json:"page_size"`
	Total      int64 `json:"total"`
	TotalPages int64 `json:"total_pages"`
}

type FieldProblem struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type Problem struct {
	Type      string         `json:"type"`
	Title     string         `json:"title"`
	Status    int            `json:"status"`
	Detail    string         `json:"detail"`
	Code      string         `json:"code"`
	Instance  string         `json:"instance"`
	RequestID string         `json:"request_id"`
	Errors    []FieldProblem `json:"errors,omitempty"`
}

func writeData(c *gin.Context, status int, data any, meta *Meta) {
	c.JSON(status, responseEnvelope{Data: data, Meta: meta})
}

func writeNoContent(c *gin.Context) {
	c.Status(http.StatusNoContent)
}

func writeProblem(c *gin.Context, status int, code, detail string, fields ...FieldProblem) {
	title := http.StatusText(status)
	if title == "" {
		title = "Request failed"
	}
	c.Header("Content-Type", "application/problem+json")
	c.JSON(status, Problem{
		Type:      fmt.Sprintf("urn:oneimg:problem:%s", code),
		Title:     title,
		Status:    status,
		Detail:    detail,
		Code:      code,
		Instance:  c.Request.URL.Path,
		RequestID: RequestID(c),
		Errors:    fields,
	})
}

func writeInternalProblem(c *gin.Context, code, detail string, err error) {
	method := ""
	path := ""
	if c.Request != nil {
		method = c.Request.Method
		if c.Request.URL != nil {
			path = sanitizeLogField(c.Request.URL.Path)
		}
	}
	log.Printf("internal error request_id=%s method=%s path=%s code=%s err=%s",
		sanitizeLogField(RequestID(c)), method, path, code, redactError(err))
	writeProblem(c, http.StatusInternalServerError, code, detail)
}

var (
	patPattern       = regexp.MustCompile(`oneimg_pat_[A-Za-z0-9_-]+`)
	encSecretPattern = regexp.MustCompile(`enc:v1:[A-Za-z0-9+/=_-]+`)
	bearerPattern    = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]+`)
	postgresPattern  = regexp.MustCompile(`(?i)\bpostgres(?:ql)?://[^\s'"\)]+`)
	urlCredsPattern  = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s@'"\)]+:[^\s@'"\)]+@[^\s'"\)]+`)
	kvSecretPattern  = regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|token|access_key|secret_key|authorization)\s*([=:])\s*(?:"[^"]*"|'[^']*'|[^\s,;}\]]+)`)
)

func sanitizeLogField(value string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, value)
}

func redactError(err error) string {
	if err == nil {
		return "unknown"
	}
	if errors.Is(err, context.Canceled) {
		return "context canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "context deadline exceeded"
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Sprintf("db(%s)", database.ErrorCode(err))
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return "db(duplicate_key)"
	}
	return redactSensitiveText(err.Error())
}

func redactSensitiveText(text string) string {
	text = sanitizeLogField(text)
	text = patPattern.ReplaceAllString(text, "[REDACTED_PAT]")
	text = encSecretPattern.ReplaceAllString(text, "[REDACTED_SECRET]")
	text = bearerPattern.ReplaceAllString(text, "Bearer [REDACTED]")
	text = postgresPattern.ReplaceAllString(text, "[REDACTED_DSN]")
	text = urlCredsPattern.ReplaceAllString(text, "[REDACTED_URL]")
	text = kvSecretPattern.ReplaceAllString(text, "$1$2[REDACTED]")
	runes := []rune(text)
	if len(runes) > 256 {
		text = string(runes[:256]) + "..."
	}
	return text
}

func RequestID(c *gin.Context) string {
	value, _ := c.Get(contextRequestID)
	id, _ := value.(string)
	return id
}
