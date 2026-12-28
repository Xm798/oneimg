package storage

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"strings"
	"syscall"

	"oneimg/backend/utils/storageobject"
	"oneimg/backend/utils/webdav"

	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// FailureCause summarizes a storage error for the server log. It reports only
// codes and fixed phrases, because the text of storage errors can embed request
// URLs, endpoints, account names and messages chosen by the remote server.
func FailureCause(err error) string {
	var parts []string
	var operation *smithy.OperationError
	if errors.As(err, &operation) {
		parts = append(parts, operation.OperationName)
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		parts = append(parts, api.ErrorCode())
	}
	var response *smithyhttp.ResponseError
	var status webdav.StatusError
	var ftpReply *textproto.Error
	switch {
	case errors.As(err, &response) && response.HTTPStatusCode() != 0:
		parts = append(parts, fmt.Sprintf("HTTP %d", response.HTTPStatusCode()))
	case errors.As(err, &status):
		parts = append(parts, status.Error())
	case errors.As(err, &ftpReply):
		parts = append(parts, fmt.Sprintf("FTP %d", ftpReply.Code))
	case api == nil:
		parts = append(parts, transportCause(err))
	}
	return strings.Join(parts, " ")
}

func transportCause(err error) string {
	var (
		dns       *net.DNSError
		timeout   net.Error
		authority x509.UnknownAuthorityError
		hostname  x509.HostnameError
		invalid   x509.CertificateInvalidError
		record    tls.RecordHeaderError
		errno     syscall.Errno
	)
	switch {
	case errors.As(err, &dns):
		return "DNS lookup failed"
	case errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	case errors.As(err, &authority):
		return "TLS certificate signed by unknown authority"
	case errors.As(err, &hostname):
		return "TLS certificate does not match host"
	case errors.As(err, &invalid):
		return "TLS certificate invalid"
	case errors.As(err, &record):
		return "TLS handshake failed"
	case errors.As(err, &errno):
		return errno.Error()
	}
	for _, known := range []error{
		context.Canceled, storageobject.ErrAbsenceUnproven, net.ErrClosed, http.ErrSchemeMismatch, io.ErrUnexpectedEOF, io.EOF,
		storageobject.ErrConflict, storageobject.ErrConditionalUnsupported, storageobject.ErrOutcomeUncertain,
		storageobject.ErrNotFound, storageobject.ErrInvalidPath,
	} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	for next := errors.Unwrap(err); next != nil; next = errors.Unwrap(err) {
		err = next
	}
	return fmt.Sprintf("unclassified %T", err)
}
