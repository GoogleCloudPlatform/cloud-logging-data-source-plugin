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

package plugin

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/cloud-logging-data-source-plugin/pkg/plugin/cloudlogging"
	"github.com/grafana/grafana-google-sdk-go/pkg/utils"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/grafana/grafana-plugin-sdk-go/backend/instancemgmt"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/grafana/grafana-plugin-sdk-go/backend/proxy"
	"github.com/grafana/grafana-plugin-sdk-go/data"
	"github.com/grafana/grafana-plugin-sdk-go/experimental/featuretoggles"
	golangproxy "golang.org/x/net/proxy"
	"google.golang.org/grpc"
)

// Make sure CloudLoggingDatasource implements required interfaces
var (
	_                     backend.QueryDataHandler      = (*CloudLoggingDatasource)(nil)
	_                     backend.CheckHealthHandler    = (*CloudLoggingDatasource)(nil)
	_                     instancemgmt.InstanceDisposer = (*CloudLoggingDatasource)(nil)
	errMissingCredentials                               = errors.New("missing credentials")
	errMissingAccessToken                               = errors.New("missing access token")
)

const (
	gceAuthentication              = "gce"
	jwtAuthentication              = "jwt"
	accessTokenAuthentication      = "accessToken"
	accessTokenKey                 = "accessToken"
	oauthpassthroughAuthentication = "oauthPassthrough"
	metadataDialTimeout            = 2 * time.Second
	metadataRequestTimeout         = 5 * time.Second
)

// gceDefaultProject resolves the default project from Application Default
// Credentials (on GCE, the metadata server). It is a variable so tests can stub it.
var gceDefaultProject = cloudlogging.DefaultProject

// config is the fields parsed from the front end
type config struct {
	AuthType                    string `json:"authenticationType"`
	ClientEmail                 string `json:"clientEmail"`
	DefaultProject              string `json:"defaultProject"`
	TokenURI                    string `json:"tokenUri"`
	ServiceAccountToImpersonate string `json:"serviceAccountToImpersonate"`
	UsingImpersonation          bool   `json:"usingImpersonation"`
	OAuthPassThru               bool   `json:"oauthPassThru"`
	UniverseDomain              string `json:"universeDomain"`
}

// toServiceAccountJSON creates the serviceAccountJSON bytes from the config
// fields. token_uri is pinned to the allowlisted universe's OAuth2 endpoint so
// a user with datasources:write cannot redirect SA-signed JWT assertions to an
// arbitrary host.
func (c config) toServiceAccountJSON(privateKey string) ([]byte, error) {
	resolvedUD, tokenURI, err := c.validateEndpoints()
	if err != nil {
		return nil, err
	}
	return json.Marshal(serviceAccountJSON{
		Type:           "service_account",
		ProjectID:      c.DefaultProject,
		PrivateKey:     privateKey,
		ClientEmail:    c.ClientEmail,
		TokenURI:       tokenURI,
		UniverseDomain: resolvedUD,
	})
}

// validateEndpoints rejects jsonData endpoint values that could cause Google
// client libraries to send credentials to an untrusted host. jsonData is
// writable by any Grafana user with datasources:write, so universeDomain must
// be empty or in cloudlogging.AllowedUniverseDomains, and tokenUri must be
// empty or the matching https://oauth2.<universeDomain>/token endpoint.
func (c config) validateEndpoints() (resolvedUD string, tokenURI string, err error) {
	resolvedUD, err = cloudlogging.ResolveUniverseDomain(c.UniverseDomain)
	if err != nil {
		return "", "", err
	}
	tokenURI, err = cloudlogging.AllowedTokenURI(resolvedUD)
	if err != nil {
		return "", "", err
	}
	if c.TokenURI != "" && c.TokenURI != tokenURI {
		return "", "", fmt.Errorf("tokenUri is restricted to %q", tokenURI)
	}
	return resolvedUD, tokenURI, nil
}

// serviceAccountJSON is the expected structure of a GCP Service Account credentials file
// We mainly want to be able to pull out ProjectID to use as a default
type serviceAccountJSON struct {
	Type           string `json:"type"`
	ProjectID      string `json:"project_id"`
	PrivateKey     string `json:"private_key"`
	ClientEmail    string `json:"client_email"`
	TokenURI       string `json:"token_uri"`
	UniverseDomain string `json:"universe_domain,omitempty"`
}

// NewCloudLoggingDatasource creates a new datasource instance.
func NewCloudLoggingDatasource(ctx context.Context, settings backend.DataSourceInstanceSettings) (instancemgmt.Instance, error) {
	var conf config
	if err := json.Unmarshal(settings.JSONData, &conf); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}

	if conf.AuthType == "" {
		conf.AuthType = jwtAuthentication
	}

	resolvedUD, _, err := conf.validateEndpoints()
	if err != nil {
		return nil, err
	}
	conf.UniverseDomain = resolvedUD

	// Read the private key the same way the other Google data sources do
	// (grafana-google-sdk-go): from `privateKeyPath` if set, else from the
	// `privateKey` secret, with literal `\n` sequences turned into newlines.
	// Provisioned keys (YAML, Terraform, env vars) often arrive with the
	// escapes intact, which the credentials parser rejects (#76, #202).
	privateKey, err := utils.GetPrivateKey(&settings)
	if err != nil {
		return nil, setupError("read private key", err, privateKeyReadErrorMessage)
	}

	// Only auto-switch to accessToken if the auth type is jwt (the default) and
	// no JWT private key was provided. This preserves backward compat for
	// pre-dropdown users (v1.5.0) who only set an access token, without hijacking
	// explicitly-chosen auth types like GCE or OAuth.
	if conf.AuthType == jwtAuthentication && privateKey == "" {
		if accessToken, ok := settings.DecryptedSecureJSONData[accessTokenKey]; ok && accessToken != "" {
			conf.AuthType = accessTokenAuthentication
		}
	}

	proxyCfg, err := buildProxyConfig(ctx, settings)
	if err != nil {
		return nil, setupError("configure proxy", err, httpSettingsErrorMessage)
	}

	oauthPassThrough := false

	var client_err error
	var client *cloudlogging.Client

	switch conf.AuthType {
	case jwtAuthentication:
		if privateKey == "" {
			return nil, errMissingCredentials
		}

		serviceAccount, err := conf.toServiceAccountJSON(privateKey)
		if err != nil {
			return nil, setupError("create credentials", err, clientInitErrorMessage)
		}

		if conf.UsingImpersonation {
			client, client_err = cloudlogging.NewClientWithImpersonation(context.TODO(), serviceAccount, conf.ServiceAccountToImpersonate, conf.UniverseDomain, proxyCfg)
		} else {
			client, client_err = cloudlogging.NewClient(context.TODO(), serviceAccount, conf.UniverseDomain, proxyCfg)
		}
	case gceAuthentication:
		if conf.UsingImpersonation {
			client, client_err = cloudlogging.NewClientWithImpersonation(context.TODO(), nil, conf.ServiceAccountToImpersonate, conf.UniverseDomain, proxyCfg)
		} else {
			client, client_err = cloudlogging.NewClientWithGCE(context.TODO(), conf.UniverseDomain, proxyCfg)
		}
	case accessTokenAuthentication:
		accessToken, ok := settings.DecryptedSecureJSONData[accessTokenKey]
		if !ok || accessToken == "" {
			return nil, errMissingAccessToken
		}
		client, client_err = cloudlogging.NewClientWithAccessToken(context.TODO(), accessToken, conf.UniverseDomain, proxyCfg)
	case oauthpassthroughAuthentication:
		oauthPassThrough = true
	default:
		return nil, fmt.Errorf("unknown authentication type: %s", conf.AuthType)
	}

	if client_err != nil {
		return nil, setupError("create client", client_err, clientInitErrorMessage)
	}

	// Avoid boxing a typed-nil *cloudlogging.Client into the cloudlogging.API
	// interface (e.g. under oauthPassthrough), which would make d.client != nil
	// true and panic in Dispose() when calling d.client.Close().
	var apiClient cloudlogging.API
	if client != nil {
		apiClient = client
	}

	return &CloudLoggingDatasource{
		client:           apiClient,
		oauthPassThrough: oauthPassThrough,
		universeDomain:   conf.UniverseDomain,
		proxyCfg:         proxyCfg,
	}, nil
}

// setupError returns a datasource creation error that carries only a sanitized
// message. Creating a datasource sends nothing to Google, so when that message
// is a generic one, the cause is a local settings or file error (for example a
// missing credentials file or bad proxy settings). It is logged here because
// nothing else would report it. Private key parsing errors have their own
// message and are never logged as is.
func setupError(step string, err error, fallback string) error {
	msg := cloudlogging.SanitizeError(err, fallback)
	if msg == fallback || msg == cloudlogging.AuthErrorMessage {
		log.DefaultLogger.Error("failed to set up the data source", "step", step, "error", localErrorCause(err))
	}
	return fmt.Errorf("%s: %s", step, msg)
}

// localErrorCause returns the text of a datasource creation error for the server
// log. File errors quote the configured path, which is the secret itself when a
// key was pasted where its path belongs, so only the system's reason is kept.
func localErrorCause(err error) string {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return "cannot read the configured file: " + pathErr.Err.Error()
	}
	return err.Error()
}

// contextWithoutProxyConfig returns ctx with the server-level Secure SOCKS
// Proxy enablement key stripped so settings.HTTPClientOptions does not parse or
// fail on malformed server proxy settings when PDC is not enabled for this
// datasource.
func contextWithoutProxyConfig(ctx context.Context) context.Context {
	cfg := backend.GrafanaConfigFromContext(ctx)
	if cfg == nil {
		return ctx
	}
	src := cfg.Config()
	if len(src) == 0 {
		return ctx
	}
	copied := make(map[string]string, len(src))
	for k, v := range src {
		if k == proxy.PluginSecureSocksProxyEnabled {
			continue
		}
		copied[k] = v
	}
	return backend.WithGrafanaConfig(ctx, backend.NewGrafanaCfg(copied))
}

// credentialClientMiddlewares returns the SDK default middlewares without
// ContextualMiddleware (and without BasicAuth, CustomHeaders, or
// ResponseLimit; auth/headers are intentionally excluded, and Google's
// auth/oauth2/impersonate libraries already bound response reads). Middlewares
// attached to a request context, such as the SDK's HAR capture for Grafana
// diagnostics bundles, record request and response bodies, and credential
// traffic must never reach them: token responses carry access tokens, and user
// credential refresh requests carry the refresh token and client secret.
func credentialClientMiddlewares() []httpclient.Middleware {
	return []httpclient.Middleware{
		httpclient.TracingMiddleware(nil),
		httpclient.DataSourceMetricsMiddleware(),
		httpclient.UserAgentMiddleware(),
		httpclient.ErrorSourceMiddleware(),
	}
}

// idleClosingTransport lets http.Client.CloseIdleConnections reach the SDK
// client's underlying *http.Transport: the SDK middleware chain (a
// RoundTripperFunc) does not implement CloseIdleConnections itself.
type idleClosingTransport struct {
	http.RoundTripper
	base *http.Transport
}

func (t *idleClosingTransport) CloseIdleConnections() {
	t.base.CloseIdleConnections()
}

// newCredentialHTTPClient builds a Grafana SDK HTTP client for credential and
// metadata traffic with credentialClientMiddlewares.
func newCredentialHTTPClient(opts httpclient.Options) (*http.Client, error) {
	opts.Middlewares = credentialClientMiddlewares()
	var base *http.Transport
	configure := opts.ConfigureTransport
	opts.ConfigureTransport = func(o httpclient.Options, transport *http.Transport) {
		if configure != nil {
			configure(o, transport)
		}
		base = transport
	}
	client, err := httpclient.New(opts)
	if err != nil {
		return nil, err
	}
	if base != nil {
		client.Transport = &idleClosingTransport{RoundTripper: client.Transport, base: base}
	}
	return client, nil
}

// buildMetadataHTTPClient builds the Grafana SDK HTTP client used for
// link-local GCE metadata server lookups (169.254.169.254). Timeouts are capped
// to fail fast on non-GCE hosts, and both PDC (ProxyOptions) and HTTP_PROXY are
// disabled, matching cloud.google.com/go/compute/metadata's defaults.
func buildMetadataHTTPClient(httpOpts httpclient.Options) (*http.Client, error) {
	timeouts := httpclient.DefaultTimeoutOptions
	if httpOpts.Timeouts != nil {
		timeouts = *httpOpts.Timeouts
	}
	if timeouts.DialTimeout == 0 || timeouts.DialTimeout > metadataDialTimeout {
		timeouts.DialTimeout = metadataDialTimeout
	}
	if timeouts.Timeout == 0 || timeouts.Timeout > metadataRequestTimeout {
		timeouts.Timeout = metadataRequestTimeout
	}
	return newCredentialHTTPClient(httpclient.Options{
		Timeouts: &timeouts,
		ConfigureTransport: func(_ httpclient.Options, transport *http.Transport) {
			transport.Proxy = nil
		},
	})
}

// buildProxyConfig builds the scoped Grafana SDK HTTP client used for Google
// authentication requests (JWT, GCE/ADC, and service account impersonation),
// and adds gRPC/HTTP Secure SOCKS Proxy (Private Data Source Connect / PDC)
// settings when PDC is enabled on both the Grafana instance and this data
// source.
func buildProxyConfig(ctx context.Context, settings backend.DataSourceInstanceSettings) (*cloudlogging.ProxyConfig, error) {
	var dsProxy struct {
		EnableSecureSocksProxy bool `json:"enableSecureSocksProxy"`
	}
	if len(settings.JSONData) > 0 {
		if err := json.Unmarshal(settings.JSONData, &dsProxy); err != nil {
			return nil, err
		}
	}

	var grpcDialOpt grpc.DialOption
	usePDC := false
	if dsProxy.EnableSecureSocksProxy {
		proxyClient, err := settings.ProxyClient(ctx)
		if err != nil {
			return nil, err
		}
		if !proxyClient.SecureSocksProxyEnabled() {
			log.DefaultLogger.Warn("Secure SOCKS Proxy is enabled on the data source, but disabled on the Grafana instance; connecting directly")
		} else {
			socksDialer, err := proxyClient.NewSecureSocksProxyContextDialer()
			if err != nil {
				return nil, fmt.Errorf("create secure socks proxy dialer: %w", err)
			}
			grpcDialOpt = grpc.WithContextDialer(func(dialCtx context.Context, addr string) (net.Conn, error) {
				if ctxDialer, ok := socksDialer.(golangproxy.ContextDialer); ok {
					return ctxDialer.DialContext(dialCtx, "tcp", addr)
				}
				return socksDialer.Dial("tcp", addr)
			})
			usePDC = true
		}
	}

	// When PDC is not active, skip parsing server-level proxy keys so malformed
	// proxy settings never break datasources that have not enabled PDC.
	httpCtx := ctx
	if !usePDC {
		httpCtx = contextWithoutProxyConfig(ctx)
	}
	httpOpts, err := settings.HTTPClientOptions(httpCtx)
	if err != nil {
		return nil, fmt.Errorf("get http client options: %w", err)
	}
	// Scope the auth HTTP client strictly to timeouts, optional PDC proxy, and
	// server TLS 1.3 policy so datasource BasicAuth, custom HTTP headers, or
	// tlsSkipVerify never apply to Google OAuth2 / IAMCredentials token requests.
	authHTTPOpts := httpclient.Options{
		Timeouts: httpOpts.Timeouts,
	}
	if usePDC {
		authHTTPOpts.ProxyOptions = httpOpts.ProxyOptions
	}
	if cfg := backend.GrafanaConfigFromContext(ctx); cfg != nil && cfg.FeatureToggles().IsEnabled(featuretoggles.PluginsForceTLS13) {
		authHTTPOpts.TLS = &httpclient.TLSOptions{
			MinVersion: tls.VersionTLS13,
			MaxVersion: tls.VersionTLS13,
		}
	}
	httpClient, err := newCredentialHTTPClient(authHTTPOpts)
	if err != nil {
		return nil, fmt.Errorf("create auth http client: %w", err)
	}
	metadataHTTPClient, err := buildMetadataHTTPClient(httpOpts)
	if err != nil {
		return nil, fmt.Errorf("create metadata http client: %w", err)
	}

	return &cloudlogging.ProxyConfig{
		GRPCDialOption:     grpcDialOpt,
		HTTPClient:         httpClient,
		MetadataHTTPClient: metadataHTTPClient,
	}, nil
}

// CloudLoggingDatasource is an example datasource which can respond to data queries, reports
// its health and has streaming skills.
type CloudLoggingDatasource struct {
	client           cloudlogging.API
	oauthPassThrough bool
	universeDomain   string
	proxyCfg         *cloudlogging.ProxyConfig
}

// Dispose here tells plugin SDK that plugin wants to clean up resources when a new instance
// created. As soon as datasource settings change detected by SDK old datasource instance will
// be disposed and a new one will be created using NewSampleDatasource factory function.
func (d *CloudLoggingDatasource) Dispose() {
	if d.client != nil {
		if err := d.client.Close(); err != nil {
			cloudlogging.LogSanitizedError("failed closing client", err, defaultErrorMessage)
		}
	}
	if d.proxyCfg != nil {
		if d.proxyCfg.HTTPClient != nil {
			d.proxyCfg.HTTPClient.CloseIdleConnections()
		}
		if d.proxyCfg.MetadataHTTPClient != nil {
			d.proxyCfg.MetadataHTTPClient.CloseIdleConnections()
		}
	}
}

func (d *CloudLoggingDatasource) resolveGCEDefaultProject(ctx context.Context) (string, error) {
	var authClient, metaClient *http.Client
	if d.proxyCfg != nil {
		authClient = d.proxyCfg.HTTPClient
		metaClient = d.proxyCfg.MetadataHTTPClient
	}
	return gceDefaultProject(ctx, authClient, metaClient)
}

// jsonErrorBody returns a JSON-encoded body with a "message" field so that
// Grafana's frontend can surface the actual error text instead of the generic
// "Unexpected error" fallback.
func jsonErrorBody(msg string) []byte {
	b, _ := json.Marshal(map[string]string{"message": msg})
	return b
}

// CallResource fetches some resource from GCP using the data source's credentials
// Currently limited resources are fetched, other requests receive a 404
func (d *CloudLoggingDatasource) CallResource(ctx context.Context, req *backend.CallResourceRequest, sender backend.CallResourceResponseSender) error {
	// log.DefaultLogger.Info("CallResource called")

	client := d.client

	if d.oauthPassThrough {
		headers := make(map[string]string)
		for k, v := range req.Headers {
			if strings.EqualFold(k, "Authorization") {
				headers["Authorization"] = v[0]
				break
			}
		}
		oauthClient, err := d.CreateOauthClient(ctx, headers)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitizeErrorMessage(err)),
			})
		}

		client = oauthClient
		defer client.Close()
	}

	var body []byte

	// Right now we only support calls to the following:
	//`/gceDefaultProject`
	//`/projects`
	//`/projectExists`
	//`/logBuckets`
	//`/logViews`
	resource := strings.ToLower(req.Path)

	if resource == "gcedefaultproject" {
		proj, err := d.resolveGCEDefaultProject(ctx)
		if err != nil {
			sanitized := cloudlogging.LogSanitizedError("problem getting GCE default project", err, gceDefaultProjectErrorMessage)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitized),
			})
		}
		body, err = json.Marshal(proj)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusInternalServerError,
				Body:   jsonErrorBody("Unable to create response"),
			})
		}
	} else if resource == "projects" {
		reqUrl, err := url.Parse(req.URL)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadRequest,
				Body:   jsonErrorBody("Invalid request URL"),
			})
		}
		searchQuery := reqUrl.Query().Get("query")

		projects, err := client.ListProjects(ctx, searchQuery)
		if err != nil {
			sanitized := cloudlogging.LogSanitizedError("problem listing projects", err, defaultErrorMessage)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitized),
			})
		}

		body, err = json.Marshal(projects)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusInternalServerError,
				Body:   jsonErrorBody("Unable to create response"),
			})
		}
	} else if resource == "projectexists" {
		reqUrl, err := url.Parse(req.URL)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadRequest,
				Body:   jsonErrorBody("Invalid request URL"),
			})
		}
		projectID := reqUrl.Query().Get("ProjectId")
		if projectID == "" {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadRequest,
				Body:   jsonErrorBody("Missing required parameter: ProjectId"),
			})
		}

		exists, err := client.ProjectExists(ctx, projectID)
		if err != nil {
			sanitized := cloudlogging.LogSanitizedError("problem checking project", err, defaultErrorMessage)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitized),
			})
		}

		body, err = json.Marshal(exists)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusInternalServerError,
				Body:   jsonErrorBody("Unable to create response"),
			})
		}
	} else if resource == "logbuckets" {
		reqUrl, err := url.Parse(req.URL)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadRequest,
				Body:   jsonErrorBody("Invalid request URL"),
			})
		}
		params, _ := url.ParseQuery(reqUrl.RawQuery)

		if params.Get("ProjectId") == "" {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadRequest,
				Body:   jsonErrorBody("Missing required parameter: ProjectId"),
			})
		}

		bucketNames, err := client.ListProjectBuckets(ctx, params.Get("ProjectId"))
		if err != nil {
			sanitized := cloudlogging.LogSanitizedError("problem listing log buckets", err, defaultErrorMessage)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitized),
			})
		}

		body, err = json.Marshal(bucketNames)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusInternalServerError,
				Body:   jsonErrorBody("Unable to create response"),
			})
		}
	} else if resource == "logviews" {
		reqUrl, err := url.Parse(req.URL)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadRequest,
				Body:   jsonErrorBody("Invalid request URL"),
			})
		}
		params, _ := url.ParseQuery(reqUrl.RawQuery)

		if params.Get("ProjectId") == "" {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadRequest,
				Body:   jsonErrorBody("Missing required parameter: ProjectId"),
			})
		}
		if params.Get("BucketId") == "" {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadRequest,
				Body:   jsonErrorBody("Missing required parameter: BucketId"),
			})
		}

		views, err := client.ListProjectBucketViews(ctx, params.Get("ProjectId"), params.Get("BucketId"))
		if err != nil {
			sanitized := cloudlogging.LogSanitizedError("problem listing log views", err, defaultErrorMessage)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitized),
			})
		}

		body, err = json.Marshal(views)
		if err != nil {
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusInternalServerError,
				Body:   jsonErrorBody("Unable to create response"),
			})
		}
	} else {
		return sender.Send(&backend.CallResourceResponse{
			Status: http.StatusNotFound,
			Body:   jsonErrorBody("No such path"),
		})
	}
	return sender.Send(&backend.CallResourceResponse{
		Status: http.StatusOK,
		Body:   body,
	})

}

// QueryData handles multiple queries and returns multiple responses.
// req contains the queries []DataQuery (where each query contains RefID as a unique identifier).
// The QueryDataResponse contains a map of RefID to the response for each query, and each response
// contains Frames ([]*Frame).
func (d *CloudLoggingDatasource) QueryData(ctx context.Context, req *backend.QueryDataRequest) (*backend.QueryDataResponse, error) {
	// log.DefaultLogger.Info("QueryData called")
	client := d.client

	if d.oauthPassThrough {
		oauthClient, err := d.CreateOauthClient(ctx, req.Headers)
		if err != nil {
			response := backend.NewQueryDataResponse()
			for _, q := range req.Queries {
				response.Responses[q.RefID] = backend.DataResponse{
					Error: fmt.Errorf("%s", sanitizeErrorMessage(err)),
				}
			}
			return response, nil
		}
		client = oauthClient
		defer client.Close()
	}

	// create response struct
	response := backend.NewQueryDataResponse()

	// loop over queries and execute them individually.
	for _, q := range req.Queries {
		res := d.query(ctx, req.PluginContext, q, client)

		// save the response in a hashmap
		// based on with RefID as identifier
		response.Responses[q.RefID] = res
	}

	return response, nil
}

// queryModel is the fields needed to query from Grafana
type queryModel struct {
	QueryText string `json:"queryText,omitempty"`
	Query     string `json:"query,omitempty"`
	ProjectID string `json:"projectId"`
	BucketId  string `json:"bucketId"`
	ViewId    string `json:"viewId"`
}

func (d *CloudLoggingDatasource) query(ctx context.Context, pCtx backend.PluginContext, query backend.DataQuery, client cloudlogging.API) backend.DataResponse {
	response := backend.DataResponse{}

	var q queryModel
	response.Error = json.Unmarshal(query.JSON, &q)
	if response.Error != nil {
		return response
	}

	var qstr string
	if q.QueryText != "" {
		qstr = q.QueryText
	} else if q.Query != "" {
		qstr = q.Query
	}
	clientRequest := cloudlogging.Query{
		ProjectID: q.ProjectID,
		BucketId:  q.BucketId,
		ViewId:    q.ViewId,
		Filter:    qstr,
		Limit:     query.MaxDataPoints,
		TimeRange: struct {
			From string
			To   string
		}{
			From: query.TimeRange.From.Format(time.RFC3339),
			To:   query.TimeRange.To.Format(time.RFC3339),
		},
	}

	logs, err := client.ListLogs(ctx, &clientRequest)
	if err != nil {
		response.Error = fmt.Errorf("query: %s", sanitizeQueryError(err))
		return response
	}

	// Build a single dataplane "log-lines" frame with one row per entry
	// (https://grafana.com/developers/dataplane/logs). Grafana identifies a
	// log row by refId + the `id` field; the previous one-frame-per-entry
	// layout left every row at index 0 of its own frame with no id, so all
	// rows shared one uid and log details, permalinks and the Logs Table
	// misbehaved (issue #221).
	n := len(logs)
	timestamps := make([]time.Time, 0, n)
	bodies := make([]string, 0, n)
	severities := make([]string, 0, n)
	ids := make([]string, 0, n)
	labels := make([]json.RawMessage, 0, n)
	traceIDs := make([]*string, 0, n)

	for i, entry := range logs {
		body, err := cloudlogging.GetLogEntryMessage(entry)
		if err != nil {
			// some log messages might not have a payload
			// log a warning here but continue
			log.DefaultLogger.Warn("failed getting log message", "warning", err)
		}

		// The API always assigns an insert ID, but never let an empty one
		// through: rows with equal ids collapse into one in Grafana.
		id := entry.GetInsertId()
		if id == "" {
			id = fmt.Sprintf("%s_%d", query.RefID, i)
		}

		entryLabels, err := json.Marshal(cloudlogging.GetLogLabels(entry))
		if err != nil {
			log.DefaultLogger.Warn("failed encoding log labels", "warning", err)
			entryLabels = json.RawMessage("{}")
		}

		var traceID *string
		if t := cloudlogging.GetTraceID(entry); t != "" {
			traceID = &t
		}

		timestamps = append(timestamps, entry.GetTimestamp().AsTime())
		bodies = append(bodies, body)
		severities = append(severities, cloudlogging.GetLogLevel(entry.GetSeverity()))
		ids = append(ids, id)
		labels = append(labels, entryLabels)
		traceIDs = append(traceIDs, traceID)
	}

	// Field order matters for Grafana's legacy logs parser, which falls back
	// to the first time field and first string field.
	frame := data.NewFrame(query.RefID,
		data.NewField("timestamp", nil, timestamps),
		data.NewField("body", nil, bodies),
		data.NewField("severity", nil, severities),
		data.NewField("id", nil, ids),
		data.NewField("labels", nil, labels),
		// Bare trace ID, nil when the entry has no trace. The frontend
		// attaches the "View trace" data link to this field.
		data.NewField("traceId", nil, traceIDs),
	)
	frame.RefID = query.RefID
	frame.Meta = &data.FrameMeta{
		Type:                   data.FrameTypeLogLines,
		TypeVersion:            data.FrameTypeVersion{0, 0},
		PreferredVisualization: data.VisTypeLogs,
	}
	response.Frames = append(response.Frames, frame)

	return response
}

// CheckHealth handles health checks sent from Grafana to the plugin.
// The main use case for these health checks is the test button on the
// datasource configuration page which allows users to verify that
// a datasource is working as expected.
func (d *CloudLoggingDatasource) CheckHealth(ctx context.Context, req *backend.CheckHealthRequest) (*backend.CheckHealthResult, error) {
	// log.DefaultLogger.Info("CheckHealth called")

	client := d.client

	if d.oauthPassThrough {
		oauthClient, err := d.CreateOauthClient(ctx, req.Headers)
		if err != nil {
			return healthError(cloudlogging.LogSanitizedError("failed to create OAuth client", err, healthAuthErrorMessage)), nil
		}
		client = oauthClient
		defer client.Close()
	}

	var status = backend.HealthStatusOk
	settings := req.PluginContext.DataSourceInstanceSettings

	var conf config
	if err := json.Unmarshal(settings.JSONData, &conf); err != nil {
		log.DefaultLogger.Error("failed to parse configuration", "error", err)
		return healthError("failed to parse configuration"), nil
	}

	if conf.DefaultProject == "" && conf.AuthType == gceAuthentication {
		proj, err := d.resolveGCEDefaultProject(ctx)
		if err != nil {
			cloudlogging.LogSanitizedError("failed to get GCE default project", err, gceDefaultProjectErrorMessage)
			return healthError(gceDefaultProjectErrorMessage), nil
		}
		conf.DefaultProject = proj
	}
	if conf.DefaultProject == "" && conf.OAuthPassThru {
		return healthError("Please define a default project for OAuth authentication"), nil
	}
	if err := client.TestConnection(ctx, conf.DefaultProject); err != nil {
		if errors.Is(err, cloudlogging.ErrNoEntries) {
			return healthError("failed to run test query: " + cloudlogging.ErrNoEntries.Error()), nil
		}
		if errors.Is(err, cloudlogging.ErrTimeout) {
			return healthError("failed to run test query: " + cloudlogging.ErrTimeout.Error()), nil
		}
		cloudlogging.LogSanitizedError("failed to run test query", err, healthTestErrorMessage)
		return healthError(sanitizeHealthError(err)), nil
	}

	return &backend.CheckHealthResult{
		Status:  status,
		Message: fmt.Sprintf("Successfully queried logs from GCP project %s", conf.DefaultProject),
	}, nil
}

func healthError(message string) *backend.CheckHealthResult {
	return &backend.CheckHealthResult{
		Status:  backend.HealthStatusError,
		Message: message,
	}
}

const (
	htmlErrorMessage              = cloudlogging.HTMLErrorMessage
	healthAuthErrorMessage        = cloudlogging.AuthErrorMessage
	healthTestErrorMessage        = "failed to run test query; check the configured credentials and data source settings"
	defaultErrorMessage           = "request failed; check the configured credentials and data source settings"
	gceDefaultProjectErrorMessage = "failed to get GCE default project; check the configured credentials or set Default project in the data source settings"
	clientInitErrorMessage        = "failed to initialize the configured credentials; check the data source settings"
	httpSettingsErrorMessage      = "invalid data source HTTP or proxy settings"
	privateKeyReadErrorMessage    = "failed to read the configured private key"
)

// sanitizeHealthError formats an error for CheckHealth without returning or
// logging raw upstream error text (such as OAuth token endpoint response bodies,
// HTML pages, internal transport details, or gRPC DebugInfo).
func sanitizeHealthError(err error) string {
	sanitized := cloudlogging.SanitizeError(err, healthTestErrorMessage)
	if strings.HasPrefix(sanitized, "rpc error:") {
		return "failed to run test query: " + sanitized
	}
	return sanitized
}

// sanitizeErrorMessage cleans up raw upstream error messages before they are
// logged or returned in resource and query responses.
func sanitizeErrorMessage(err error) string {
	return cloudlogging.SanitizeError(err, defaultErrorMessage)
}

// sanitizeQueryError is sanitizeErrorMessage plus advice for log queries that
// timed out.
func sanitizeQueryError(err error) string {
	msg := sanitizeErrorMessage(err)
	if msg == cloudlogging.TimeoutErrorMessage {
		msg += "; try a shorter time range or a more specific filter"
	}
	return msg
}

func wrapOAuthClientError(err error) error {
	var ve *cloudlogging.ValidationError
	if errors.As(err, &ve) {
		return fmt.Errorf("create oauth client: %w", err)
	}
	return fmt.Errorf("create oauth client: %s", sanitizeErrorMessage(err))
}

func (d *CloudLoggingDatasource) CreateOauthClient(ctx context.Context, headers map[string]string) (*cloudlogging.Client, error) {
	resolvedUD, err := cloudlogging.ResolveUniverseDomain(d.universeDomain)
	if err != nil {
		return nil, wrapOAuthClientError(err)
	}
	client, err := cloudlogging.NewClientWithPassThrough(ctx, headers, resolvedUD, d.proxyCfg)
	if err != nil {
		return nil, wrapOAuthClientError(err)
	}

	return client, nil
}
