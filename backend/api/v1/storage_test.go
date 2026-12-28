package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/services"
	"oneimg/backend/utils/storageobject"

	"github.com/gin-gonic/gin"
)

func TestStorageDTOIncludesExactnessAndOptionalFilesystem(t *testing.T) {
	local := toStorageDTO(services.StorageBucketSummary{
		Bucket:     models.Buckets{Id: 1, Name: "local", Type: "default", Capacity: 0},
		UsageBytes: 12, UsageExact: true,
		Filesystem: &services.FilesystemMetrics{TotalBytes: 100, UsedBytes: 40, AvailableBytes: 55},
	})
	encoded, err := json.Marshal(local)
	if err != nil {
		t.Fatal(err)
	}
	value := string(encoded)
	for _, expected := range []string{`"usage_bytes":12`, `"usage_exact":true`, `"filesystem"`, `"available_bytes":55`} {
		if !strings.Contains(value, expected) {
			t.Fatalf("response %s does not contain %s", value, expected)
		}
	}

	remote := toStorageDTO(services.StorageBucketSummary{
		Bucket:     models.Buckets{Id: 2, Name: "remote", Type: "s3", Capacity: 100},
		UsageBytes: 80, UsageExact: false,
	})
	encoded, err = json.Marshal(remote)
	if err != nil {
		t.Fatal(err)
	}
	value = string(encoded)
	if !strings.Contains(value, `"usage_exact":false`) || strings.Contains(value, `"filesystem"`) {
		t.Fatalf("unexpected remote response: %s", value)
	}
}

func TestHandleStorageErrorMapsDefaultStorageDeletion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{services.ErrDefaultStorage, http.StatusForbidden, "default_storage_protected"},
		{fmt.Errorf("wrapped: %w", services.ErrStorageInUseAsDefault), http.StatusConflict, "storage_is_upload_default"},
		{fmt.Errorf("%w: %w", services.ErrStorageDelete, context.DeadlineExceeded), http.StatusGatewayTimeout, "storage_delete_timeout"},
		{fmt.Errorf("%w: upstream 500", services.ErrStorageDelete), http.StatusBadGateway, "storage_delete_failed"},
		{fmt.Errorf("%w: %w", services.ErrStorageConnection, storageobject.ErrConditionalUnsupported), http.StatusBadGateway, "storage_connection_failed"},
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodDelete, "/api/v1/storage-buckets/2", nil)
		if !handleStorageError(c, tc.err) {
			t.Fatalf("%v was not handled", tc.err)
		}
		var body struct {
			Code   string `json:"code"`
			Detail string `json:"detail"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if recorder.Code != tc.status || body.Code != tc.code || body.Detail == "" {
			t.Fatalf("%v => %d %+v", tc.err, recorder.Code, body)
		}
	}
}

func TestDeleteStorageRejectsInvalidPurgeObjects(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, raw := range []string{"1", "yes", "TRUE", ""} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodDelete, "/api/v1/storage-buckets/2?purge_objects="+raw, nil)
		c.Params = gin.Params{{Key: "id", Value: "2"}}
		// 参数校验先于服务调用，空 Server 不会触达存储。
		(&Server{}).deleteStorage(c)
		if recorder.Code != http.StatusUnprocessableEntity || !strings.Contains(recorder.Body.String(), "invalid_query_parameter") {
			t.Fatalf("purge_objects=%q => %d %s", raw, recorder.Code, recorder.Body.String())
		}
	}
}

func TestStorageFailuresLogTheirCauseOnce(t *testing.T) {
	server, user := setupTestServer(t, 0)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<Error><Code>AccessDenied</Code><Message>private-message</Message></Error>"))
	}))
	defer upstream.Close()
	config := map[string]any{"s3_endpoint": upstream.URL, "s3_bucket": "private-bucket", "s3_access_key": "ak", "s3_secret_key": "sk"}
	db := database.GetDB().DB
	if err := db.Create(&models.Buckets{Id: 2, Name: "remote", Type: "s3", Config: config}).Error; err != nil {
		t.Fatal(err)
	}
	image := models.Image{Url: "/uploads/a.png", FileName: "a.png", MimeType: "image/png", Storage: "s3", BucketId: 2, UserId: user.ID, Width: 1, Height: 1}
	if err := db.Create(&image).Error; err != nil {
		t.Fatal(err)
	}

	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	part, err := writer.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="images"; filename="new.png"`},
		"Content-Type":        {"image/png"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(testPNGBytes(t, 8, 8))
	_ = writer.WriteField("bucket_id", "2")
	_ = writer.Close()
	connection, err := json.Marshal(map[string]any{"name": "remote", "type": "s3", "config": config})
	if err != nil {
		t.Fatal(err)
	}

	logs := captureLog(t)
	for _, tc := range []struct {
		name, method, contentType string
		body                      []byte
		handler                   gin.HandlerFunc
		id                        int
		status                    int
		code, cause               string
	}{
		{"connection test", http.MethodPost, "application/json", connection, server.testStorageConnection, 0, http.StatusBadGateway, "storage_connection_failed", "PutObject AccessDenied HTTP 403"},
		{"upload", http.MethodPost, writer.FormDataContentType(), form.Bytes(), server.uploadImages, 0, http.StatusOK, "file_upload_failed", "PutObject AccessDenied HTTP 403"},
		{"delete image", http.MethodDelete, "", nil, server.deleteImage, image.Id, http.StatusBadGateway, "storage_delete_failed", "DeleteObject AccessDenied HTTP 403"},
		{"purge storage", http.MethodDelete, "", nil, server.deleteStorage, 2, http.StatusBadGateway, "storage_delete_failed", "DeleteObject AccessDenied HTTP 403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(tc.method, "/api/v1/test?purge_objects=true", bytes.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", tc.contentType)
			c.Params = gin.Params{{Key: "id", Value: itoa(tc.id)}}
			setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
			tc.handler(c)
			if recorder.Code != tc.status || !strings.Contains(recorder.Body.String(), tc.code) {
				t.Fatalf("response %d %s", recorder.Code, recorder.Body.String())
			}
			if logged := logs.String(); strings.Count(logged, tc.cause) != 1 || !strings.Contains(logged, "code="+tc.code) || strings.Contains(logged, "private") || strings.Contains(logged, upstream.URL) {
				t.Fatalf("log = %q", logged)
			}
		})
	}
}

func TestStorageConnectionTestReportsNonConnectionErrors(t *testing.T) {
	server, user := setupTestServer(t, 0)
	config := `"config":{"s3_endpoint":"http://127.0.0.1:1","s3_bucket":"b","s3_access_key":"ak","s3_secret_key":"sk"}`
	for _, tc := range []struct {
		name, body string
		before     func()
		status     int
		code       string
	}{
		{"unknown ID", `{"id":99,` + config + `}`, nil, http.StatusNotFound, "storage_not_found"},
		{"capacity out of range", `{"name":"s","type":"s3","capacity_bytes":9223372036854775808,` + config + `}`, nil, http.StatusUnprocessableEntity, "validation_error"},
		{"database failure", `{"id":99,` + config + `}`, func() {
			if err := database.GetDB().DB.Migrator().DropTable(&models.Buckets{}); err != nil {
				t.Fatal(err)
			}
		}, http.StatusInternalServerError, "storage_operation_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.before != nil {
				tc.before()
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/storage-connection-tests", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
			server.testStorageConnection(c)
			if recorder.Code != tc.status || !strings.Contains(recorder.Body.String(), tc.code) {
				t.Fatalf("response %d %s", recorder.Code, recorder.Body.String())
			}
		})
	}
}
