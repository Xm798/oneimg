package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"oneimg/backend/models"
	"oneimg/backend/utils/s3"
	"oneimg/backend/utils/secureconfig"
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
	client     *awss3.Client
}

func NewS3StoreWithClient(bucketType, bucketName string, client *awss3.Client) Store {
	return &s3Store{
		bucketType: bucketType,
		bucketName: bucketName,
		client:     client,
	}
}

func newS3Store(bucket models.Buckets) (Store, error) {
	client, err := s3.NewS3Client(bucket)
	if err != nil {
		return nil, err
	}
	bucketName := secureconfig.GetString(bucket.Config, bucket.Type+"_bucket")
	store := &s3Store{bucketType: bucket.Type, bucketName: bucketName, client: client}
	if bucket.Type == "b2" {
		return &b2Store{store}, nil
	}
	return store, nil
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
	ctx, cancel := context.WithTimeout(ctx, UploadTimeout)
	defer cancel()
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
	if s3.IsNoSuchKey(err) {
		return storageobject.ErrNotFound
	}
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) && response.HTTPStatusCode() == http.StatusNotFound {
		return fmt.Errorf("%w: %w", storageobject.ErrAbsenceUnproven, err)
	}
	return err
}

// Exists reads a byte because the answer to a HEAD request has no error code.
func (s *s3Store) Exists(ctx context.Context, key string) (bool, error) {
	cleanKey, err := validateObjectKey(key)
	if err != nil {
		return false, err
	}
	resp, err := s.client.GetObject(ctx, &awss3.GetObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(cleanKey),
		Range:  aws.String("bytes=0-0"),
	})
	if s3.IsNoSuchKey(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_ = resp.Body.Close()
	return true, nil
}

func (s *s3Store) TestConnection(ctx context.Context) (string, error) {
	return probeObjectStore(ctx, s)
}

func probeObjectStore(ctx context.Context, store Store) (string, error) {
	key := ".oneimg-connection-test/" + uuid.NewString() + ".txt"
	if err := probe(ctx, store, key); err != nil {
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

	input := &awss3.GetObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(cleanKey),
	}
	if req.Method != http.MethodHead && req.ByteRange == "" {
		resp, err := s.client.GetObject(ctx, input)
		if err != nil {
			return s3MediaFailure(err), nil
		}
		return s3MediaBody(s3MediaHeaders(resp.ContentType, resp.ETag, resp.LastModified), resp), nil
	}

	meta, err := s.client.HeadObject(ctx, &awss3.HeadObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(cleanKey),
	})
	if err != nil {
		return s3MediaFailure(err), nil
	}
	size := aws.ToInt64(meta.ContentLength)
	result := s3MediaHeaders(meta.ContentType, meta.ETag, meta.LastModified)

	start, length, partial, err := SingleRange(effectiveRange(req, result.ETag, result.LastModified), size)
	if err != nil {
		result.StatusCode = http.StatusRequestedRangeNotSatisfiable
		result.ContentRange = fmt.Sprintf("bytes */%d", size)
		return result, nil
	}
	if req.Method == http.MethodHead {
		result.ContentLength = size
		return result, nil
	}

	if partial {
		input.Range = aws.String(fmt.Sprintf("bytes=%d-%d", start, start+length-1))
	}
	resp, err := s.client.GetObject(ctx, input)
	if err != nil {
		if partial {
			result.ContentRange = fmt.Sprintf("bytes */%d", size)
		}
		result.StatusCode = s3ErrorStatus(err)
		result.Err = failureFor(result.StatusCode, err)
		return result, nil
	}

	return s3MediaBody(result, resp), nil
}

func s3MediaFailure(err error) *MediaResult {
	status := s3ErrorStatus(err)
	return &MediaResult{StatusCode: status, ContentLength: -1, Err: failureFor(status, err)}
}

func s3MediaHeaders(contentType, etag *string, lastModified *time.Time) *MediaResult {
	result := &MediaResult{
		StatusCode:    http.StatusOK,
		ContentType:   aws.ToString(contentType),
		ContentLength: -1,
		AcceptRanges:  "bytes",
		ETag:          aws.ToString(etag),
	}
	if lastModified != nil {
		result.LastModified = lastModified.UTC().Format(http.TimeFormat)
	}
	return result
}

func s3MediaBody(result *MediaResult, resp *awss3.GetObjectOutput) *MediaResult {
	if resp.ContentLength != nil {
		result.ContentLength = *resp.ContentLength
	}
	result.ContentRange = aws.ToString(resp.ContentRange)
	if result.ContentRange != "" {
		result.StatusCode = http.StatusPartialContent
	}
	result.Body = resp.Body
	return result
}

func (s *s3Store) Close() error { return nil }
