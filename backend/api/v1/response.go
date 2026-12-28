package v1

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"

	"oneimg/backend/database"
	"oneimg/backend/storage"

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
	Purge     *PurgeProgress `json:"purge,omitempty"`
}

type PurgeProgress struct {
	UnresolvableImages int64 `json:"unresolvable_images"`
}

func writeData(c *gin.Context, status int, data any, meta *Meta) {
	c.JSON(status, responseEnvelope{Data: data, Meta: meta})
}

func writeNoContent(c *gin.Context) {
	c.Status(http.StatusNoContent)
}

func writeProblem(c *gin.Context, status int, code, detail string, fields ...FieldProblem) {
	sendProblem(c, Problem{Status: status, Code: code, Detail: detail, Errors: fields})
}

// sendProblem fills in the members that follow from the status, the code and the request.
func sendProblem(c *gin.Context, problem Problem) {
	if problem.Status >= http.StatusInternalServerError && clientGone(c) {
		c.AbortWithStatus(statusClientClosedRequest)
		return
	}
	problem.Type = "urn:oneimg:problem:" + problem.Code
	problem.Title = http.StatusText(problem.Status)
	if problem.Title == "" {
		problem.Title = "Request failed"
	}
	problem.Instance = c.Request.URL.Path
	problem.RequestID = RequestID(c)
	c.Header("Content-Type", "application/problem+json")
	c.JSON(problem.Status, problem)
}

// statusClientClosedRequest is recorded in access logs when the client went
// away, so an aborted request is not mistaken for a server or upstream failure.
const statusClientClosedRequest = 499

func clientGone(c *gin.Context) bool {
	return c.Request != nil && errors.Is(c.Request.Context().Err(), context.Canceled)
}

// causedByCancel includes sql.ErrTxDone: database/sql rolls a transaction back
// when its context ends and may report only that.
func causedByCancel(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, sql.ErrTxDone)
}

func writeInternalProblem(c *gin.Context, code, detail string, err error) {
	logFailure(c, "internal error", code, err, redactError)
	writeProblem(c, http.StatusInternalServerError, code, detail)
}

func writeStorageFailure(c *gin.Context, code, detail string, err error) {
	logStorageFailure(c, code, err)
	writeProblem(c, http.StatusBadGateway, code, detail)
}

func logStorageFailure(c *gin.Context, code string, err error) {
	logFailure(c, "storage error", code, err, storage.FailureCause)
}

// logFailure skips errors that only report the client's own disconnect.
func logFailure(c *gin.Context, kind, code string, err error, describe func(error) string) {
	if clientGone(c) && causedByCancel(err) {
		return
	}
	method := ""
	path := ""
	if c.Request != nil {
		method = c.Request.Method
		if c.Request.URL != nil {
			path = sanitizeLogField(c.Request.URL.Path)
		}
	}
	log.Printf("%s request_id=%s method=%s path=%s code=%s err=%s",
		kind, sanitizeLogField(RequestID(c)), method, path, code, describe(err))
}

const (
	// secretKey matches names that end in a secret word, whatever their prefix:
	// s3_secret_key, X-Amz-Security-Token, accessKeyId, password_hash.
	secretKey = `[\w.-]*(?:password|passwd|passphrase|pwd|secret|token|authorization|(?:access|secret|private|api|encryption)[_-]?key(?:[_-]?id)?|(?:bootstrap|recovery)[_-]?code)(?:[_-]?hash)?`
	// ambiguousKey matches words that also introduce ordinary messages, such as
	// "invalid signature: ...", so a bare word needs "=" or quotes around it.
	ambiguousKey = `(?:[\w.-]*[_-](?:pass|credential|signature)\\*["']?\s*[=:]|\b(?:pass|credential|signature)(?:\\*["']\s*:|\s*=))`
	// secretValue covers quoted strings, including truncated ones and JSON inside
	// a %q string, values in a dumped http.Header, and credentials that follow an
	// authentication scheme.
	secretValue = `(?:"(?:[^"\\]|\\.)*"?|'(?:[^'\\]|\\.)*'?|\\"(?:[^"\\]|\\\\(?:\\.|[^\\]))*(?:\\")?|(?:\[?(?:basic|bearer|negotiate|token|apikey|aws4-hmac-sha256)\s+)?(?:\[REDACTED\w*\]|[^\s,;}\]])+)`
)

var (
	patPattern       = regexp.MustCompile(`oneimg_pat_[A-Za-z0-9_-]+`)
	encSecretPattern = regexp.MustCompile(`enc:v1:[A-Za-z0-9+/=_-]+`)
	bearerPattern    = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]+`)
	postgresPattern  = regexp.MustCompile(`(?i)\bpostgres(?:ql)?://[^\s'"\)]+`)
	urlCredsPattern  = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s@'"\)]+:[^\s@'"\)]+@[^\s'"\)]+`)
	kvSecretPattern  = regexp.MustCompile(`(?i)(` + secretKey + `\\*["']?\s*[=:]\s*|` + ambiguousKey + `\s*)` + secretValue)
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
	text = kvSecretPattern.ReplaceAllString(text, "$1[REDACTED]")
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
