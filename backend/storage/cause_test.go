package storage

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"strings"
	"testing"

	"oneimg/backend/models"
	"oneimg/backend/utils/storageobject"
	"oneimg/backend/utils/webdav"

	"github.com/aws/smithy-go"
)

func TestFailureCauseOmitsErrorText(t *testing.T) {
	const secret = "s3cr3t"
	signed := "https://user:" + secret + "@storage.example/b/k?X-Amz-Signature=" + secret
	_, parseErr := url.Parse("http://user:" + secret + "/x@storage.example")
	if parseErr == nil || !strings.Contains(parseErr.Error(), secret) {
		t.Fatalf("parse error should embed the URL: %v", parseErr)
	}
	for want, err := range map[string]error{
		"GetObject AccessDenied": &smithy.OperationError{OperationName: "GetObject", Err: &smithy.GenericAPIError{Code: "AccessDenied", Message: signed}},
		"FTP 530":                fmt.Errorf("FTP登录失败: %w", &textproto.Error{Code: 530, Msg: "bad password " + secret}),
		"DNS lookup failed":      &url.Error{Op: "Get", URL: signed, Err: &net.DNSError{Err: "no such host", Name: secret}},
		"HTTP 507":               fmt.Errorf("create %s: %w", signed, errors.Join(storageobject.ErrOutcomeUncertain, webdav.StatusError(507))),
		storageobject.ErrConditionalUnsupported.Error(): errors.Join(storageobject.ErrConditionalUnsupported, storageobject.ErrOutcomeUncertain),
		"timeout":                           &url.Error{Op: "Get", URL: signed, Err: context.DeadlineExceeded},
		"unclassified url.InvalidHostError": &url.Error{Op: "parse", URL: signed, Err: url.InvalidHostError(secret)},
		"unclassified *errors.errorString":  fmt.Errorf("fetch: %w", errors.New(signed)),
	} {
		if got := FailureCause(err); got != want {
			t.Errorf("FailureCause = %q, want %q", got, want)
		}
	}
	if got := FailureCause(parseErr); strings.Contains(got, secret) {
		t.Errorf("FailureCause leaks the URL: %q", got)
	}
}

func TestFailureCauseOfUnreachableStorage(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().(*net.TCPAddr)
	_ = listener.Close()
	endpoint := "http://" + address.String()
	tlsServer := httptest.NewTLSServer(http.NotFoundHandler())
	defer tlsServer.Close()
	webdavBucket := func(endpoint string) models.Buckets {
		return models.Buckets{Type: "webdav", Config: map[string]any{"webdav_url": endpoint}}
	}
	for name, tc := range map[string]struct {
		bucket models.Buckets
		cause  string
	}{
		"s3":        {s3TestBucket(endpoint), "HeadObject connection refused"},
		"webdav":    {webdavBucket(endpoint), "connection refused"},
		"ftp":       {ftpTestBucket("127.0.0.1", address.Port), "connection refused"},
		"untrusted": {webdavBucket(tlsServer.URL), "TLS certificate signed by unknown authority"},
	} {
		t.Run(name, func(t *testing.T) {
			store, err := DefaultFactory.Open(tc.bucket)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			res, _ := fetchMedia(t, store, MediaRequest{Key: contractKey})
			if res.StatusCode != http.StatusBadGateway || res.Err == nil {
				t.Fatalf("got %+v", res)
			}
			if got := FailureCause(res.Err); got != tc.cause {
				t.Fatalf("cause = %q, want %q", got, tc.cause)
			}
		})
	}
}
