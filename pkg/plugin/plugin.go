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
	"net"
	"net/http"
	"net/url"
	"regexp"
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
)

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
		return nil, fmt.Errorf("unmarshal: %s", sanitizeErrorMessage(err))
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
		return nil, fmt.Errorf("read private key: %s", sanitizeErrorMessage(err))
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
		return nil, fmt.Errorf("configure proxy: %s", sanitizeErrorMessage(err))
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
			return nil, fmt.Errorf("create credentials: %s", sanitizeErrorMessage(err))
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
		msg := sanitizeErrorMessage(client_err)
		if conf.AuthType == jwtAuthentication && strings.Contains(msg, "parse key") {
			msg += " (the privateKey must be the complete PEM block from the service account JSON file, including its line breaks)"
		}
		return nil, fmt.Errorf("create client: %s", msg)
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
	httpClient, err := httpclient.New(authHTTPOpts)
	if err != nil {
		return nil, fmt.Errorf("create auth http client: %w", err)
	}

	return &cloudlogging.ProxyConfig{
		GRPCDialOption: grpcDialOpt,
		HTTPClient:     httpClient,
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
			log.DefaultLogger.Error("failed closing client", "error", err)
		}
	}
	if d.proxyCfg != nil && d.proxyCfg.HTTPClient != nil {
		d.proxyCfg.HTTPClient.CloseIdleConnections()
	}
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
		proj, err := utils.GCEDefaultProject(ctx, "")
		if err != nil {
			log.DefaultLogger.Error("problem getting GCE default project", "error", err)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitizeErrorMessage(err)),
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
			log.DefaultLogger.Error("problem listing projects", "error", err)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitizeErrorMessage(err)),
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
			log.DefaultLogger.Error("problem checking project", "error", err)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitizeErrorMessage(err)),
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
			log.DefaultLogger.Error("problem listing log buckets", "error", err)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitizeErrorMessage(err)),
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
			log.DefaultLogger.Error("problem listing log views", "error", err)
			return sender.Send(&backend.CallResourceResponse{
				Status: http.StatusBadGateway,
				Body:   jsonErrorBody(sanitizeErrorMessage(err)),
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
		response.Error = fmt.Errorf("query: %s", sanitizeErrorMessage(err))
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
			return &backend.CheckHealthResult{
				Status:  backend.HealthStatusError,
				Message: sanitizeErrorMessage(err),
			}, nil
		}
		client = oauthClient
		defer client.Close()
	}

	var status = backend.HealthStatusOk
	settings := req.PluginContext.DataSourceInstanceSettings

	var conf config
	if err := json.Unmarshal(settings.JSONData, &conf); err != nil {
		return &backend.CheckHealthResult{
			Status:  backend.HealthStatusError,
			Message: fmt.Sprintf("failed to parse configuration: %s", sanitizeErrorMessage(err)),
		}, nil
	}

	if conf.DefaultProject == "" && conf.AuthType == gceAuthentication {
		proj, err := utils.GCEDefaultProject(ctx, "")
		if err != nil {
			return &backend.CheckHealthResult{
				Status:  backend.HealthStatusError,
				Message: fmt.Sprintf("failed to get GCE default project: %s", sanitizeErrorMessage(err)),
			}, nil
		}
		conf.DefaultProject = proj
	}
	if conf.DefaultProject == "" && conf.OAuthPassThru {
		return &backend.CheckHealthResult{
			Status:  backend.HealthStatusError,
			Message: "Please define a default project for OAuth authentication",
		}, nil
	}
	if err := client.TestConnection(ctx, conf.DefaultProject); err != nil {
		return &backend.CheckHealthResult{
			Status:  backend.HealthStatusError,
			Message: fmt.Sprintf("failed to run test query: %s", sanitizeErrorMessage(err)),
		}, nil
	}

	return &backend.CheckHealthResult{
		Status:  status,
		Message: fmt.Sprintf("Successfully queried logs from GCP project %s", conf.DefaultProject),
	}, nil
}

// htmlLikePattern matches error strings that contain HTML responses. It targets
// specific HTML signatures to avoid false positives from Go error messages that
// contain angle-bracket notation (e.g. <nil> from ASN.1/x509 parsing).
var htmlLikePattern = regexp.MustCompile(`(?i)<html[\s>]|<!doctype\s+html|text/html`)

// sanitizeErrorMessage cleans up raw error messages that may contain HTML
// (e.g. from an incorrect universe domain returning a 502 HTML page). It
// handles both the case where the full HTML page is embedded in the error and
// the case where only the content-type is mentioned (gRPC transport errors).
func sanitizeErrorMessage(err error) string {
	msg := err.Error()
	if !htmlLikePattern.MatchString(msg) {
		return msg
	}
	return "The server returned an HTML error page instead of a valid API response. " +
		"If you have configured a Universe Domain, please verify it is correct."
}

func (d *CloudLoggingDatasource) CreateOauthClient(ctx context.Context, headers map[string]string) (*cloudlogging.Client, error) {
	resolvedUD, err := cloudlogging.ResolveUniverseDomain(d.universeDomain)
	if err != nil {
		return nil, fmt.Errorf("create oauth client: %s", sanitizeErrorMessage(err))
	}
	client, err := cloudlogging.NewClientWithPassThrough(ctx, headers, resolvedUD, d.proxyCfg)
	if err != nil {
		return nil, fmt.Errorf("create oauth client: %s", sanitizeErrorMessage(err))
	}

	return client, nil
}
