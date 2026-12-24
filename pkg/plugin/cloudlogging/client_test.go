// Copyright 2022 Google LLC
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
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/compute/metadata"
	logging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	"cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type fakeLoggingServer struct {
	loggingpb.UnimplementedLoggingServiceV2Server
	listEntries func(context.Context, *loggingpb.ListLogEntriesRequest) (*loggingpb.ListLogEntriesResponse, error)
}

func (s *fakeLoggingServer) ListLogEntries(ctx context.Context, req *loggingpb.ListLogEntriesRequest) (*loggingpb.ListLogEntriesResponse, error) {
	return s.listEntries(ctx, req)
}

type fakeProjectsServer struct {
	resourcemanagerpb.UnimplementedProjectsServer
	getProject func(context.Context, *resourcemanagerpb.GetProjectRequest) (*resourcemanagerpb.Project, error)
}

func (s *fakeProjectsServer) GetProject(ctx context.Context, req *resourcemanagerpb.GetProjectRequest) (*resourcemanagerpb.Project, error) {
	return s.getProject(ctx, req)
}

func newTestClient(t *testing.T, logSrv loggingpb.LoggingServiceV2Server, projSrv resourcemanagerpb.ProjectsServer) *Client {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := grpc.NewServer()
	if logSrv != nil {
		loggingpb.RegisterLoggingServiceV2Server(srv, logSrv)
	}
	if projSrv != nil {
		resourcemanagerpb.RegisterProjectsServer(srv, projSrv)
	}
	go func() {
		_ = srv.Serve(lis)
	}()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ctx := context.Background()
	opts := []option.ClientOption{option.WithGRPCConn(conn)}

	var lClient *logging.Client
	if logSrv != nil {
		lClient, err = logging.NewClient(ctx, opts...)
		require.NoError(t, err)
		lClient.CallOptions.ListLogEntries = nil
		t.Cleanup(func() { _ = lClient.Close() })
	}

	var rClient *resourcemanager.ProjectsClient
	if projSrv != nil {
		rClient, err = resourcemanager.NewProjectsClient(ctx, opts...)
		require.NoError(t, err)
		// Disable default GAPIC retries so Unavailable errors return immediately in tests.
		rClient.CallOptions.GetProject = nil
		t.Cleanup(func() { _ = rClient.Close() })
	}

	return &Client{
		lClient: lClient,
		rClient: rClient,
	}
}

func TestClient_ListLogs_SurfacesErrors(t *testing.T) {
	t.Run("first page error is returned", func(t *testing.T) {
		client := newTestClient(t, &fakeLoggingServer{
			listEntries: func(_ context.Context, _ *loggingpb.ListLogEntriesRequest) (*loggingpb.ListLogEntriesResponse, error) {
				return nil, status.Error(codes.InvalidArgument, "Unparseable filter")
			},
		}, nil)

		entries, err := client.ListLogs(context.Background(), &Query{
			ProjectID: "my-project",
			Filter:    "bad((syntax",
			Limit:     10,
		})
		require.Error(t, err)
		require.Nil(t, entries)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("subsequent page error is returned instead of partial results", func(t *testing.T) {
		calls := 0
		client := newTestClient(t, &fakeLoggingServer{
			listEntries: func(_ context.Context, req *loggingpb.ListLogEntriesRequest) (*loggingpb.ListLogEntriesResponse, error) {
				calls++
				if calls == 1 {
					return &loggingpb.ListLogEntriesResponse{
						Entries: []*loggingpb.LogEntry{
							{InsertId: "entry-1"},
						},
						NextPageToken: "page-2",
					}, nil
				}
				return nil, status.Error(codes.ResourceExhausted, "quota exceeded")
			},
		}, nil)

		entries, err := client.ListLogs(context.Background(), &Query{
			ProjectID: "my-project",
			Limit:     10,
		})
		require.Error(t, err)
		require.Nil(t, entries)
		require.Equal(t, codes.ResourceExhausted, status.Code(err))
		require.Equal(t, 2, calls)
	})

	t.Run("respects limit on success", func(t *testing.T) {
		client := newTestClient(t, &fakeLoggingServer{
			listEntries: func(_ context.Context, _ *loggingpb.ListLogEntriesRequest) (*loggingpb.ListLogEntriesResponse, error) {
				return &loggingpb.ListLogEntriesResponse{
					Entries: []*loggingpb.LogEntry{
						{InsertId: "entry-1"},
						{InsertId: "entry-2"},
						{InsertId: "entry-3"},
					},
				}, nil
			},
		}, nil)

		entries, err := client.ListLogs(context.Background(), &Query{
			ProjectID: "my-project",
			Limit:     2,
		})
		require.NoError(t, err)
		require.Len(t, entries, 2)
		require.Equal(t, "entry-1", entries[0].InsertId)
		require.Equal(t, "entry-2", entries[1].InsertId)
	})
}

func TestClient_ProjectExists(t *testing.T) {
	tests := []struct {
		name      string
		project   *resourcemanagerpb.Project
		rpcErr    error
		want      bool
		wantError bool
	}{
		{
			name:    "active project returns true",
			project: &resourcemanagerpb.Project{ProjectId: "p1", State: resourcemanagerpb.Project_ACTIVE},
			want:    true,
		},
		{
			name:    "inactive project returns false",
			project: &resourcemanagerpb.Project{ProjectId: "p1", State: resourcemanagerpb.Project_DELETE_REQUESTED},
			want:    false,
		},
		{
			name:   "not found returns false without error",
			rpcErr: status.Error(codes.NotFound, "not found"),
			want:   false,
		},
		{
			name:   "permission denied returns false without error",
			rpcErr: status.Error(codes.PermissionDenied, "denied"),
			want:   false,
		},
		{
			name:   "invalid argument returns false without error",
			rpcErr: status.Error(codes.InvalidArgument, "invalid"),
			want:   false,
		},
		{
			name:      "transient error is surfaced",
			rpcErr:    status.Error(codes.Unavailable, "service unavailable"),
			want:      false,
			wantError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, nil, &fakeProjectsServer{
				getProject: func(_ context.Context, _ *resourcemanagerpb.GetProjectRequest) (*resourcemanagerpb.Project, error) {
					return tc.project, tc.rpcErr
				},
			})

			exists, err := client.ProjectExists(context.Background(), "p1")
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, exists)
		})
	}
}

type failingRoundTripper struct {
	called bool
}

func (f *failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	f.called = true
	return nil, errors.New("unexpected network call to token_uri")
}

func TestProxyAuthCreds_UseSelfSignedJWT(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))

	saJSON, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   "pdc-project",
		"private_key":  privPEM,
		"client_email": "sa@pdc-project.iam.gserviceaccount.com",
		"token_uri":    "http://127.0.0.1:1/never-called",
	})
	require.NoError(t, err)

	rt := &failingRoundTripper{}
	httpClient := &http.Client{Transport: rt}
	creds, err := proxyAuthCreds(saJSON, "", httpClient, nil, defaultAuthScopes, true)
	require.NoError(t, err)

	tok, err := creds.Token(context.Background())
	require.NoError(t, err)
	require.False(t, rt.called, "self-signed JWT must not make network calls to token_uri")
	require.Equal(t, 3, len(strings.Split(tok.Value, ".")), "expected a 3-segment self-signed JWT")

	// When PDC is disabled (GRPCDialOption == nil), impersonation still routes
	// through the provided HTTPClient instead of the default client.
	impersonateRT := &failingRoundTripper{}
	ts, err := NewImpersonationTokenSource(context.Background(), saJSON, "target@pdc-project.iam.gserviceaccount.com", "", &ProxyConfig{
		HTTPClient: &http.Client{Transport: impersonateRT},
	})
	require.NoError(t, err)
	_, err = ts.Token()
	require.Error(t, err)
	require.True(t, impersonateRT.called, "expected impersonation to use provided HTTPClient even without GRPCDialOption")
}

func TestNewClient_RejectsDisallowedUniverseDomain(t *testing.T) {
	ctx := context.Background()
	badDomain := "attacker.example"

	_, err := NewClient(ctx, []byte(`{}`), badDomain, nil)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithGCE(ctx, badDomain, nil)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewImpersonationTokenSource(ctx, nil, "target@proj.iam.gserviceaccount.com", badDomain, nil)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithImpersonation(ctx, nil, "target@proj.iam.gserviceaccount.com", badDomain, nil)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithAccessToken(ctx, "token", badDomain, nil)
	require.ErrorContains(t, err, "universeDomain is restricted")

	_, err = NewClientWithPassThrough(ctx, map[string]string{"Authorization": "Bearer token"}, badDomain, nil)
	require.ErrorContains(t, err, "universeDomain is restricted")
}

func TestResolveUniverseDomain_Allowlist(t *testing.T) {
	t.Run("accepts empty and allowlisted domains", func(t *testing.T) {
		require.Equal(t, []string{"googleapis.com", "s3nsapis.fr"}, AllowedUniverseDomains())

		ud, err := ResolveUniverseDomain("")
		require.NoError(t, err)
		require.Equal(t, "", ud)

		tokenURI, err := AllowedTokenURI("")
		require.NoError(t, err)
		require.Equal(t, "https://oauth2.googleapis.com/token", tokenURI)

		ud, err = ResolveUniverseDomain(DefaultUniverseDomain)
		require.NoError(t, err)
		require.Equal(t, DefaultUniverseDomain, ud)

		tokenURI, err = AllowedTokenURI(DefaultUniverseDomain)
		require.NoError(t, err)
		require.Equal(t, "https://oauth2.googleapis.com/token", tokenURI)

		ud, err = ResolveUniverseDomain("s3nsapis.fr")
		require.NoError(t, err)
		require.Equal(t, "s3nsapis.fr", ud)

		tokenURI, err = AllowedTokenURI("s3nsapis.fr")
		require.NoError(t, err)
		require.Equal(t, "https://oauth2.s3nsapis.fr/token", tokenURI)
	})

	t.Run("AllowedUniverseDomains returns a defensive copy", func(t *testing.T) {
		domains := AllowedUniverseDomains()
		domains[0] = "evil.example"
		require.Equal(t, []string{"googleapis.com", "s3nsapis.fr"}, AllowedUniverseDomains())
	})

	t.Run("ignores GOOGLE_CLOUD_UNIVERSE_DOMAIN environment variable", func(t *testing.T) {
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "custom-env.example")

		ud, err := ResolveUniverseDomain("")
		require.NoError(t, err)
		require.Equal(t, "", ud)

		_, err = ResolveUniverseDomain("custom-env.example")
		require.ErrorContains(t, err, "universeDomain is restricted")
	})

	t.Run("empty universeDomain dials googleapis.com even when the environment variable is set", func(t *testing.T) {
		t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "s3nsapis.fr")
		// Keep the target stable on hosts that have a client certificate configured.
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")

		client, err := NewClientWithAccessToken(context.Background(), "token", "", nil)
		require.NoError(t, err)
		defer client.Close()
		require.Equal(t, "logging.googleapis.com:443", client.lClient.Connection().Target())
	})

	invalidDomains := []string{
		"attacker.example",
		"S3NSAPIS.FR",
		" s3nsapis.fr ",
		"GOOGLEAPIS.COM",
		"https://s3nsapis.fr",
		"s3nsapis.fr/evil",
		"s3nsapis.fr:443",
		"user@s3nsapis.fr",
		"s3nsapis.fr.",
		".s3nsapis.fr",
		"googleapis.com.attacker.example",
		"localhost",
		"127.0.0.1",
		"127.1",
		"::1",
	}
	for _, bad := range invalidDomains {
		t.Run("rejects "+bad, func(t *testing.T) {
			_, err := ResolveUniverseDomain(bad)
			require.ErrorContains(t, err, "universeDomain is restricted")
			require.NotContains(t, err.Error(), bad)

			_, err = AllowedTokenURI(bad)
			require.ErrorContains(t, err, "universeDomain is restricted")
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type captureLogger struct {
	mu      sync.Mutex
	entries []string
}

func (l *captureLogger) record(level, msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, fmt.Sprintf("%s %s %v", level, msg, args))
}

func (l *captureLogger) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.entries, "\n")
}

func (l *captureLogger) Debug(msg string, args ...any)            { l.record("DEBUG", msg, args...) }
func (l *captureLogger) Info(msg string, args ...any)             { l.record("INFO", msg, args...) }
func (l *captureLogger) Warn(msg string, args ...any)             { l.record("WARN", msg, args...) }
func (l *captureLogger) Error(msg string, args ...any)            { l.record("ERROR", msg, args...) }
func (l *captureLogger) With(_ ...any) log.Logger                 { return l }
func (l *captureLogger) Level() log.Level                         { return log.Debug }
func (l *captureLogger) FromContext(_ context.Context) log.Logger { return l }

func testServiceAccountJSON(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	b, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   "sa-project",
		"client_email": "caller@sa-project.iam.gserviceaccount.com",
		"private_key":  privPEM,
		"token_uri":    "https://oauth2.googleapis.com/token",
	})
	require.NoError(t, err)
	return b
}

func TestNewClient_RequiresHTTPClient(t *testing.T) {
	ctx := context.Background()
	hc := &http.Client{Transport: &failingRoundTripper{}}

	_, err := NewClient(ctx, []byte(`{}`), "", nil)
	require.ErrorContains(t, err, "auth http client is required")

	_, err = NewClientWithGCE(ctx, "", nil)
	require.ErrorContains(t, err, "auth http client is required")

	_, err = NewClientWithGCE(ctx, "", &ProxyConfig{HTTPClient: hc})
	require.ErrorContains(t, err, "metadata http client is required")

	_, err = NewImpersonationTokenSource(ctx, []byte(`{}`), "", "", &ProxyConfig{HTTPClient: hc})
	var ve *ValidationError
	require.ErrorAs(t, err, &ve)

	_, err = NewImpersonationTokenSource(ctx, []byte(`{}`), "target@proj.iam.gserviceaccount.com", "", nil)
	require.ErrorContains(t, err, "auth http client is required")

	_, err = NewImpersonationTokenSource(ctx, []byte(`{}`), "target@proj.iam.gserviceaccount.com", "", &ProxyConfig{HTTPClient: &http.Client{}})
	require.ErrorContains(t, err, "auth http client transport is required")

	_, err = NewImpersonationTokenSource(ctx, nil, "target@proj.iam.gserviceaccount.com", "", &ProxyConfig{HTTPClient: hc})
	require.ErrorContains(t, err, "metadata http client is required")

	_, err = DefaultProject(ctx, nil, hc)
	require.ErrorContains(t, err, "auth http client is required")

	_, err = DefaultProject(ctx, hc, nil)
	require.ErrorContains(t, err, "metadata http client is required")
}

func TestDefaultProject_UsesProvidedAuthHTTPClientForFileADC(t *testing.T) {
	dir := t.TempDir()
	credsPath := filepath.Join(dir, "adc.json")
	adc := `{"type":"authorized_user","client_id":"cid","client_secret":"csec","refresh_token":"rtok","quota_project_id":"adc-proj"}`
	require.NoError(t, os.WriteFile(credsPath, []byte(adc), 0o600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credsPath)
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	var oauthHits atomic.Int32
	authClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			require.Equal(t, "oauth2.googleapis.com", r.URL.Host)
			oauthHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"user-tok","token_type":"Bearer","expires_in":3600}`)),
			}, nil
		}),
	}
	metaClient := &http.Client{Transport: &failingRoundTripper{}}

	proj, err := DefaultProject(context.Background(), authClient, metaClient)
	require.NoError(t, err)
	require.Empty(t, proj)
	require.Equal(t, int32(1), oauthHits.Load())
}

func TestDefaultProject_ServiceAccountFileUsesSelfSignedJWT(t *testing.T) {
	dir := t.TempDir()
	credsPath := filepath.Join(dir, "sa.json")
	require.NoError(t, os.WriteFile(credsPath, testServiceAccountJSON(t), 0o600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credsPath)
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	noNet := &http.Client{Transport: &failingRoundTripper{}}
	proj, err := DefaultProject(context.Background(), noNet, noNet)
	require.NoError(t, err)
	require.Equal(t, "sa-project", proj)
}

func TestNewMetadataCredentials_UsesProvidedHTTPClient(t *testing.T) {
	var universeResp atomic.Value
	universeResp.Store("s3nsapis.fr\n")
	var tokenHits atomic.Int32
	var universeHits atomic.Int32
	var seenMarkerHeader atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Google", r.Header.Get("Metadata-Flavor"))
		if r.Header.Get("X-SDK-Test") == "1" {
			seenMarkerHeader.Add(1)
		}
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/token":
			tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"meta-tok","token_type":"Bearer","expires_in":3600}`))
		case "/computeMetadata/v1/project/project-id":
			_, _ = w.Write([]byte("gce-proj\n"))
		case "/computeMetadata/v1/universe/universe-domain":
			universeHits.Add(1)
			val := universeResp.Load().(string)
			if val == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(val))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("GCE_METADATA_HOST", srv.Listener.Addr().String())

	sdkClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			clone := r.Clone(r.Context())
			clone.Header.Set("X-SDK-Test", "1")
			return srv.Client().Transport.RoundTrip(clone)
		}),
	}
	creds := newMetadataCredentials(metadata.NewClient(sdkClient), defaultAuthScopes)

	tok1, err := creds.Token(context.Background())
	require.NoError(t, err)
	require.Equal(t, "meta-tok", tok1.Value)
	require.Equal(t, "compute-metadata", tok1.MetadataString("auth.google.tokenSource"))
	require.Equal(t, "default", tok1.MetadataString("auth.google.serviceAccount"))
	tok2, err := creds.Token(context.Background())
	require.NoError(t, err)
	require.Equal(t, "meta-tok", tok2.Value)
	require.Equal(t, int32(1), tokenHits.Load(), "token should be cached")

	proj, err := creds.ProjectID(context.Background())
	require.NoError(t, err)
	require.Equal(t, "gce-proj", proj)

	for i := 0; i < 2; i++ {
		ud, err := creds.UniverseDomain(context.Background())
		require.NoError(t, err)
		require.Equal(t, "s3nsapis.fr", ud)
	}
	require.Equal(t, int32(1), universeHits.Load(), "universe domain should be cached")

	universeResp.Store("")
	credsDefault := newMetadataCredentials(metadata.NewClient(sdkClient), nil)
	ud, err := credsDefault.UniverseDomain(context.Background())
	require.NoError(t, err)
	require.Equal(t, DefaultUniverseDomain, ud)
	require.GreaterOrEqual(t, seenMarkerHeader.Load(), int32(4))
}

func TestMetadataUniverseDomainProvider_RetriesAfterError(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if fail.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("googleapis.com"))
	}))
	defer srv.Close()
	t.Setenv("GCE_METADATA_HOST", srv.Listener.Addr().String())

	p := &metadataUniverseDomainProvider{client: metadata.NewClient(srv.Client())}
	_, err := p.GetProperty(context.Background())
	require.Error(t, err)

	fail.Store(false)
	for i := 0; i < 2; i++ {
		ud, err := p.GetProperty(context.Background())
		require.NoError(t, err)
		require.Equal(t, "googleapis.com", ud)
	}
	require.Equal(t, int32(2), hits.Load())
}

func TestUsesCertificateCredentialSource(t *testing.T) {
	tests := []struct {
		name string
		json string
		want bool
	}{
		{name: "service account", json: `{"type":"service_account"}`},
		{name: "file-sourced external account", json: `{"type":"external_account","credential_source":{"file":"/tmp/token"}}`},
		{name: "certificate external account", json: `{"type":"external_account","credential_source":{"certificate":{"use_default_certificate_config":true}}}`, want: true},
		{name: "null certificate", json: `{"type":"external_account","credential_source":{"certificate":null}}`},
		{name: "certificate on another type", json: `{"type":"authorized_user","credential_source":{"certificate":{}}}`},
		{name: "malformed", json: `{`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, usesCertificateCredentialSource([]byte(tt.json)))
		})
	}
}

func writeTestWorkloadCertConfig(t *testing.T, dir string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "workload"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	certPath := filepath.Join(dir, "workload.crt")
	keyPath := filepath.Join(dir, "workload.key")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600))
	cfg, err := json.Marshal(map[string]any{
		"cert_configs": map[string]any{"workload": map[string]string{"cert_path": certPath, "key_path": keyPath}},
	})
	require.NoError(t, err)
	cfgPath := filepath.Join(dir, "certificate_config.json")
	require.NoError(t, os.WriteFile(cfgPath, cfg, 0o600))
	return cfgPath
}

func TestProxyAuthCreds_ExternalAccountClientSelection(t *testing.T) {
	var stsHits atomic.Int32
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stsHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"sts-tok","issued_token_type":"urn:ietf:params:oauth:token-type:access_token","token_type":"Bearer","expires_in":3600}`))
	}))
	defer sts.Close()

	writeADC := func(t *testing.T, dir string, credentialSource map[string]any, subjectTokenType string) {
		t.Helper()
		adc, err := json.Marshal(map[string]any{
			"type":               "external_account",
			"audience":           "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/x",
			"subject_token_type": subjectTokenType,
			"token_url":          sts.URL + "/v1/token",
			"credential_source":  credentialSource,
		})
		require.NoError(t, err)
		adcPath := filepath.Join(dir, "adc.json")
		require.NoError(t, os.WriteFile(adcPath, adc, 0o600))
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcPath)
	}

	t.Run("X.509 certificate source uses the auth library's mTLS client", func(t *testing.T) {
		stsHits.Store(0)
		dir := t.TempDir()
		t.Setenv("GOOGLE_API_CERTIFICATE_CONFIG", writeTestWorkloadCertConfig(t, dir))
		writeADC(t, dir, map[string]any{"certificate": map[string]any{"use_default_certificate_config": true}}, "urn:ietf:params:oauth:token-type:mtls")

		var sdkCalls atomic.Int32
		sdkClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			sdkCalls.Add(1)
			return nil, errors.New("the SDK client carries no workload certificate")
		})}

		creds, err := proxyAuthCreds(nil, "", sdkClient, sdkClient, defaultAuthScopes, true)
		require.NoError(t, err)
		tok, err := creds.Token(context.Background())
		require.NoError(t, err)
		require.Equal(t, "sts-tok", tok.Value)
		require.Equal(t, int32(1), stsHits.Load())
		require.Zero(t, sdkCalls.Load())
	})

	t.Run("other external account sources keep the SDK client", func(t *testing.T) {
		stsHits.Store(0)
		dir := t.TempDir()
		tokenFile := filepath.Join(dir, "subject-token")
		require.NoError(t, os.WriteFile(tokenFile, []byte("subject-token"), 0o600))
		writeADC(t, dir, map[string]any{"file": tokenFile}, "urn:ietf:params:oauth:token-type:jwt")

		var sdkCalls atomic.Int32
		sdkClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sdkCalls.Add(1)
			return http.DefaultTransport.RoundTrip(r)
		})}

		creds, err := proxyAuthCreds(nil, "", sdkClient, sdkClient, defaultAuthScopes, true)
		require.NoError(t, err)
		tok, err := creds.Token(context.Background())
		require.NoError(t, err)
		require.Equal(t, "sts-tok", tok.Value)
		require.Equal(t, int32(1), stsHits.Load())
		require.Equal(t, int32(1), sdkCalls.Load())
	})
}

func TestListLogs_LogsSanitizedError(t *testing.T) {
	orig := log.DefaultLogger
	rec := &captureLogger{}
	log.DefaultLogger = rec
	t.Cleanup(func() { log.DefaultLogger = orig })

	client := newTestClient(t, &fakeLoggingServer{
		listEntries: func(_ context.Context, _ *loggingpb.ListLogEntriesRequest) (*loggingpb.ListLogEntriesResponse, error) {
			return nil, status.Error(codes.Unauthenticated, `transport: per-RPC creds failed due to error: impersonate: status code 403: {"error":{"message":"SUPER_SECRET_OAUTH_BODY"}}`)
		},
	}, nil)

	_, err := client.ListLogs(context.Background(), &Query{ProjectID: "my-project", Limit: 10})
	require.Error(t, err)
	logged := rec.joined()
	require.Contains(t, logged, "service account impersonation failed (HTTP 403)")
	require.Contains(t, logged, "code Unauthenticated")
	require.NotContains(t, logged, "SUPER_SECRET_OAUTH_BODY")
}

func TestListLogs_SlowQueryIsATimeout(t *testing.T) {
	client := newTestClient(t, &fakeLoggingServer{
		listEntries: func(ctx context.Context, _ *loggingpb.ListLogEntriesRequest) (*loggingpb.ListLogEntriesResponse, error) {
			<-ctx.Done()
			return nil, status.FromContextError(ctx.Err()).Err()
		},
	}, nil)

	// newTestClient turns off the library's default retries, but they are what
	// make a slow query end in a bare context error, so use a default client.
	defaultClient, err := logging.NewClient(context.Background(), option.WithGRPCConn(client.lClient.Connection()))
	require.NoError(t, err)
	client.lClient = defaultClient

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = client.ListLogs(ctx, &Query{ProjectID: "my-project", Limit: 10})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, GRPCCode(err), "the client library reports a slow query without a gRPC status")
	require.Equal(t, TimeoutErrorMessage, SanitizeError(err, "fallback"))
}

func TestProxyAuthCreds_GCEUsesMetadataHTTPClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		_, _ = w.Write([]byte(`{"access_token":"meta-tok","token_type":"Bearer","expires_in":3600}`))
	}))
	defer srv.Close()
	// No credentials file, so DetectDefault resolves to the fake metadata server.
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GCE_METADATA_HOST", srv.Listener.Addr().String())

	var metaCalls atomic.Int32
	metaClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		metaCalls.Add(1)
		return http.DefaultTransport.RoundTrip(r)
	})}
	creds, err := proxyAuthCreds(nil, "", &http.Client{Transport: &failingRoundTripper{}}, metaClient, defaultAuthScopes, true)
	require.NoError(t, err)
	tok, err := creds.Token(context.Background())
	require.NoError(t, err)
	require.Equal(t, "meta-tok", tok.Value)
	require.Equal(t, int32(1), metaCalls.Load(), "GCE token requests must use the SDK metadata client")
}
