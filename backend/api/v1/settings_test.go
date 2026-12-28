package v1

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"oneimg/backend/models"
	"oneimg/backend/services"

	"github.com/gin-gonic/gin"
)

func TestEverySettingBelongsToOneGroup(t *testing.T) {
	owner := map[string]string{}
	for _, group := range settingGroups {
		for _, key := range group.keys {
			if other, ok := owner[key]; ok {
				t.Errorf("%s is in both %s and %s", key, other, group.name)
			}
			owner[key] = group.name
		}
	}
	all := settingsMap(models.Settings{})
	for key := range all {
		if owner[key] == "" {
			t.Errorf("%s has no group, so GET and PATCH /settings omit it", key)
		}
	}
	for key := range owner {
		if _, ok := all[key]; !ok {
			t.Errorf("%s has no value", key)
		}
	}
}

// TestEverySettingWriteNeedsItsGroupPermission sends each patch field on its own
// and together with a field the user may change.
func TestEverySettingWriteNeedsItsGroupPermission(t *testing.T) {
	groupOf := map[string]settingGroup{}
	for _, group := range settingGroups {
		if group.permission != "setting:"+group.name || models.ValidatePermissionCodes([]string{group.permission}) != nil {
			t.Fatalf("group %s has permission %s", group.name, group.permission)
		}
		for _, key := range group.keys {
			groupOf[key] = group
		}
	}
	patch := func(server *Server, codes []string, fields map[string]any) *httptest.ResponseRecorder {
		body, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPatch, "/api/v1/settings", strings.NewReader(string(body)))
		c.Request.Header.Set("Content-Type", "application/json")
		user := models.User{ID: 2, Role: models.RoleAdmin, Permission: models.Permission{Codes: codes}}
		setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
		server.patchSettings(c)
		return recorder
	}
	server, _ := setupTestServer(t, 0)

	fields := reflect.TypeFor[services.SettingsPatch]()
	if fields.NumField() != len(groupOf) {
		t.Fatalf("%d patch fields, %d grouped settings", fields.NumField(), len(groupOf))
	}
	for i := range fields.NumField() {
		field := fields.Field(i)
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		group, ok := groupOf[name]
		if !ok || options != "omitempty" || field.Type.Kind() != reflect.Pointer {
			t.Errorf("%s: tag %q, type %s, group %q", field.Name, field.Tag.Get("json"), field.Type, group.name)
			continue
		}
		zero := reflect.Zero(field.Type.Elem()).Interface()
		var others []string
		for _, other := range settingGroups {
			if other.name != group.name {
				others = append(others, other.permission)
			}
		}
		allowed := map[string]any{"thumbnail": true}
		if group.name == "image" {
			allowed = map[string]any{"registration_enabled": false}
		}
		if got := patch(server, others, map[string]any{name: zero}); got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), group.name) {
			t.Errorf("%s alone without %s: %d %s", name, group.permission, got.Code, got.Body.String())
		}
		allowed[name] = zero
		if got := patch(server, others, allowed); got.Code != http.StatusForbidden {
			t.Errorf("%s with an allowed field, without %s: %d %s", name, group.permission, got.Code, got.Body.String())
		}
		if got := patch(server, []string{group.permission}, map[string]any{name: zero}); got.Code != http.StatusOK && got.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s with %s: %d %s", name, group.permission, got.Code, got.Body.String())
		}
	}
	if got := patch(server, []string{"setting:seo"}, map[string]any{"seo_title": nil}); got.Code != http.StatusUnprocessableEntity {
		t.Errorf("null field: %d %s", got.Code, got.Body.String())
	}
	if got := patch(server, []string{"setting:seo"}, map[string]any{"unknown": true}); got.Code != http.StatusBadRequest {
		t.Errorf("unknown field: %d %s", got.Code, got.Body.String())
	}
}
