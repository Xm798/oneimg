package v1

import (
	"net/http"
	"strconv"
	"strings"

	"oneimg/backend/models"
	"oneimg/backend/utils/passkeys"

	"github.com/gin-gonic/gin"
)

func itoa(value int) string { return strconv.Itoa(value) }

func passkeysAvailable() bool { return passkeys.Available() }

func parsePositiveID(c *gin.Context, name string) (int, bool) {
	value, err := strconv.Atoi(c.Param(name))
	if err != nil || value <= 0 {
		writeProblem(c, http.StatusBadRequest, "invalid_id", name+" 必须是正整数")
		return 0, false
	}
	return value, true
}

func parsePositiveQuery(c *gin.Context, name string, fallback, maximum int) (int, bool) {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return fallback, true
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 || (maximum > 0 && value > maximum) {
		writeProblem(c, http.StatusUnprocessableEntity, "invalid_query_parameter", name+" 参数无效", FieldProblem{Field: name, Code: "invalid", Message: name + " 参数无效"})
		return 0, false
	}
	return value, true
}

func parsePage(c *gin.Context) (page, pageSize int, ok bool) {
	if page, ok = parsePositiveQuery(c, "page", 1, 0); !ok {
		return 0, 0, false
	}
	pageSize, ok = parsePositiveQuery(c, "page_size", 20, 100)
	return page, pageSize, ok
}

func paginationMeta(page, pageSize int, total int64) *Meta {
	totalPages := (total + int64(pageSize) - 1) / int64(pageSize)
	return &Meta{Pagination: &Pagination{Page: page, PageSize: pageSize, Total: total, TotalPages: totalPages}}
}

func parseSort(c *gin.Context, fields map[string]bool, fallback string) (sort, order string, ok bool) {
	sort = c.DefaultQuery("sort", fallback)
	if !fields[sort] {
		writeProblem(c, http.StatusUnprocessableEntity, "invalid_query_parameter", "sort 参数无效")
		return "", "", false
	}
	order = strings.ToLower(c.DefaultQuery("order", "desc"))
	if order != "asc" && order != "desc" {
		writeProblem(c, http.StatusUnprocessableEntity, "invalid_query_parameter", "order 只能是 asc 或 desc")
		return "", "", false
	}
	return sort, order, true
}

// parseOptionalID returns nil when the parameter is absent; a present but empty
// value is rejected.
func parseOptionalID(c *gin.Context, name string) (*int, bool) {
	raw, exists := c.GetQuery(name)
	if !exists {
		return nil, true
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		writeProblem(c, http.StatusUnprocessableEntity, "invalid_query_parameter", name+" 必须是正整数")
		return nil, false
	}
	return &value, true
}

// parseOptionalRole returns nil when the parameter is absent; a present but
// empty value is rejected.
func parseOptionalRole(c *gin.Context, name string) (*int, bool) {
	raw, exists := c.GetQuery(name)
	if !exists {
		return nil, true
	}
	value, err := strconv.Atoi(raw)
	if err != nil || (value != models.RoleAdmin && value != models.RoleUser) {
		writeProblem(c, http.StatusUnprocessableEntity, "invalid_query_parameter", name+" 参数无效")
		return nil, false
	}
	return &value, true
}

// mapSlice never returns nil, so an empty list is encoded as [] rather than null.
func mapSlice[T, U any](items []T, convert func(T) U) []U {
	result := make([]U, 0, len(items))
	for _, item := range items {
		result = append(result, convert(item))
	}
	return result
}

func parseCSVPositiveInts(c *gin.Context, name string) ([]int, bool) {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return []int{}, true
	}
	result := make([]int, 0)
	seen := map[int]struct{}{}
	for _, part := range strings.Split(raw, ",") {
		value, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || value <= 0 {
			writeProblem(c, http.StatusUnprocessableEntity, "invalid_query_parameter", name+" 只能包含正整数 ID", FieldProblem{Field: name, Code: "invalid", Message: "只能包含正整数 ID"})
			return nil, false
		}
		if _, exists := seen[value]; !exists {
			seen[value] = struct{}{}
			result = append(result, value)
		}
	}
	return result, true
}
