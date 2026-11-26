package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// The rules of an unavailable error that tell why the client got no answer it can
// use (09 §9.6, Answers and errors).
const (
	ruleUnexpectedResponse = "unexpected_response"
	ruleResponseTooLarge   = "response_too_large"
	ruleTLS                = "tls"
	ruleUnreachable        = "unreachable"
	ruleTimeout            = "timeout"
	ruleCanceled           = "canceled"
)

const errorSchema = "cohivela.error.v1"

// ServerError is an error document the server wrote: the status and the document
// exactly as sent. It is in the chain of the error the client returns, so the CLI
// can print the server's own message and details, which it escapes first, and
// write the server's document with --json. A 500 with the code internal is
// returned as a *ServerError alone: it has no kind (09 §9.4, GO-CLI-03).
type ServerError struct {
	Status int
	Body   wire.ErrorBody
}

// Error is a fixed text: the code and the status, nothing the server wrote.
func (e *ServerError) Error() string {
	return "client: server error " + e.Body.Code + " (status " + strconv.Itoa(e.Status) + ")"
}

// send runs one route: it checks and encodes the input, makes the request and
// decodes a success into the document of the route.
func send[T any](ctx context.Context, c *Client, k call) (Document[T], error) {
	req, err := c.newRequest(ctx, k)
	if err != nil {
		return Document[T]{}, err
	}
	raw, err := c.exchange(ctx, k.op, req)
	if err != nil {
		return Document[T]{}, err
	}
	return decode[T](k.op, k.schema, raw)
}

// exchange makes the request and returns the body of a success, which has the
// status 200, the media type of a document and at most 32 MiB. Every other
// answer is an error: the server's own document, or an unavailable error with the
// rule that says what happened. Nothing is repeated, and Retry-After is not read.
func (c *Client) exchange(ctx context.Context, op string, req *http.Request) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel() // after the body is read: the deadline covers it
	// The handshake's own verdict, so a TLS failure is told from a refused
	// connection by what happened and not by the text of an error.
	var tlsFailed atomic.Bool
	reqCtx = httptrace.WithClientTrace(reqCtx, &httptrace.ClientTrace{
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err != nil {
				tlsFailed.Store(true)
			}
		},
	})
	resp, err := c.http.Do(req.WithContext(reqCtx))
	if err != nil {
		return nil, transportError(op, ctx, reqCtx, tlsFailed.Load(), err)
	}
	defer func() { _ = resp.Body.Close() }() // best effort: the body was read or abandoned

	status := resp.StatusCode
	// Neither the status nor the media type is the server's: no body is read, so a
	// page of any size costs nothing.
	if !isAnswerStatus(status) || !isJSON(resp.Header) {
		return nil, unexpected(op, status)
	}
	limit := int64(maxErrorBody)
	if status == http.StatusOK {
		limit = maxSuccessBody
	}
	if resp.ContentLength > limit {
		return nil, tooLarge(op, status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, transportError(op, ctx, reqCtx, false, err)
	}
	if int64(len(body)) > limit {
		return nil, tooLarge(op, status)
	}
	if status == http.StatusOK {
		return body, nil
	}
	return nil, errorAnswer(op, status, body)
}

// isAnswerStatus reports whether the server answers with this status: 200 and the
// statuses of the table of 09 §9.4. Any other, a 3xx and a proxy's 502 or 407
// included, is not the server's.
func isAnswerStatus(status int) bool {
	switch status {
	case http.StatusOK, http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusConflict, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable:
		return true
	}
	return false
}

// isJSON reports whether h announces one document of media type application/json
// with no charset or utf-8, as the server's own check of a body does (09 §9.4).
// A second Content-Type header makes the answer ambiguous, so it is refused.
func isJSON(h http.Header) bool {
	values := h.Values("Content-Type")
	if len(values) != 1 {
		return false
	}
	media, params, err := mime.ParseMediaType(values[0])
	if err != nil || media != "application/json" {
		return false
	}
	charset, ok := params["charset"]
	return !ok || strings.EqualFold(charset, "utf-8")
}

// decode reads a success body as the document of a route: valid UTF-8, one JSON
// object, the schema the route returns, and the known fields with their types.
// An unknown field is ignored, since adding one is compatible (06 §6.5). The
// bytes are returned as they came.
func decode[T any](op, schema string, body []byte) (Document[T], error) {
	var doc T
	if !utf8.Valid(body) || !hasSchema(body, schema) || json.Unmarshal(body, &doc) != nil {
		// The decoder's text quotes the body, which is never printed.
		return Document[T]{}, unexpected(op, http.StatusOK)
	}
	return Document[T]{Doc: doc, Raw: body}, nil
}

// hasSchema reports whether body is exactly one JSON object whose member
// "schema", under that exact name, is the string schema. encoding/json would match
// "Schema" and "SCHEMA" too, and the schema is what tells one document from
// another, so it is read by its exact name. Unmarshal refuses a value after the
// document.
func hasSchema(body []byte, schema string) bool {
	var members map[string]json.RawMessage
	if json.Unmarshal(body, &members) != nil || members == nil { // null decodes to a nil map
		return false
	}
	var got string
	return json.Unmarshal(members["schema"], &got) == nil && got == schema
}

// errorAnswer turns the body of a non-200 answer into the server's own error
// document when it is one, and into an unexpected response when it is not. It is
// the server's only if it is valid UTF-8, one cohivela.error.v1 document, and its
// code belongs to the status: a body that fails any of these was written by
// something in between or by another server, and never becomes forbidden or
// unauthenticated (09 §9.6).
func errorAnswer(op string, status int, body []byte) error {
	var doc wire.Error
	if !utf8.Valid(body) || !hasSchema(body, errorSchema) || json.Unmarshal(body, &doc) != nil {
		return unexpected(op, status)
	}
	kind, ok := kindFor(status, doc.Error.Code)
	if !ok {
		return unexpected(op, status)
	}
	if doc.Error.Details == nil {
		doc.Error.Details = map[string]string{}
	}
	se := &ServerError{Status: status, Body: doc.Error}
	if status == http.StatusInternalServerError {
		return se
	}
	return errs.E(kind, op, maps.Clone(doc.Error.Details), se)
}

// kindFor says whether code is one the server uses with status (the table of
// 09 §9.4), and its kind. A 500 with the code internal has no kind.
func kindFor(status int, code string) (errs.Kind, bool) {
	var allowed []errs.Kind
	switch status {
	case http.StatusBadRequest:
		allowed = []errs.Kind{errs.Invalid}
	case http.StatusUnauthorized:
		allowed = []errs.Kind{errs.Unauthenticated}
	case http.StatusForbidden:
		allowed = []errs.Kind{errs.Forbidden}
	case http.StatusNotFound:
		allowed = []errs.Kind{errs.NotFound}
	case http.StatusConflict:
		allowed = []errs.Kind{errs.RevisionConflict, errs.IdempotencyConflict, errs.Conflict}
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		allowed = []errs.Kind{errs.Unavailable}
	case http.StatusInternalServerError:
		return "", code == "internal"
	}
	for _, k := range allowed {
		if string(k) == code {
			return k, true
		}
	}
	return "", false
}

// unexpected is the answer that is not the server's: another status, a page, a
// document that breaks a rule above.
func unexpected(op string, status int) error {
	return errs.E(errs.Unavailable, op, map[string]string{"rule": ruleUnexpectedResponse, "status": strconv.Itoa(status)}, nil)
}

// tooLarge is a body over its limit.
func tooLarge(op string, status int) error {
	return errs.E(errs.Unavailable, op, map[string]string{"rule": ruleResponseTooLarge, "status": strconv.Itoa(status)}, nil)
}

// transportError says why the request got no answer: the caller's cancel, the
// time that ran out, a TLS failure, or no connection. The library's error is not
// kept: its text quotes the URL, and with a proxy it can hold the proxy's
// credentials (GO-ERR-01, GO-SEC-01). After a write that got no usable answer its
// outcome is unknown, which the caller tells its person (09 §9.6).
func transportError(op string, ctx, reqCtx context.Context, tlsFailed bool, err error) error {
	rule := ruleUnreachable
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		rule = ruleCanceled
	case ctx.Err() != nil || reqCtx.Err() != nil: // the caller's deadline or the 45 seconds
		rule = ruleTimeout
	case tlsFailed || isTLSError(err):
		rule = ruleTLS
	}
	return errs.E(errs.Unavailable, op, map[string]string{"rule": rule}, nil)
}

// isTLSError reports whether err is a failure of TLS: a certificate that does not
// verify, a peer that does not speak TLS, an alert of the peer, or plain HTTP on a
// port the client addressed over https. A handshake that failed in any other way
// is seen by the trace of exchange.
func isTLSError(err error) bool {
	if errors.Is(err, http.ErrSchemeMismatch) {
		return true
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	_, ok := errors.AsType[tls.AlertError](err)
	return ok
}
