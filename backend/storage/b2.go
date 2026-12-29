package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"oneimg/backend/utils/s3"
	"oneimg/backend/utils/shutdown"
	"oneimg/backend/utils/storageobject"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// b2RollbackTimeout bounds the removal of a version that lost its name to another writer.
const b2RollbackTimeout = 30 * time.Second

// b2Store adapts s3Store to Backblaze B2, whose S3 API answers If-None-Match with
// 501. B2 keeps every write as a separate version, so a write to a taken name
// leaves the earlier bytes intact and is undone by deleting its own version.
type b2Store struct{ *s3Store }

type b2Version struct {
	id     string
	latest bool
	marker bool
	etag   string
	size   int64
}

func (v b2Version) sameContent(other b2Version) bool {
	return v.etag != "" && v.etag == other.etag && v.size == other.size
}

// versions lists what B2 keeps under exactly key, delete markers included.
func (s *b2Store) versions(ctx context.Context, key string) ([]b2Version, error) {
	var found []b2Version
	pages := awss3.NewListObjectVersionsPaginator(s.client, &awss3.ListObjectVersionsInput{
		Bucket: aws.String(s.bucketName),
		Prefix: aws.String(key),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		// Keys are listed in order and key sorts before every longer key it prefixes.
		passed := false
		for _, item := range page.Versions {
			if aws.ToString(item.Key) != key {
				passed = true
				continue
			}
			found = append(found, b2Version{
				id: aws.ToString(item.VersionId), latest: aws.ToBool(item.IsLatest),
				etag: aws.ToString(item.ETag), size: aws.ToInt64(item.Size),
			})
		}
		for _, item := range page.DeleteMarkers {
			if aws.ToString(item.Key) != key {
				passed = true
				continue
			}
			found = append(found, b2Version{id: aws.ToString(item.VersionId), latest: aws.ToBool(item.IsLatest), marker: true})
		}
		if passed {
			break
		}
	}
	return found, nil
}

func (s *b2Store) deleteVersion(ctx context.Context, key, id string) error {
	_, err := s.client.DeleteObject(ctx, &awss3.DeleteObjectInput{
		Bucket:    aws.String(s.bucketName),
		Key:       aws.String(key),
		VersionId: aws.String(id),
	})
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NoSuchVersion" || apiErr.ErrorCode() == "NoSuchKey") {
		return nil
	}
	return err
}

// Create writes key and then looks for other versions written since the first
// listing. Of two concurrent writers, the later one always sees the earlier one,
// so at most one of them keeps the name.
func (s *b2Store) Create(ctx context.Context, key string, body io.ReadSeeker, contentType string) error {
	cleanKey, err := validateObjectKey(key)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, UploadTimeout)
	defer cancel()

	before, err := s.versions(ctx, cleanKey)
	if err != nil {
		return fmt.Errorf("list object versions: %w", err)
	}
	known := make(map[string]bool, len(before))
	for _, version := range before {
		if version.latest && !version.marker {
			return storageobject.ErrConflict
		}
		known[version.id] = true
	}

	input := &awss3.PutObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(cleanKey),
		Body:   body,
	}
	if contentType != "" {
		input.ContentType = aws.String(contentType)
	}
	attempts := 0
	output, err := s.client.PutObject(ctx, input, func(o *awss3.Options) {
		o.APIOptions = append(o.APIOptions, countAttempts(&attempts))
	})
	if err != nil {
		return s3.ClassifyPutError(err)
	}
	own := aws.ToString(output.VersionId)
	if own == "" || own == "null" {
		// Without versions the write may have replaced another object.
		return fmt.Errorf("%w: %w", storageobject.ErrConditionalUnsupported, storageobject.ErrOutcomeUncertain)
	}

	after, err := s.versions(ctx, cleanKey)
	if err != nil {
		return s.rollback(ctx, cleanKey, own, fmt.Errorf("verify object versions: %w", err))
	}
	var written b2Version
	for _, version := range after {
		if version.id == own {
			written = version
		}
	}
	var repeated []string
	for _, version := range after {
		if version.marker || version.id == own || known[version.id] {
			continue
		}
		if attempts == 1 {
			return s.rollback(ctx, cleanKey, own, storageobject.ErrConflict)
		}
		if !version.sameContent(written) {
			return s.rollback(ctx, cleanKey, own, storageobject.ErrOutcomeUncertain)
		}
		// An earlier attempt stored the object and its response was lost.
		repeated = append(repeated, version.id)
	}
	for _, id := range repeated {
		// The upload stands even if a copy stays: Delete removes it with the object.
		_ = s.deleteVersion(ctx, cleanKey, id)
	}
	return nil
}

// rollback deletes the version that Create wrote and returns cause, or an
// uncertain outcome when that version may still exist.
func (s *b2Store) rollback(ctx context.Context, key, id string, cause error) error {
	ctx, cancel := shutdown.Detach(ctx, b2RollbackTimeout)
	defer cancel()
	if err := s.deleteVersion(ctx, key, id); err != nil {
		return fmt.Errorf("%w: undo write: %w", storageobject.ErrOutcomeUncertain, err)
	}
	return cause
}

// Delete removes every version of key: deleting by name alone only hides the
// object, and B2 keeps charging for hidden versions.
func (s *b2Store) Delete(ctx context.Context, key string) error {
	cleanKey, err := validateObjectKey(key)
	if err != nil {
		return err
	}
	versions, err := s.versions(ctx, cleanKey)
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) && response.HTTPStatusCode() == http.StatusNotFound {
		return fmt.Errorf("%w: %w", storageobject.ErrAbsenceUnproven, err)
	}
	if err != nil {
		return err
	}
	if len(versions) == 0 {
		return storageobject.ErrNotFound
	}
	// The current version goes last, so an interrupted delete does not bring an
	// older version back.
	for _, latest := range []bool{false, true} {
		for _, version := range versions {
			if version.latest != latest {
				continue
			}
			if err := s.deleteVersion(ctx, cleanKey, version.id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *b2Store) TestConnection(ctx context.Context) (string, error) {
	return probeObjectStore(ctx, s)
}
