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
	"strings"
	"testing"

	"github.com/googleapis/gax-go/v2/apierror"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func perRPCCredsError(detail string) error {
	return status.Error(codes.Unauthenticated, "transport: per-RPC creds failed due to error: "+detail)
}

func TestSanitizeError_CredentialErrors(t *testing.T) {
	const fallback = "fallback message"
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "universe domain mismatch",
			err: perRPCCredsError(`the configured universe domain ("s3nsapis.fr") does not match the universe domain found in the credentials ("googleapis.com"). ` +
				`If you haven't configured the universe domain explicitly, "googleapis.com" is the default`),
			want: UniverseDomainMismatchMessage,
		},
		{
			name: "invalid private key at client creation",
			err:  errors.New("credentials: could not parse key: failed to parse private key. Tried PKCS8, PKCS1, and EC formats. Errors: [PKCS8: SENTINEL]"),
			want: InvalidPrivateKeyMessage,
		},
		{
			name: "invalid private key during impersonation",
			err:  perRPCCredsError("impersonate: unable to generate access token: failed to parse private key. Tried PKCS8: SENTINEL"),
			want: InvalidPrivateKeyMessage,
		},
		{
			name: "no application default credentials",
			err:  errors.New("credentials: could not find default credentials. See https://cloud.google.com/docs/authentication/external/set-up-adc for more information"),
			want: ADCNotFoundMessage,
		},
		{
			name: "impersonation denied",
			err:  perRPCCredsError(`impersonate: status code 403: {"error":{"code":403,"message":"SENTINEL","status":"PERMISSION_DENIED"}}`),
			want: fmt.Sprintf(impersonationDeniedFormat, "403"),
		},
		{
			name: "impersonation target not found",
			err:  perRPCCredsError("impersonate: status code 404: SENTINEL"),
			want: fmt.Sprintf(impersonationDeniedFormat, "404"),
		},
		{
			name: "impersonation server error",
			err:  perRPCCredsError("impersonate: status code 503: SENTINEL"),
			want: fmt.Sprintf(impersonationFailedFormat, "503"),
		},
		{
			name: "allowlisted OAuth2 error code from cloud.google.com/go/auth (wrapped)",
			err:  perRPCCredsError(`auth: "invalid_grant" "SENTINEL"`),
			want: AuthErrorMessage + " (invalid_grant)",
		},
		{
			name: "allowlisted OAuth2 error code from cloud.google.com/go/auth (unwrapped)",
			err:  errors.New(`auth: "invalid_grant" "SENTINEL"`),
			want: AuthErrorMessage + " (invalid_grant)",
		},
		{
			name: "allowlisted OAuth2 error code from golang.org/x/oauth2",
			err:  errors.New(`oauth2: "invalid_rapt" "SENTINEL"`),
			want: AuthErrorMessage + " (invalid_rapt)",
		},
		{
			name: "unknown OAuth2 error code is dropped",
			err:  perRPCCredsError(`auth: "sentinel_code" "SENTINEL"`),
			want: AuthErrorMessage,
		},
		{
			name: "unknown OAuth2 error code inside gRPC without per-RPC prefix is dropped",
			err:  status.Error(codes.Unauthenticated, `auth: "WeirdCode123" "SENTINEL"`),
			want: AuthErrorMessage,
		},
		{
			name: "token endpoint HTTP status without error code",
			err:  perRPCCredsError("auth: cannot fetch token: 400\nResponse: SENTINEL"),
			want: AuthErrorMessage + " (HTTP 400)",
		},
		{
			name: "metadata token failure",
			err:  errors.New("metadata: cannot fetch token: SENTINEL"),
			want: AuthErrorMessage,
		},
		{
			name: "non-credential gRPC error with DebugInfo and wrapper",
			err: func() error {
				st, err := status.New(codes.PermissionDenied, "caller lacks logging.logEntries.list").WithDetails(&errdetails.DebugInfo{
					Detail: "SENTINEL_DEBUG_DETAIL",
				})
				require.NoError(t, err)
				apiErr, ok := apierror.FromError(st.Err())
				require.True(t, ok)
				return fmt.Errorf("list entries SENTINEL_PREFIX: %w", apiErr)
			}(),
			want: "rpc error: code = PermissionDenied desc = caller lacks logging.logEntries.list",
		},
		{
			name: "gRPC angle brackets are not treated as HTML",
			err:  status.Error(codes.InvalidArgument, "field <nil> is invalid"),
			want: "rpc error: code = InvalidArgument desc = field <nil> is invalid",
		},
		{
			name: "gRPC transport error",
			err:  status.Error(codes.Unavailable, `connection error: desc = "transport: dial tcp 10.0.0.1:443: SENTINEL"`),
			want: fallback,
		},
		{
			name: "gRPC unexpected HTTP status without HTML",
			err:  status.Error(codes.Unavailable, `unexpected HTTP status code received from server: 502 (SENTINEL)`),
			want: fallback,
		},
		{
			name: "non-credential HTML error",
			err:  errors.New(`<html><body>SENTINEL</body></html>`),
			want: HTMLErrorMessage,
		},
		{
			name: "deadline exceeded",
			err:  context.DeadlineExceeded,
			want: TimeoutErrorMessage,
		},
		{
			name: "canceled",
			err:  fmt.Errorf("list entries: %w", context.Canceled),
			want: CanceledErrorMessage,
		},
		{
			name: "API error quoting the user's query is not a credential error",
			err:  status.Error(codes.InvalidArgument, `Unparseable filter: syntax error at line 1, column 20, token '"oauth2: cannot fetch token"'`),
			want: `rpc error: code = InvalidArgument desc = Unparseable filter: syntax error at line 1, column 20, token '"oauth2: cannot fetch token"'`,
		},
		{
			name: "non-credential plain error",
			err:  errors.New("SENTINEL"),
			want: fallback,
		},
		{
			name: "validation error",
			err:  fmt.Errorf("wrapped SENTINEL: %w", newValidationError("missing or invalid Authorization header")),
			want: "missing or invalid Authorization header",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SanitizeError(tt.err, fallback)
			require.Equal(t, tt.want, got)
			require.NotContains(t, strings.ToLower(got), "sentinel")
		})
	}
}

func TestGRPCCode(t *testing.T) {
	require.Empty(t, GRPCCode(nil))
	require.Empty(t, GRPCCode(errors.New("plain")))
	require.Equal(t, "Unauthenticated", GRPCCode(perRPCCredsError("x")))
	require.Equal(t, "PermissionDenied", GRPCCode(fmt.Errorf("list entries: %w", status.Error(codes.PermissionDenied, "x"))))
}

func TestLogSanitizedError(t *testing.T) {
	orig := log.DefaultLogger
	rec := &captureLogger{}
	log.DefaultLogger = rec
	t.Cleanup(func() { log.DefaultLogger = orig })

	got := LogSanitizedError("failed to run test query", perRPCCredsError(`impersonate: status code 403: {"error":"SENTINEL"}`), "fallback")
	require.Equal(t, fmt.Sprintf(impersonationDeniedFormat, "403"), got)
	got = LogSanitizedError("problem listing projects", errors.New("SENTINEL"), "fallback")
	require.Equal(t, "fallback", got)

	logged := rec.joined()
	require.Contains(t, logged, "ERROR failed to run test query [error "+fmt.Sprintf(impersonationDeniedFormat, "403")+" code Unauthenticated]")
	require.Contains(t, logged, "ERROR problem listing projects [error fallback]")
	require.NotContains(t, strings.ToLower(logged), "sentinel")
}
