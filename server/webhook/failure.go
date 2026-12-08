package webhook

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
)

// requestFailure is what a request that did not get an answer reports: one
// fixed kind of failure, never the text of the error behind it. That text
// can quote the receiver's URL with its credentials: net/http's *url.Error
// holds the whole URL, query included, a redirect error the raw Location,
// and a custom Client's error anything at all. It has no Unwrap: a caller
// walking the chain finds nothing more. errors.Is still reports the
// context error a cancelled or timed-out request ended with.
type requestFailure struct {
	kind string
	ctx  error // context.Canceled or context.DeadlineExceeded, else nil
}

func (f requestFailure) Error() string { return "webhook: " + f.kind }

func (f requestFailure) Is(target error) bool { return f.ctx != nil && target == f.ctx }

// The kinds of failure a request reports.
const (
	failCancelled  = "request cancelled"
	failTimeout    = "request timed out"
	failRefused    = "connection refused"
	failClosed     = "connection closed"
	failHost       = "host not found"
	failResolve    = "name resolution failed"
	failTLS        = "TLS handshake failed"
	failRedirects  = "too many redirects"
	failAnswerRead = "reading the answer failed"
	failRequest    = "request failed"
)

// requestError names the kind of a request's failure (requestFailure);
// read tells a failure reading the answer from one sending the request.
func requestError(err error, read bool) error {
	switch {
	case errors.Is(err, context.Canceled):
		return requestFailure{kind: failCancelled, ctx: context.Canceled}
	case errors.Is(err, context.DeadlineExceeded):
		return requestFailure{kind: failTimeout, ctx: context.DeadlineExceeded}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return requestFailure{kind: failTimeout}
	}
	if read {
		return requestFailure{kind: failAnswerRead}
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return requestFailure{kind: failRefused}
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return requestFailure{kind: failClosed}
	case errors.Is(err, errTooManyRedirects):
		return requestFailure{kind: failRedirects}
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		if dns.IsNotFound {
			return requestFailure{kind: failHost}
		}
		return requestFailure{kind: failResolve}
	}
	if isTLSFailure(err) {
		return requestFailure{kind: failTLS}
	}
	return requestFailure{kind: failRequest}
}

// isTLSFailure reports a failed TLS handshake or certificate check.
func isTLSFailure(err error) bool {
	var (
		verify   *tls.CertificateVerificationError
		header   tls.RecordHeaderError
		alert    tls.AlertError
		unknown  x509.UnknownAuthorityError
		hostname x509.HostnameError
		invalid  x509.CertificateInvalidError
	)
	if errors.As(err, &verify) || errors.As(err, &header) || errors.As(err, &alert) ||
		errors.As(err, &unknown) || errors.As(err, &hostname) || errors.As(err, &invalid) {
		return true
	}
	// An alert the receiver sends (a protocol version it refuses, say)
	// comes as a *net.OpError "remote error" around crypto/tls's
	// unexported alert type.
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "remote error"
}

// errTooManyRedirects is what the default client's redirect check returns
// after 10 redirects, as net/http's own default does, so the kind can be
// told by its value instead of its text.
var errTooManyRedirects = errors.New("stopped after 10 redirects")

// checkRedirect is the default client's redirect check: net/http's own
// limit of 10, with an error the failure's kind can be told by.
func checkRedirect(_ *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errTooManyRedirects
	}
	return nil
}
