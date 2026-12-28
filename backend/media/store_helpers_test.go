package media

import (
	"net/http"

	"oneimg/backend/models"
	"oneimg/backend/storage"

	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
)

func proxyLocalFile(c *gin.Context, path, mime string) {
	serveMediaStore(c, storage.NewLocalStore(), 0, path, mime)
}

func proxyS3File(c *gin.Context, key, mime string, _ int64, bucket models.Buckets, client *awss3.Client) {
	name, _ := bucket.Config[bucket.Type+"_bucket"].(string)
	serveMediaStore(c, storage.NewS3StoreWithClient(bucket.Type, name, client), bucket.Id, key, mime)
}

func proxyWebDAVFile(c *gin.Context, path, mime string, _ int64, bucket models.Buckets) {
	store, err := storage.DefaultFactory.Open(bucket)
	if err != nil {
		writeStatus(c, http.StatusInternalServerError, nil)
		return
	}
	defer store.Close()
	serveMediaStore(c, store, bucket.Id, path, mime)
}

func writeWebDAVMediaResponse(c *gin.Context, resp *http.Response, mime string) {
	writeMediaResult(c, "webdav", 0, storage.WebDAVMediaResult(resp, c.Request.Method), mime)
}
