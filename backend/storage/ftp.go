package storage

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"oneimg/backend/models"
	utilsBuckets "oneimg/backend/utils/buckets"
	"oneimg/backend/utils/ftp"

	"github.com/google/uuid"
)

type ftpStore struct {
	host   string
	port   int
	client *ftp.FTPUtil
}

func newFTPStore(bucket models.Buckets) (Store, error) {
	cfg, err := utilsBuckets.ConvertToFTPBucket(bucket.Config)
	if err != nil {
		return nil, err
	}
	client := ftp.NewFTPUtil(ftp.FTPConfig{
		Host:     cfg.FTPHost,
		Port:     cfg.FTPPort,
		User:     cfg.FTPUser,
		Password: cfg.FTPPass,
		Timeout:  30,
	})
	return &ftpStore{
		host:   cfg.FTPHost,
		port:   cfg.FTPPort,
		client: client,
	}, nil
}

func (s *ftpStore) Type() string { return "ftp" }

func (s *ftpStore) Create(ctx context.Context, key string, body io.ReadSeeker, _ string) error {
	return s.client.UploadCreate(ctx, key, body)
}

func (s *ftpStore) Delete(ctx context.Context, key string) error {
	return s.client.DeleteImageContext(ctx, key)
}

func (s *ftpStore) TestConnection(ctx context.Context) (string, error) {
	testCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer func() {
		cancel()
		s.client.SetContext(context.Background())
	}()
	s.client.SetContext(testCtx)
	testPath := ".oneimg-connection-test-" + uuid.NewString() + ".txt"
	if err := s.client.UploadImage(testPath, []byte("oneimg storage test"), "text/plain"); err != nil {
		return "", err
	}
	if err := s.client.DeleteImageContext(testCtx, testPath); err != nil {
		return "", err
	}
	return "file write and delete succeeded", nil
}

type ftpMediaBody struct {
	r     io.Reader
	close func() error
}

func (b *ftpMediaBody) Read(p []byte) (int, error) { return b.r.Read(p) }
func (b *ftpMediaBody) Close() error               { return b.close() }

func (s *ftpStore) OpenMedia(ctx context.Context, req MediaRequest) (*MediaResult, error) {
	cleanPath, err := ftp.ValidateObjectPath(req.Key)
	if err != nil {
		return nil, err
	}
	s.client.SetContext(ctx)
	conn, err := s.client.GetClient()
	if err != nil {
		return &MediaResult{StatusCode: http.StatusBadGateway, ContentLength: -1}, nil
	}
	stopControl := s.client.WatchControl(ctx)
	size, err := conn.FileSize(cleanPath)
	if err != nil {
		stopControl()
		return &MediaResult{StatusCode: http.StatusBadGateway, ContentLength: -1}, nil
	}

	raw := req.ByteRange
	// No stable validator is available for FTP; an If-Range condition cannot be established.
	if req.IfRange != "" {
		raw = ""
	}
	start, length, partial, err := SingleRange(raw, size)
	if err != nil {
		stopControl()
		return &MediaResult{
			StatusCode:    http.StatusRequestedRangeNotSatisfiable,
			ContentLength: -1,
			ContentRange:  fmt.Sprintf("bytes */%d", size),
		}, nil
	}
	if req.Method == http.MethodHead {
		stopControl()
		return &MediaResult{
			StatusCode:    http.StatusOK,
			ContentLength: size,
		}, nil
	}

	reader, err := conn.RetrFrom(cleanPath, uint64(start))
	if err != nil && partial {
		reader, err = conn.Retr(cleanPath)
		partial = false
		start = 0
		length = size
	}
	stopControl()
	if err != nil {
		return &MediaResult{StatusCode: http.StatusBadGateway, ContentLength: -1}, nil
	}

	// SetDeadline interrupts blocked data reads without racing Response.Close's control commands.
	stop := context.AfterFunc(ctx, func() { _ = reader.SetDeadline(time.Now()) })
	body := &ftpMediaBody{
		r: io.LimitReader(reader, length),
		close: func() error {
			stop()
			return reader.Close()
		},
	}

	status := http.StatusOK
	acceptRanges := ""
	contentRange := ""
	if partial {
		status = http.StatusPartialContent
		acceptRanges = "bytes"
		contentRange = fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, size)
	}
	return &MediaResult{
		StatusCode:    status,
		ContentLength: length,
		ContentRange:  contentRange,
		AcceptRanges:  acceptRanges,
		Body:          body,
	}, nil
}

func (s *ftpStore) PhysicalIdentity(key string) (string, error) {
	return ftpPhysicalIdentity(s.host, s.port, key)
}

func (s *ftpStore) Close() error {
	return s.client.Close()
}
