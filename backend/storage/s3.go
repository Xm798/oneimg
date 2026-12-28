package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"oneimg/backend/models"
	utilsBuckets "oneimg/backend/utils/buckets"
	"oneimg/backend/utils/s3"
	"oneimg/backend/utils/storageobject"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/google/uuid"
)

type s3Store struct {
	bucketType string
	bucketName string
	endpoint   string
	client     *awss3.Client
}

// NewS3StoreWithClient wraps an existing *awss3.Client as a Store.
func NewS3StoreWithClient(bucketType, bucketName string, client *awss3.Client) Store {
	return &s3Store{
		bucketType: bucketType,
		bucketName: bucketName,
		client:     client,
	}
}

func newS3Store(bucket models.Buckets) (Store, error) {
	var (
		bucketName string
		endpoint   string
	)
	switch bucket.Type {
	case "s3":
		cfg, err := utilsBuckets.ConvertToS3Bucket(bucket.Config)
		if err != nil {
			return nil, err
		}
		bucketName = cfg.S3Bucket
		endpoint = cfg.S3Endpoint
	case "r2":
		cfg, err := utilsBuckets.ConvertToR2Bucket(bucket.Config)
		if err != nil {
			return nil, err
		}
		bucketName = cfg.R2Bucket
		endpoint = cfg.R2Endpoint
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedStorageType, bucket.Type)
	}

	client, err := s3.NewS3Client(models.Settings{}, bucket)
	if err != nil {
		return nil, err
	}
	return &s3Store{
		bucketType: bucket.Type,
		bucketName: bucketName,
		endpoint:   endpoint,
		client:     client,
	}, nil
}

func (s *s3Store) Type() string { return s.bucketType }

func (s *s3Store) Create(ctx context.Context, key string, body io.ReadSeeker, contentType string) error {
	cleanKey, err := validateObjectKey(key)
	if err != nil {
		return err
	}
	input := &awss3.PutObjectInput{
		Bucket:      aws.String(s.bucketName),
		Key:         aws.String(cleanKey),
		Body:        body,
		IfNoneMatch: aws.String("*"),
	}
	if contentType != "" {
		input.ContentType = aws.String(contentType)
	}
	attempts := 0
	_, err = s.client.PutObject(ctx, input, func(o *awss3.Options) {
		o.APIOptions = append(o.APIOptions, countAttempts(&attempts))
	})
	err = s3.ClassifyPutError(err)
	// An earlier attempt may have stored this object and lost the response, in
	// which case the SDK's retry conflicts with our own write.
	if attempts > 1 && errors.Is(err, storageobject.ErrConflict) {
		return storageobject.ErrOutcomeUncertain
	}
	return err
}

func countAttempts(attempts *int) func(*middleware.Stack) error {
	return func(stack *middleware.Stack) error {
		return stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc("CountAttempts",
			func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
				*attempts++
				return next.HandleFinalize(ctx, in)
			}), "Retry", middleware.After)
	}
}

func (s *s3Store) Delete(ctx context.Context, key string) error {
	cleanKey, err := validateObjectKey(key)
	if err != nil {
		return err
	}
	_, err = s.client.DeleteObject(ctx, &awss3.DeleteObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(cleanKey),
	})
	if s3.IsNotFound(err) {
		return storageobject.ErrNotFound
	}
	return err
}

func (s *s3Store) TestConnection(ctx context.Context) (string, error) {
	key := ".oneimg-connection-test/" + uuid.NewString() + ".txt"
	if _, err := s.client.PutObject(ctx, &awss3.PutObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(key),
		Body:   bytes.NewReader([]byte("oneimg storage test")),
	}); err != nil {
		return "", err
	}
	if _, err := s.client.DeleteObject(ctx, &awss3.DeleteObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(key),
	}); err != nil {
		return "", err
	}
	return "object write and delete succeeded", nil
}

func s3ErrorStatus(err error) int {
	status := http.StatusBadGateway
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) {
		switch response.HTTPStatusCode() {
		case http.StatusForbidden, http.StatusNotFound, http.StatusRequestedRangeNotSatisfiable:
			status = response.HTTPStatusCode()
		}
	}
	return status
}

func (s *s3Store) OpenMedia(ctx context.Context, req MediaRequest) (*MediaResult, error) {
	cleanKey, err := validateObjectKey(req.Key)
	if err != nil {
		return nil, err
	}

	meta, err := s.client.HeadObject(ctx, &awss3.HeadObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(cleanKey),
	})
	if err != nil {
		status := s3ErrorStatus(err)
		return &MediaResult{StatusCode: status, ContentLength: -1, Err: failureFor(status, err)}, nil
	}

	size := aws.ToInt64(meta.ContentLength)
	contentType := aws.ToString(meta.ContentType)
	etag := aws.ToString(meta.ETag)
	lastModified := ""
	if meta.LastModified != nil {
		lastModified = meta.LastModified.UTC().Format(http.TimeFormat)
	}

	start, length, partial, err := SingleRange(effectiveRange(req, etag, lastModified), size)
	if err != nil {
		return &MediaResult{
			StatusCode:    http.StatusRequestedRangeNotSatisfiable,
			ContentType:   contentType,
			ContentLength: -1,
			ContentRange:  fmt.Sprintf("bytes */%d", size),
			AcceptRanges:  "bytes",
			ETag:          etag,
			LastModified:  lastModified,
		}, nil
	}
	if req.Method == http.MethodHead {
		return &MediaResult{
			StatusCode:    http.StatusOK,
			ContentType:   contentType,
			ContentLength: size,
			AcceptRanges:  "bytes",
			ETag:          etag,
			LastModified:  lastModified,
		}, nil
	}

	input := &awss3.GetObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(cleanKey),
	}
	if partial {
		input.Range = aws.String(fmt.Sprintf("bytes=%d-%d", start, start+length-1))
	}
	resp, err := s.client.GetObject(ctx, input)
	if err != nil {
		contentRange := ""
		if partial {
			contentRange = fmt.Sprintf("bytes */%d", size)
		}
		status := s3ErrorStatus(err)
		return &MediaResult{
			StatusCode:    status,
			ContentType:   contentType,
			ContentLength: -1,
			ContentRange:  contentRange,
			AcceptRanges:  "bytes",
			ETag:          etag,
			LastModified:  lastModified,
			Err:           failureFor(status, err),
		}, nil
	}

	contentLength := int64(-1)
	if resp.ContentLength != nil {
		contentLength = *resp.ContentLength
	}
	status := http.StatusOK
	contentRange := aws.ToString(resp.ContentRange)
	if contentRange != "" {
		status = http.StatusPartialContent
	}
	return &MediaResult{
		StatusCode:    status,
		ContentType:   contentType,
		ContentLength: contentLength,
		ContentRange:  contentRange,
		AcceptRanges:  "bytes",
		ETag:          etag,
		LastModified:  lastModified,
		Body:          resp.Body,
	}, nil
}

func (s *s3Store) PhysicalIdentity(key string) (string, error) {
	return objectPhysicalIdentity(s.endpoint, s.bucketName, key)
}

func (s *s3Store) Close() error { return nil }
