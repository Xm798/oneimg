package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/services"
	"oneimg/backend/utils/storageobject"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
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

func TestHandleStorageErrorStatusAndCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{services.ErrDefaultStorage, http.StatusForbidden, "default_storage_protected"},
		{fmt.Errorf("wrapped: %w", services.ErrStorageInUseAsDefault), http.StatusConflict, "storage_is_upload_default"},
		{fmt.Errorf("%w: %w", services.ErrStorageConnection, context.DeadlineExceeded), http.StatusBadGateway, "storage_connection_failed"},
		{fmt.Errorf("query: %w", context.DeadlineExceeded), http.StatusInternalServerError, "storage_operation_failed"},
		{fmt.Errorf("%w: upstream 500", services.ErrStorageDelete), http.StatusBadGateway, "storage_delete_failed"},
		{fmt.Errorf("%w: %w", services.ErrStorageDelete, services.ErrPurgeInterrupted), http.StatusConflict, "storage_purge_interrupted"},
		{&services.UnresolvableImagesError{Count: 2}, http.StatusConflict, "storage_purge_incomplete"},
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

func TestOnlyStorageDeletionReportsDeleteTimeout(t *testing.T) {
	server, user := setupTestServer(t, 0)
	previous := config.App
	config.App = &config.Config{ConfigSecret: "test-config"}
	t.Cleanup(func() { config.App = previous })
	if err := database.GetDB().DB.Create(&models.Buckets{Id: 2, Name: "remote", Type: "webdav", Config: map[string]any{"webdav_url": "http://127.0.0.1:1"}}).Error; err != nil {
		t.Fatal(err)
	}
	body := `{"name":"other","type":"webdav","config":{"webdav_url":"http://127.0.0.1:1","webdav_user":"u","webdav_pass":"p"}}`
	for _, tc := range []struct {
		name, query, body string
		handler           gin.HandlerFunc
		status            int
		code              string
	}{
		{"delete", "", "", server.deleteStorage, http.StatusGatewayTimeout, "storage_delete_timeout"},
		{"purge", "?purge_objects=true", "", server.deleteStorage, http.StatusGatewayTimeout, "storage_delete_timeout"},
		{"get", "", "", server.getStorage, http.StatusInternalServerError, "storage_operation_failed"},
		{"create", "", body, server.createStorage, http.StatusInternalServerError, "storage_operation_failed"},
		{"update", "", body, server.updateStorage, http.StatusInternalServerError, "storage_operation_failed"},
		{"disable", "", "", server.disableStorage, http.StatusInternalServerError, "storage_operation_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			defer cancel()
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/storage-buckets/2"+tc.query, strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Params = gin.Params{{Key: "id", Value: "2"}}
			setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
			tc.handler(c)
			var problem Problem
			if err := json.Unmarshal(recorder.Body.Bytes(), &problem); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != tc.status || problem.Code != tc.code {
				t.Fatalf("response %d %q, want %d %q", recorder.Code, problem.Code, tc.status, tc.code)
			}
		})
	}
}

func TestPurgeReportsImagesThatItSkipped(t *testing.T) {
	server, user := setupTestServer(t, 0)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer upstream.Close()
	db := database.GetDB().DB
	if err := db.Create(&models.Buckets{Id: 2, Name: "remote", Type: "webdav", Config: map[string]any{"webdav_url": upstream.URL}}).Error; err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"/a.png", "x/../b.png", "/c.png"} {
		if err := db.Create(&models.Image{Url: url, Storage: "webdav", BucketId: 2, UserId: user.ID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	purge := func(query string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodDelete, "/api/v1/storage-buckets/2"+query, nil)
		c.Params = gin.Params{{Key: "id", Value: "2"}}
		setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
		server.deleteStorage(c)
		c.Writer.WriteHeaderNow()
		return recorder
	}

	recorder := purge("?purge_objects=true")
	var problem Problem
	if err := json.Unmarshal(recorder.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusConflict || problem.Code != "storage_purge_incomplete" || problem.Purge == nil || problem.Purge.UnresolvableImages != 1 || !strings.Contains(problem.Detail, "有 1 条记录") {
		t.Fatalf("response %d %s", recorder.Code, recorder.Body.String())
	}
	var kept []string
	if err := db.Model(&models.Image{}).Where("bucket_id = 2").Pluck("url", &kept).Error; err != nil || len(kept) != 1 || kept[0] != "x/../b.png" {
		t.Fatalf("kept images = %v, err = %v", kept, err)
	}
	if recorder := purge(""); recorder.Code != http.StatusNoContent {
		t.Fatalf("deletion that keeps the objects => %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestDeleteStorageRejectsInvalidPurgeObjects(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, raw := range []string{"1", "yes", "TRUE", ""} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodDelete, "/api/v1/storage-buckets/2?purge_objects="+raw, nil)
		c.Params = gin.Params{{Key: "id", Value: "2"}}
		// The zero Server has no services, so validation must reject the request first.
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
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			w.WriteHeader(http.StatusMultiStatus)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer gateway.Close()
	if err := db.Create(&models.Buckets{Id: 3, Name: "gateway", Type: "webdav", Config: map[string]any{"webdav_url": gateway.URL}}).Error; err != nil {
		t.Fatal(err)
	}
	image := models.Image{Url: "/uploads/a.png", FileName: "a.png", MimeType: "image/png", Storage: "s3", BucketId: 2, UserId: user.ID, Width: 1, Height: 1}
	if err := db.Create(&image).Error; err != nil {
		t.Fatal(err)
	}

	uploadForm := func(bucketID string) (string, []byte) {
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
		_ = writer.WriteField("bucket_id", bucketID)
		_ = writer.Close()
		return writer.FormDataContentType(), form.Bytes()
	}
	rejectedType, rejectedForm := uploadForm("2")
	uncertainType, uncertainForm := uploadForm("3")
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
		{"rejected upload", http.MethodPost, rejectedType, rejectedForm, server.uploadImages, 0, http.StatusOK, "file_upload_failed", "PutObject AccessDenied HTTP 403"},
		{"upload with uncertain outcome", http.MethodPost, uncertainType, uncertainForm, server.uploadImages, 0, http.StatusOK, "file_upload_failed", "HTTP 502"},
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

func TestStorageConnectionTestExplainsFailure(t *testing.T) {
	server, user := setupTestServer(t, 0)
	const unsupported = "存储服务器不支持“仅在文件不存在时写入”，无法用于上传"
	for _, tc := range []struct {
		name, storageType string
		put               http.HandlerFunc
		timeout           time.Duration
		status            int
		code, detail      string
		cause             string
	}{
		{"WebDAV ignores the condition", "webdav", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}, time.Minute, http.StatusBadGateway, "storage_connection_failed", unsupported, "storage does not support conditional creation"},
		{"S3 refuses the condition", "s3", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = w.Write([]byte("<Error><Code>NotImplemented</Code></Error>"))
		}, time.Minute, http.StatusBadGateway, "storage_connection_failed", unsupported, "PutObject NotImplemented HTTP 501"},
		{"rejected write", "webdav", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}, time.Minute, http.StatusBadGateway, "storage_connection_failed", "存储连接测试失败", "HTTP 403"},
		{"timeout", "webdav", func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}, 200 * time.Millisecond, http.StatusGatewayTimeout, "storage_connection_timeout", "存储连接测试超时", "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					tc.put(w, r)
				}
			}))
			defer upstream.Close()
			body, err := json.Marshal(map[string]any{"name": "remote", "type": tc.storageType, "config": map[string]any{
				"webdav_url": upstream.URL, "webdav_user": "u", "webdav_pass": "p", "s3_endpoint": upstream.URL, "s3_bucket": "b", "s3_access_key": "ak", "s3_secret_key": "sk",
			}})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
			defer cancel()
			logs := captureLog(t)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/storage-connection-tests", bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
			server.testStorageConnection(c)
			var problem Problem
			if err := json.Unmarshal(recorder.Body.Bytes(), &problem); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != tc.status || problem.Code != tc.code || problem.Detail != tc.detail {
				t.Fatalf("response %d %+v", recorder.Code, problem)
			}
			if logged := logs.String(); strings.Count(logged, "\n") != 1 || !strings.Contains(logged, "code="+tc.code+" err="+tc.cause+"\n") {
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

func TestDeleteImageGivesUpWhenItsObjectsKeepChanging(t *testing.T) {
	t.Chdir(t.TempDir())
	server, user := setupTestServer(t, 0)
	db := database.GetDB().DB
	image := models.Image{Url: "/uploads/0.png", Storage: "default", BucketId: 1, UserId: user.ID}
	if err := db.Create(&image).Error; err != nil {
		t.Fatal(err)
	}
	reads := 0
	if err := db.Callback().Query().After("gorm:query").Register("test:restore", func(tx *gorm.DB) {
		if _, single := tx.Statement.Dest.(*models.Image); !single {
			return
		}
		reads++
		url := fmt.Sprintf("/uploads/%d.png", reads)
		if err := tx.Session(&gorm.Session{NewDB: true}).Exec("UPDATE images SET url = ? WHERE id = ?", url, image.Id).Error; err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodDelete, "/api/v1/images/"+itoa(image.Id), nil)
	c.Params = gin.Params{{Key: "id", Value: itoa(image.Id)}}
	setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
	server.deleteImage(c)
	if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), "concurrent_update_conflict") || reads != 6 {
		t.Fatalf("response %d %s after %d reads, want a conflict after 6", recorder.Code, recorder.Body.String(), reads)
	}
	var kept int64
	if err := db.Model(&models.Image{}).Where("id = ?", image.Id).Count(&kept).Error; err != nil || kept != 1 {
		t.Fatalf("records = %d, err = %v, want the record kept", kept, err)
	}
}

func TestDeleteImageReportsAnUnresolvableLocationAsConflict(t *testing.T) {
	server, user := setupTestServer(t, 0)
	if err := database.GetDB().DB.Create(&models.Buckets{Id: 2, Name: "remote", Type: "webdav", Config: map[string]any{"webdav_url": "http://127.0.0.1:1"}}).Error; err != nil {
		t.Fatal(err)
	}
	image := models.Image{Url: "/uploads/../secret.png", Storage: "webdav", BucketId: 2, UserId: user.ID}
	if err := database.GetDB().DB.Create(&image).Error; err != nil {
		t.Fatal(err)
	}
	logs := captureLog(t)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodDelete, "/api/v1/images/"+itoa(image.Id), nil)
	c.Params = gin.Params{{Key: "id", Value: itoa(image.Id)}}
	setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
	server.deleteImage(c)
	var problem Problem
	if err := json.Unmarshal(recorder.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusConflict || problem.Code != "storage_object_unresolvable" {
		t.Fatalf("response %d %s", recorder.Code, recorder.Body.String())
	}
	if want := fmt.Sprintf("图片 [%d]", image.Id); !strings.Contains(logs.String(), want) {
		t.Fatalf("log = %q, want %q", logs.String(), want)
	}
	if err := database.GetDB().DB.First(&image, image.Id).Error; err != nil {
		t.Fatalf("record: %v, want it kept", err)
	}
}
