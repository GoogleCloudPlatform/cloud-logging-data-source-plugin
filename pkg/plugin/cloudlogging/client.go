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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"cloud.google.com/go/compute/metadata"
	logging "cloud.google.com/go/logging/apiv2"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	resourcemanagerpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"golang.org/x/oauth2"
	"google.golang.org/api/impersonate"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	htransport "google.golang.org/api/transport/http"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	// Currently, LogEntry.ProtoPayload only supports two types
	// https://pkg.go.dev/cloud.google.com/go/logging/apiv2/loggingpb#LogEntry_ProtoPayload
	// Adding the _ import to get that proto message structure registered with the unmarshaller
	_ "google.golang.org/genproto/googleapis/appengine/logging/v1"
	_ "google.golang.org/genproto/googleapis/cloud/audit"

	"cloud.google.com/go/logging/apiv2/loggingpb"
)

const (
	testConnectionTimeout = time.Minute * 1
	// DefaultUniverseDomain is the default Google Cloud universe domain.
	DefaultUniverseDomain = "googleapis.com"
)

// allowedUniverseDomains is the built-in allowlist of Google Cloud and
// sovereign cloud universe domains permitted in datasource configuration.
var allowedUniverseDomains = []string{
	DefaultUniverseDomain,
	"s3nsapis.fr",
}

// AllowedUniverseDomains returns a copy of the permitted universe domains.
func AllowedUniverseDomains() []string {
	out := make([]string, len(allowedUniverseDomains))
	copy(out, allowedUniverseDomains)
	return out
}

// AllowedTokenURI returns the canonical OAuth2 token endpoint for the given
// allowed universe domain (defaulting to DefaultUniverseDomain when empty).
func AllowedTokenURI(universeDomain string) (string, error) {
	resolved, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return "", err
	}
	if resolved == "" {
		resolved = DefaultUniverseDomain
	}
	return fmt.Sprintf("https://oauth2.%s/token", resolved), nil
}

// ResolveUniverseDomain validates a datasource-configured universeDomain
// against the built-in allowlist (AllowedUniverseDomains).
//
// Because datasource jsonData is writable by Grafana users with
// datasources:write, arbitrary universeDomain values would redirect
// credentialed requests to untrusted hosts. Only "" (meaning the default
// googleapis.com) or an exact match in allowedUniverseDomains is permitted.
func ResolveUniverseDomain(configured string) (string, error) {
	if configured == "" {
		return "", nil
	}
	if !slices.Contains(allowedUniverseDomains, configured) {
		return "", newValidationError("universeDomain is restricted to: %s", strings.Join(allowedUniverseDomains, ", "))
	}
	return configured, nil
}

const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

var defaultAuthScopes = []string{"https://www.googleapis.com/auth/cloud-platform.read-only"}

// ProxyConfig holds the scoped Grafana SDK HTTP clients used for Google
// authentication requests (JWT, ADC/WIF, and service account impersonation)
// and link-local GCE metadata lookups, plus the gRPC dial option when Private
// Data Source Connect (PDC) is enabled.
type ProxyConfig struct {
	GRPCDialOption     grpc.DialOption
	HTTPClient         *http.Client
	MetadataHTTPClient *http.Client
}

// API implements the methods we need to query logs and list projects from GCP
type API interface {
	// ListLogs retrieves all logs matching some query filter up to the given limit
	ListLogs(context.Context, *Query) ([]*loggingpb.LogEntry, error)
	// TestConnection queries for any log from the given project
	TestConnection(ctx context.Context, projectID string) error
	// ListProjects returns the project IDs of all visible projects.
	// If query is non-empty it is forwarded to the Resource Manager search filter.
	ListProjects(ctx context.Context, query string) ([]string, error)
	// ProjectExists reports whether the project exists and is active
	ProjectExists(ctx context.Context, projectID string) (bool, error)
	// ListProjectBuckets returns all log buckets of a project
	ListProjectBuckets(ctx context.Context, projectId string) ([]string, error)
	// ListProjectBucketViews returns all views of a log bucket
	ListProjectBucketViews(ctx context.Context, projectId string, bucketId string) ([]string, error)
	// Close closes the underlying connection to the GCP API
	Close() error
}

// Client wraps a GCP logging client to fetch logs, a resourcemanager client
// to list projects, and a config client to get log bucket configurations
type Client struct {
	lClient      *logging.Client
	rClient      *resourcemanager.ProjectsClient
	configClient *logging.ConfigClient
}

// universeDomainOpts always sets the universe domain explicitly. Without the
// option, the Google client libraries fall back to the
// GOOGLE_CLOUD_UNIVERSE_DOMAIN environment variable of the plugin process.
func universeDomainOpts(universeDomain string) []option.ClientOption {
	if universeDomain == "" {
		universeDomain = DefaultUniverseDomain
	}
	return []option.ClientOption{option.WithUniverseDomain(universeDomain)}
}

func proxyGRPCOpts(proxyCfg *ProxyConfig) []option.ClientOption {
	if proxyCfg == nil || proxyCfg.GRPCDialOption == nil {
		return nil
	}
	return []option.ClientOption{option.WithGRPCDialOption(proxyCfg.GRPCDialOption)}
}

type metadataTokenProvider struct {
	client *metadata.Client
	scopes []string
}

// computeTokenMetadata is the token metadata cloud.google.com/go/auth sets on
// its own GCE metadata server tokens. The auth gRPC and HTTP transports skip
// their per-request universe-domain check for tokens marked this way, so
// without it every RPC would query the metadata server's universe domain.
var computeTokenMetadata = map[string]interface{}{
	"auth.google.tokenSource":    "compute-metadata",
	"auth.google.serviceAccount": "default",
}

// metadataUniverseDomainTimeout matches the timeout cloud.google.com/go/auth
// applies to universe domain lookups on the metadata server.
const metadataUniverseDomainTimeout = time.Second

func (p *metadataTokenProvider) Token(ctx context.Context) (*auth.Token, error) {
	suffix := "instance/service-accounts/default/token"
	if len(p.scopes) > 0 {
		v := url.Values{}
		v.Set("scopes", strings.Join(p.scopes, ","))
		suffix += "?" + v.Encode()
	}
	tokenJSON, err := p.client.GetWithContext(ctx, suffix)
	if err != nil {
		return nil, fmt.Errorf("metadata: cannot fetch token: %w", err)
	}
	var res struct {
		AccessToken  string `json:"access_token"`
		ExpiresInSec int    `json:"expires_in"`
		TokenType    string `json:"token_type"`
	}
	if err := json.Unmarshal([]byte(tokenJSON), &res); err != nil {
		return nil, fmt.Errorf("metadata: invalid token response: %w", err)
	}
	if res.AccessToken == "" || res.ExpiresInSec <= 0 {
		return nil, errors.New("metadata: incomplete token response")
	}
	return &auth.Token{
		Value:    res.AccessToken,
		Type:     res.TokenType,
		Expiry:   time.Now().Add(time.Duration(res.ExpiresInSec) * time.Second),
		Metadata: computeTokenMetadata,
	}, nil
}

// metadataUniverseDomainProvider reads the universe domain from the metadata
// server once and caches it (failed lookups are retried on the next call),
// like cloud.google.com/go/auth's own GCE universe domain provider.
type metadataUniverseDomainProvider struct {
	client *metadata.Client
	mu     sync.Mutex
	value  string
}

func (p *metadataUniverseDomainProvider) GetProperty(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.value != "" {
		return p.value, nil
	}
	ctx, cancel := context.WithTimeout(ctx, metadataUniverseDomainTimeout)
	defer cancel()
	ud, err := p.client.GetWithContext(ctx, "universe/universe-domain")
	if err != nil {
		var notDefined metadata.NotDefinedError
		if !errors.As(err, &notDefined) {
			return "", err
		}
		ud = ""
	}
	ud = strings.TrimSpace(ud)
	if ud == "" {
		ud = DefaultUniverseDomain
	}
	p.value = ud
	return ud, nil
}

func newMetadataCredentials(mc *metadata.Client, scopes []string) *auth.Credentials {
	tp := auth.NewCachedTokenProvider(&metadataTokenProvider{
		client: mc,
		scopes: slices.Clone(scopes),
	}, nil)
	return auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: tp,
		ProjectIDProvider: auth.CredentialsPropertyFunc(func(ctx context.Context) (string, error) {
			return mc.ProjectIDWithContext(ctx)
		}),
		UniverseDomainProvider: &metadataUniverseDomainProvider{client: mc},
	})
}

// usesCertificateCredentialSource reports whether credsJSON is an
// external_account (workload identity federation) configuration whose subject
// token is an X.509 workload certificate.
func usesCertificateCredentialSource(credsJSON []byte) bool {
	var f struct {
		Type             string `json:"type"`
		CredentialSource *struct {
			Certificate json.RawMessage `json:"certificate"`
		} `json:"credential_source"`
	}
	if err := json.Unmarshal(credsJSON, &f); err != nil {
		return false
	}
	if f.Type != string(credentials.ExternalAccount) || f.CredentialSource == nil {
		return false
	}
	cert := strings.TrimSpace(string(f.CredentialSource.Certificate))
	return cert != "" && cert != "null"
}

func proxyAuthCreds(jsonCreds []byte, universeDomain string, authHTTPClient, metadataHTTPClient *http.Client, scopes []string, useSelfSignedJWT bool) (*auth.Credentials, error) {
	detectOpts := &credentials.DetectOptions{
		Scopes:           scopes,
		Client:           authHTTPClient,
		UniverseDomain:   universeDomain,
		UseSelfSignedJWT: useSelfSignedJWT,
	}
	if jsonCreds != nil {
		return credentials.NewCredentialsFromJSON(credentials.ServiceAccount, jsonCreds, detectOpts)
	}
	creds, err := credentials.DetectDefault(detectOpts)
	if err != nil {
		return nil, err
	}
	// credentials.DetectDefault hardcodes UseDefaultClient: true on its GCE
	// metadata client (ignoring detectOpts.Client). When ADC resolves to the
	// compute metadata server (JSON is nil), replace it with a metadata.Client
	// backed by Grafana's SDK metadataHTTPClient so token fetches, project ID
	// lookups, and universe domain reads also use the SDK client.
	if creds.JSON() == nil {
		if metadataHTTPClient == nil {
			return nil, errors.New("metadata http client is required")
		}
		return newMetadataCredentials(metadata.NewClient(metadataHTTPClient), scopes), nil
	}
	// X.509 workload identity federation exchanges the workload certificate
	// with STS over mTLS. When DetectOptions.Client is set, the auth library
	// uses that client as is (without the certificate) for configurations that
	// use use_default_certificate_config, so rebuild these credentials without Client.
	if usesCertificateCredentialSource(creds.JSON()) {
		certOpts := *detectOpts
		certOpts.Client = nil
		return credentials.NewCredentialsFromJSON(credentials.ExternalAccount, creds.JSON(), &certOpts)
	}
	return creds, nil
}

// DefaultProject resolves the default GCP project from Application Default
// Credentials or the GCE metadata server using Grafana's SDK HTTP clients and
// verifies that a credential token can be obtained.
func DefaultProject(ctx context.Context, authHTTPClient, metadataHTTPClient *http.Client) (string, error) {
	if authHTTPClient == nil {
		return "", errors.New("auth http client is required")
	}
	if metadataHTTPClient == nil {
		return "", errors.New("metadata http client is required")
	}
	creds, err := proxyAuthCreds(nil, "", authHTTPClient, metadataHTTPClient, defaultAuthScopes, true)
	if err != nil {
		return "", err
	}
	tok, err := creds.Token(ctx)
	if err != nil {
		return "", err
	}
	if tok == nil || tok.Value == "" {
		return "", errors.New("credentials: failed to validate GCP credentials")
	}
	return creds.ProjectID(ctx)
}

// newClientFromOpts builds the three GCP clients that back Client. If any
// constructor fails, the previously-created clients are closed so we don't
// leak gRPC connections.
func newClientFromOpts(ctx context.Context, opts []option.ClientOption) (*Client, error) {
	lClient, err := logging.NewClient(ctx, opts...)
	if err != nil {
		return nil, err
	}
	rClient, err := resourcemanager.NewProjectsClient(ctx, opts...)
	if err != nil {
		lClient.Close()
		return nil, err
	}
	configClient, err := logging.NewConfigClient(ctx, opts...)
	if err != nil {
		rClient.Close()
		lClient.Close()
		return nil, err
	}
	return &Client{
		lClient:      lClient,
		rClient:      rClient,
		configClient: configClient,
	}, nil
}

// NewClient creates a new Client using jsonCreds for authentication
func NewClient(ctx context.Context, jsonCreds []byte, universeDomain string, proxyCfg *ProxyConfig) (*Client, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	if proxyCfg == nil || proxyCfg.HTTPClient == nil {
		return nil, errors.New("auth http client is required")
	}
	// Use self-signed JWTs (matching direct EnableJwtWithScope behavior) so
	// direct JWT+PDC avoids an extra 2LO round-trip to oauth2.googleapis.com.
	creds, err := proxyAuthCreds(jsonCreds, resolvedUD, proxyCfg.HTTPClient, nil, defaultAuthScopes, true)
	if err != nil {
		return nil, err
	}
	opts := []option.ClientOption{
		option.WithUserAgent("googlecloud-logging-datasource"),
		option.WithAuthCredentials(creds),
	}
	opts = append(opts, universeDomainOpts(resolvedUD)...)
	opts = append(opts, proxyGRPCOpts(proxyCfg)...)

	return newClientFromOpts(ctx, opts)
}

// NewClientWithGCE creates a new Client using GCE metadata / ADC for authentication
func NewClientWithGCE(ctx context.Context, universeDomain string, proxyCfg *ProxyConfig) (*Client, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	if proxyCfg == nil || proxyCfg.HTTPClient == nil {
		return nil, errors.New("auth http client is required")
	}
	if proxyCfg.MetadataHTTPClient == nil {
		return nil, errors.New("metadata http client is required")
	}
	// Self-signed JWTs only apply when ADC resolves to a service account
	// key file; they avoid a token request to oauth2.googleapis.com.
	creds, err := proxyAuthCreds(nil, resolvedUD, proxyCfg.HTTPClient, proxyCfg.MetadataHTTPClient, defaultAuthScopes, true)
	if err != nil {
		return nil, err
	}
	opts := []option.ClientOption{
		option.WithUserAgent("googlecloud-logging-datasource"),
		option.WithAuthCredentials(creds),
	}
	opts = append(opts, universeDomainOpts(resolvedUD)...)
	opts = append(opts, proxyGRPCOpts(proxyCfg)...)

	return newClientFromOpts(ctx, opts)
}

// NewImpersonationTokenSource builds the OAuth2 token source used for service
// account impersonation, routing token and IAMCredentials HTTP calls through
// proxyCfg.HTTPClient (and metadata calls through proxyCfg.MetadataHTTPClient
// when jsonCreds is nil).
func NewImpersonationTokenSource(ctx context.Context, jsonCreds []byte, impersonateSA string, universeDomain string, proxyCfg *ProxyConfig) (oauth2.TokenSource, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	if impersonateSA == "" {
		return nil, newValidationError("impersonate: a target service account must be provided")
	}
	if proxyCfg == nil || proxyCfg.HTTPClient == nil {
		return nil, errors.New("auth http client is required")
	}
	if proxyCfg.HTTPClient.Transport == nil {
		return nil, errors.New("auth http client transport is required")
	}
	if jsonCreds == nil && proxyCfg.MetadataHTTPClient == nil {
		return nil, errors.New("metadata http client is required")
	}

	baseCreds, credErr := proxyAuthCreds(jsonCreds, resolvedUD, proxyCfg.HTTPClient, proxyCfg.MetadataHTTPClient, []string{cloudPlatformScope}, false)
	if credErr != nil {
		return nil, credErr
	}
	baseAuthOpts := append([]option.ClientOption{
		option.WithAuthCredentials(baseCreds),
		option.WithScopes(cloudPlatformScope),
	}, universeDomainOpts(resolvedUD)...)
	authTransport, transportErr := htransport.NewTransport(ctx, proxyCfg.HTTPClient.Transport, baseAuthOpts...)
	if transportErr != nil {
		return nil, transportErr
	}
	// Preserve Grafana's SDK HTTP client settings (timeout, redirect policy,
	// underlying transport/TLS/PDC) while layering base credential auth.
	impHTTPClient := *proxyCfg.HTTPClient
	impHTTPClient.Transport = authTransport

	impersonateOpts := append([]option.ClientOption{
		option.WithHTTPClient(&impHTTPClient),
	}, universeDomainOpts(resolvedUD)...)

	return impersonate.CredentialsTokenSource(ctx, impersonate.CredentialsConfig{
		TargetPrincipal: impersonateSA,
		Scopes:          defaultAuthScopes,
	}, impersonateOpts...)
}

// NewClientWithImpersonation creates a new Client using service account impersonation
func NewClientWithImpersonation(ctx context.Context, jsonCreds []byte, impersonateSA string, universeDomain string, proxyCfg *ProxyConfig) (*Client, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	ts, err := NewImpersonationTokenSource(ctx, jsonCreds, impersonateSA, resolvedUD, proxyCfg)
	if err != nil {
		return nil, err
	}

	opts := append([]option.ClientOption{
		option.WithTokenSource(ts),
		option.WithUserAgent("googlecloud-logging-datasource"),
	}, universeDomainOpts(resolvedUD)...)
	opts = append(opts, proxyGRPCOpts(proxyCfg)...)

	return newClientFromOpts(ctx, opts)
}

// NewClientWithAccessToken creates a new Client using an access token for authentication.
// Since the datasource is re-created whenever the token changes, we can treat this token as static.
func NewClientWithAccessToken(ctx context.Context, accessToken string, universeDomain string, proxyCfg *ProxyConfig) (*Client, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: accessToken})

	opts := append([]option.ClientOption{
		option.WithTokenSource(ts),
		option.WithUserAgent("googlecloud-logging-datasource"),
	}, universeDomainOpts(resolvedUD)...)
	opts = append(opts, proxyGRPCOpts(proxyCfg)...)

	return newClientFromOpts(ctx, opts)
}

// NewClientWithPassThrough creates a new Client using OAuth browser credentials
func NewClientWithPassThrough(ctx context.Context, headers map[string]string, universeDomain string, proxyCfg *ProxyConfig) (*Client, error) {
	resolvedUD, err := ResolveUniverseDomain(universeDomain)
	if err != nil {
		return nil, err
	}
	token, found := strings.CutPrefix(headers["Authorization"], "Bearer ")
	if !found || token == "" {
		return nil, newValidationError("missing or invalid Authorization header")
	}

	opts := append([]option.ClientOption{
		option.WithTokenSource(
			oauth2.StaticTokenSource(&oauth2.Token{
				AccessToken: token,
			}),
		),
		option.WithUserAgent("googlecloud-logging-datasource"),
	}, universeDomainOpts(resolvedUD)...)
	opts = append(opts, proxyGRPCOpts(proxyCfg)...)

	return newClientFromOpts(ctx, opts)
}

// Close closes the underlying connection to the GCP API
func (c *Client) Close() error {
	c.rClient.Close()
	c.configClient.Close()
	return c.lClient.Close()
}

// Query is the information from a Grafana query needed to query GCP for logs
type Query struct {
	ProjectID string
	BucketId  string
	ViewId    string
	Filter    string
	Limit     int64
	TimeRange struct {
		From string
		To   string
	}
}

// String is the query formatted for querying GCP
// It is the query text, with the time range constraints appended.
//
// No parentheses are needed around the user's filter: in the Logging query
// language OR binds tighter than AND, so `a OR b AND timestamp >= x` already
// groups as `(a OR b) AND timestamp >= x`.
//
// An empty filter yields just the time range; a leading `AND` is rejected by
// the API as an unparseable filter.
func (q *Query) String() string {
	timeRange := fmt.Sprintf(`timestamp >= "%s" AND timestamp <= "%s"`, q.TimeRange.From, q.TimeRange.To)
	filter := strings.TrimSpace(q.Filter)
	if filter == "" {
		return timeRange
	}
	return filter + " AND " + timeRange
}

// ListProjects returns the project IDs of all visible projects.
// If query is non-empty it is forwarded to the Resource Manager search filter
// (e.g. "id:*term* OR name:*term*"). Results are capped at maxProjects.
const maxProjects = 100

func (c *Client) ListProjects(ctx context.Context, query string) ([]string, error) {
	filter := ""
	if query != "" {
		filter = fmt.Sprintf("id:*%s* OR name:*%s*", query, query)
	}

	projectIDs := []string{}
	req := &resourcemanagerpb.SearchProjectsRequest{
		Query:    filter,
		PageSize: maxProjects,
	}
	it := c.rClient.SearchProjects(ctx, req)
	for {
		project, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		if project.State != resourcemanagerpb.Project_ACTIVE {
			continue
		}
		projectIDs = append(projectIDs, project.ProjectId)
		if len(projectIDs) >= maxProjects {
			break
		}
	}
	return projectIDs, nil
}

// ProjectExists reports whether the project exists and is active.
// Resource Manager returns PermissionDenied for unknown projects, so it is treated as not found.
func (c *Client) ProjectExists(ctx context.Context, projectID string) (bool, error) {
	project, err := c.rClient.GetProject(ctx, &resourcemanagerpb.GetProjectRequest{Name: "projects/" + projectID})
	if err != nil {
		switch status.Code(err) {
		case codes.NotFound, codes.PermissionDenied, codes.InvalidArgument:
			return false, nil
		}
		return false, err
	}
	return project.State == resourcemanagerpb.Project_ACTIVE, nil
}

// ListProjectBucketsViews returns all views of a log bucket
func (c *Client) ListProjectBucketViews(ctx context.Context, projectId string, bucketId string) ([]string, error) {
	views := []string{""}

	req := &loggingpb.ListViewsRequest{
		// See https://pkg.go.dev/cloud.google.com/go/logging/apiv2/loggingpb#ListViewsRequest
		Parent: fmt.Sprintf("projects/%s/locations/%s", projectId, bucketId),
	}
	it := c.configClient.ListViews(ctx, req)
	for {
		resp, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		// See response format: https://cloud.google.com/logging/docs/reference/v2/rest/v2/billingAccounts.locations.buckets.views#LogView
		view := strings.Split(resp.Name, "/")
		// Append `my-view` for `projects/my-project/locations/global/buckets/my-bucket/views/my-view`
		views = append(views, view[len(view)-1])
	}

	return views, nil
}

// ListProjectBuckets returns all log buckets of a project
func (c *Client) ListProjectBuckets(ctx context.Context, projectId string) ([]string, error) {
	buckets := []string{""}

	req := &loggingpb.ListBucketsRequest{
		// Request struct fields. Using '-' to get the full list
		// See https://pkg.go.dev/cloud.google.com/go/logging/apiv2/loggingpb#ListBucketsRequest
		Parent: fmt.Sprintf("projects/%s/locations/-", projectId),
	}
	it := c.configClient.ListBuckets(ctx, req)
	for {
		resp, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		// See response format: https://cloud.google.com/logging/docs/reference/v2/rest/v2/billingAccounts.locations.buckets#LogBucket
		bucket := strings.Split(resp.Name, "/")
		// Get `global/buckets/my-bucket` for `projects/my-project/locations/global/buckets/my-bucket`
		buckets = append(buckets, strings.Join(bucket[3:], "/"))
	}

	return buckets, nil
}

// TestConnection queries for any log from the given project
func (c *Client) TestConnection(ctx context.Context, projectID string) error {
	start := time.Now()

	listCtx, cancel := context.WithTimeout(ctx, time.Duration(testConnectionTimeout))

	defer func() {
		cancel()
		log.DefaultLogger.Debug("Finished testConnection", "duration", time.Since(start).String())
	}()

	it := c.lClient.ListLogEntries(listCtx, &loggingpb.ListLogEntriesRequest{
		ResourceNames: []string{legacyProjectResourceName(projectID)},
		PageSize:      1,
	})

	if listCtx.Err() != nil {
		return ErrTimeout
	}

	entry, err := it.Next()
	if err == iterator.Done {
		return ErrNoEntries
	}
	if err == context.DeadlineExceeded {
		return ErrTimeout
	}
	if err != nil {
		return fmt.Errorf("list entries: %w", err)
	}
	if entry == nil {
		return ErrNoEntries
	}

	return nil
}

// ListLogs retrieves all logs matching some query filter up to the given limit
func (c *Client) ListLogs(ctx context.Context, q *Query) ([]*loggingpb.LogEntry, error) {
	// Never exceed the maximum page size
	pageSize := int32(math.Min(float64(q.Limit), 1000))

	resourceName := []string{}
	if q.BucketId == "" {
		resourceName = append(resourceName, legacyProjectResourceName(q.ProjectID))
	} else {
		resourceName = append(resourceName, projectResourceName(q.ProjectID, q.BucketId, q.ViewId))
	}

	req := loggingpb.ListLogEntriesRequest{
		ResourceNames: resourceName,
		Filter:        q.String(),
		OrderBy:       "timestamp desc",
		PageSize:      pageSize,
	}

	start := time.Now()
	defer func() {
		log.DefaultLogger.Debug("Finished listing logs", "duration", time.Since(start).String())
	}()

	it := c.lClient.ListLogEntries(ctx, &req)
	if it == nil {
		return nil, errors.New("nil response")
	}

	var i int64
	entries := []*loggingpb.LogEntry{}
	for {
		resp, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			LogSanitizedError("error getting page", err, "failed to list logs")
			return nil, err
		}

		entries = append(entries, resp)
		i++
		if i >= q.Limit {
			break
		}
	}
	return entries, nil
}

func legacyProjectResourceName(projectID string) string {
	return fmt.Sprintf("projects/%s", projectID)
}

func projectResourceName(projectId string, bucketId string, viewId string) string {
	if viewId != "" {
		return fmt.Sprintf("projects/%s/locations/%s/views/%s", projectId, bucketId, viewId)
	} else {
		// Use default `_AllLogs` view
		return fmt.Sprintf("projects/%s/locations/%s/views/_AllLogs", projectId, bucketId)
	}
}
