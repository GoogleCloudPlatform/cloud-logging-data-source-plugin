// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cloudlogging

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// HTMLErrorMessage is returned when an upstream error contains an HTML response.
	HTMLErrorMessage = "The server returned an HTML error page instead of a valid API response. " +
		"If you have configured a Universe Domain, please verify it is correct."
	// AuthErrorMessage is returned when an upstream error originates from credential
	// fetching or impersonation, avoiding raw OAuth/IAM response bodies.
	AuthErrorMessage = "failed to authenticate with the configured credentials"
	// UniverseDomainMismatchMessage is returned when the client library rejects
	// credentials issued for a different universe domain than the configured one.
	UniverseDomainMismatchMessage = "the configured universe domain does not match the universe domain of the credentials"
	// InvalidPrivateKeyMessage is returned when the service account private key
	// cannot be parsed.
	InvalidPrivateKeyMessage = "the configured private key could not be parsed; upload the service account JSON key file again " +
		"(the privateKey must be the complete PEM block from the service account JSON file, including its line breaks)"
	// ADCNotFoundMessage is returned when no Application Default Credentials exist
	// on the Grafana server.
	ADCNotFoundMessage = "no Application Default Credentials were found on the Grafana server"
	// TimeoutErrorMessage is returned when a request runs past its deadline.
	TimeoutErrorMessage = "the request timed out"
	// CanceledErrorMessage is returned when the caller canceled the request.
	CanceledErrorMessage = "the request was canceled"

	impersonationDeniedFormat = AuthErrorMessage + ": service account impersonation failed (HTTP %s); " +
		"check that the IAM Service Account Credentials API is enabled, the target service account exists, " +
		"and the credentials have the Service Account Token Creator role (roles/iam.serviceAccountTokenCreator) on it"
	impersonationFailedFormat = AuthErrorMessage + ": service account impersonation failed (HTTP %s)"
)

var (
	// ErrNoEntries is returned by TestConnection when the query succeeds but
	// yields no log entries.
	ErrNoEntries = errors.New("no entries")
	// ErrTimeout is returned by TestConnection when the test query exceeds its deadline.
	ErrTimeout = errors.New("list entries: timeout")
)

// ValidationError represents a local configuration or request-input validation
// error whose message is safe to return to callers.
type ValidationError struct {
	msg string
}

func (e *ValidationError) Error() string {
	return e.msg
}

func newValidationError(format string, args ...any) error {
	return &ValidationError{msg: fmt.Sprintf(format, args...)}
}

// htmlLikePattern matches error strings that contain HTML responses. It targets
// specific HTML signatures to avoid false positives from Go error messages that
// contain angle-bracket notation (e.g. <nil> from ASN.1/x509 parsing).
var htmlLikePattern = regexp.MustCompile(`(?i)<html[\s>]|<!doctype\s+html|text/html`)

var (
	// oauthErrorCodePattern matches the OAuth2 error code that
	// cloud.google.com/go/auth ("auth: ...") and golang.org/x/oauth2
	// ("oauth2: ...") put at the start of token endpoint errors.
	oauthErrorCodePattern = regexp.MustCompile(`\b(?:oauth2|auth): "([^"\s]+)"`)
	// tokenStatusPattern matches the HTTP status of token endpoint errors that
	// carry no OAuth2 error code.
	tokenStatusPattern = regexp.MustCompile(`cannot fetch token: (\d{3})\b`)
	// impersonateStatusPattern matches the HTTP status of IAM Credentials
	// generateAccessToken errors from service account impersonation.
	impersonateStatusPattern = regexp.MustCompile(`impersonate: status code (\d{3})\b`)

	// allowedOAuthErrorCodes are RFC 6749 token error codes (plus Google's
	// invalid_rapt reauthentication error). Only these fixed tokens are ever
	// copied from an error into a sanitized message.
	allowedOAuthErrorCodes = map[string]bool{
		"access_denied":          true,
		"invalid_client":         true,
		"invalid_grant":          true,
		"invalid_rapt":           true,
		"invalid_request":        true,
		"invalid_scope":          true,
		"unauthorized_client":    true,
		"unsupported_grant_type": true,
	}
)

// grpcStatusError is implemented by gRPC status errors and by the
// apierror.APIError that the Cloud client libraries wrap them in.
type grpcStatusError interface {
	error
	GRPCStatus() *status.Status
}

func isAuthErrorText(desc string) bool {
	lower := strings.ToLower(desc)
	for _, needle := range []string{
		"per-rpc creds",
		"oauth2:",
		"cannot fetch token",
		"impersonate:",
		"credentials:",
		"metadata:",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isTransportErrorText(desc string) bool {
	return strings.HasPrefix(desc, "transport:") ||
		strings.Contains(desc, `desc = "transport:`) ||
		strings.Contains(desc, "unexpected HTTP status code")
}

// credentialErrorMessage maps credential and authentication error text to a
// fixed message. The only parts of the error ever carried over are an
// allowlisted OAuth2 error code or a three-digit HTTP status code; error
// descriptions and response bodies never are.
func credentialErrorMessage(text string) (string, bool) {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "universe domain") && strings.Contains(lower, "does not match"):
		return UniverseDomainMismatchMessage, true
	case strings.Contains(lower, "parse private key") ||
		strings.Contains(lower, "could not parse key") ||
		strings.Contains(lower, "private key should be a pem"):
		return InvalidPrivateKeyMessage, true
	case strings.Contains(lower, "could not find default credentials"):
		return ADCNotFoundMessage, true
	}
	if m := impersonateStatusPattern.FindStringSubmatch(text); m != nil {
		switch m[1] {
		case "401", "403", "404":
			return fmt.Sprintf(impersonationDeniedFormat, m[1]), true
		default:
			return fmt.Sprintf(impersonationFailedFormat, m[1]), true
		}
	}
	// Match coded oauth2:/auth: errors before isAuthErrorText so unwrapped
	// cloud.google.com/go/auth errors (e.g. `auth: "invalid_grant" "..."` from
	// DefaultProject) are classified without broadening isAuthErrorText to a
	// bare "auth:" substring.
	if m := oauthErrorCodePattern.FindStringSubmatch(text); m != nil {
		if allowedOAuthErrorCodes[m[1]] {
			return fmt.Sprintf("%s (%s)", AuthErrorMessage, m[1]), true
		}
		return AuthErrorMessage, true
	}
	if !isAuthErrorText(text) {
		return "", false
	}
	if m := tokenStatusPattern.FindStringSubmatch(text); m != nil {
		return fmt.Sprintf("%s (HTTP %s)", AuthErrorMessage, m[1]), true
	}
	return AuthErrorMessage, true
}

// SanitizeError reduces an error to a form safe to log and return to callers
// without leaking raw upstream response bodies (such as OAuth2/IAMCredentials
// error payloads, HTML pages, internal transport details, or gRPC DebugInfo):
//   - Local ValidationErrors are returned verbatim.
//   - HTML responses map to HTMLErrorMessage.
//   - Credential and authentication errors map to fixed messages that keep at
//     most an allowlisted OAuth2 error code or an HTTP status code.
//   - Other genuine gRPC status errors are reduced to their status code and
//     message (dropping outer wrapper text and status details).
//   - Context deadline and cancellation errors map to fixed messages. The client
//     libraries retry DeadlineExceeded until the context is done and then return
//     the bare context error, so this is how a slow query surfaces.
//   - Transport errors and all other non-gRPC errors map to fallback.
func SanitizeError(err error, fallback string) string {
	if err == nil {
		return ""
	}
	var ve *ValidationError
	if errors.As(err, &ve) {
		return ve.msg
	}
	var se grpcStatusError
	if !errors.As(err, &se) {
		text := err.Error()
		if htmlLikePattern.MatchString(text) {
			return HTMLErrorMessage
		}
		if msg, ok := credentialErrorMessage(text); ok {
			return msg
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return TimeoutErrorMessage
		}
		if errors.Is(err, context.Canceled) {
			return CanceledErrorMessage
		}
		return fallback
	}
	st := se.GRPCStatus()
	if st == nil {
		return fallback
	}
	desc := st.Message()
	if htmlLikePattern.MatchString(desc) {
		return HTMLErrorMessage
	}
	// InvalidArgument always comes from the API: grpc-go never reports a
	// client-side credential failure with it. Its message can quote the user's
	// own query, so do not match it against credential error text.
	if st.Code() != codes.InvalidArgument {
		if msg, ok := credentialErrorMessage(desc); ok {
			return msg
		}
	}
	if isTransportErrorText(desc) {
		return fallback
	}
	return fmt.Sprintf("rpc error: code = %s desc = %s", st.Code(), desc)
}

// GRPCCode returns the name of the gRPC status code carried by err, or "" when
// err has no gRPC status. Status codes are safe to log.
func GRPCCode(err error) string {
	var se grpcStatusError
	if err == nil || !errors.As(err, &se) {
		return ""
	}
	if st := se.GRPCStatus(); st != nil {
		return st.Code().String()
	}
	return ""
}

// LogSanitizedError logs err at Error level in sanitized form only (the
// SanitizeError message plus the gRPC status code, never raw upstream text)
// and returns the sanitized message.
func LogSanitizedError(msg string, err error, fallback string) string {
	sanitized := SanitizeError(err, fallback)
	args := []any{"error", sanitized}
	if code := GRPCCode(err); code != "" {
		args = append(args, "code", code)
	}
	log.DefaultLogger.Error(msg, args...)
	return sanitized
}
