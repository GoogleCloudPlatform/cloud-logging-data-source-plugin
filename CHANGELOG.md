# Changelog
## 1.9.3 (2026-12-24)
* **Security:**
  * Harden the Grafana plugin SDK `backend/httpclient` clients used for Google authentication and GCE metadata requests by omitting `ContextualMiddleware` (so per-request middlewares such as HAR capture never record access tokens, refresh tokens, client secrets, or STS subject tokens), forwarding `CloseIdleConnections()` to the underlying `*http.Transport` on `Dispose()`, and routing GCE metadata and default-project lookups through a dedicated SDK metadata client (2s dial / 5s request timeout caps, bypassing both `HTTP_PROXY` and Secure SOCKS Proxy while preserving PDC on the auth client).
  * Sanitize upstream and credential errors across both `Error`-level server logs and health check, resource, query, and client initialization responses (keeping genuine non-credential gRPC status codes and messages without outer wrapper text or `DebugInfo`, local validation errors, `no entries` and timeout messages, and at most an allowlisted OAuth2 error code or HTTP status code for credential failures), preventing raw OAuth2/IAM response bodies or HTML error pages from leaking. Local setup errors (credential files, proxy settings) are logged with their cause but without the configured path.
* **Bug Fixes:**
  * Preserve X.509 workload identity federation (`external_account` ADC with a `certificate` credential source such as `use_default_certificate_config`) by letting `cloud.google.com/go/auth` construct its own mTLS client with the workload certificate, and set the `compute-metadata` token marker with a cached metadata universe domain provider (1s timeout; failures retried) to avoid per-RPC universe-domain lookups on GCE.

## 1.9.2 (2026-12-23)
* **Security:**
  * Remove `os.Getenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN")` from the backend plugin to comply with Grafana plugin validator rules, and validate datasource `universeDomain` directly against the built-in allowlist (`googleapis.com`, `s3nsapis.fr`), with `tokenUri` pinned to the matching `https://oauth2.<universeDomain>/token` endpoint.
* **Improvements:**
  * Use the scoped Grafana SDK HTTP client (applying Grafana's timeout settings and `pluginsForceTLS13` server policy while excluding datasource BasicAuth, custom headers, and `tlsSkipVerify`) for Google authentication requests (JWT, GCE/ADC, and service account impersonation) even when Private Data Source Connect (PDC) is not enabled.
* **Dependencies:**
  * Raise the `go` directive in `go.mod` from `1.26.6` to `1.27.0`, and add `toolchain go1.27.5` to match the release Go toolchain used in `release.yml`.
  * Pin transitive test-only dependency `parse5` to `~8.1.1` (resolving `CVE-2026-133245` flagged by `osv-scanner` during Grafana plugin validation).
* **Upgrade Notes:**
  * **Custom Universe Domain:** `GOOGLE_CLOUD_UNIVERSE_DOMAIN` is no longer read by the plugin. For S3NS (`s3nsapis.fr`), set `universeDomain: s3nsapis.fr` directly in the data source settings or provisioning YAML (an empty `universeDomain` now always defaults to `googleapis.com`), and you can remove `GOOGLE_CLOUD_UNIVERSE_DOMAIN` (and `forward_host_env_vars` if it was only added for it).

## 1.9.1 (2026-12-17)
* **Security:**
  * Restrict datasource `tokenUri` and `universeDomain` endpoints to `https://oauth2.googleapis.com/token` and `googleapis.com` by default, and pin `token_uri` when building service account credentials, preventing users with datasource write access from redirecting authentication requests or credentials to untrusted hosts.
  * Support custom universe domains (e.g. sovereign cloud environments) exclusively via the server-side `GOOGLE_CLOUD_UNIVERSE_DOMAIN` environment variable rather than arbitrary `jsonData` values.
* **Dependencies:**
  * Build with Go `1.27.5` and update `golang.org/x/net` to `v0.64.0` (`golang.org/x/crypto` to `v0.60.0`) to pick up standard-library and `x/net` security fixes reported by govulncheck (GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049, GO-2026-7051, GO-2026-7052).
  * Update frontend transitive dev dependencies (`cross-spawn` to `7.1.2`, `websocket-driver` to `0.8.3`, `ws` to `8.23.3`) to resolve `osv-scanner` critical/high advisories flagged by Grafana plugin validation.
  * Update other build, test, and transitive dependencies (`protobufjs` `7.6.6`, `terser` `5.51.4`, `semver` `7.8.6`, `yaml` `1.10.3`, `glob` `14.0.6`, `@swc/core` `1.16.31`, `@grafana/i18n` and `@grafana/schema` `12.4.17`, `@types/node` `24.19.5`, `google.golang.org/genproto/googleapis/api`) and build the `datasource-syncer` container image with Go `1.27.5` (#254, #255, #257, #258, #259, #260, #261, #263, #265, #266).
* **Upgrade Notes:**
  * **Custom Universe Domain:** Deployments using a non-default `universeDomain` (such as `s3nsapis.fr`) must now set `GOOGLE_CLOUD_UNIVERSE_DOMAIN=<domain>` on the Grafana server process (and add `forward_host_env_vars = googlecloud-logging-datasource` under `[plugins]` in `grafana.ini` on Grafana 12.4+). Datasource `jsonData.universeDomain` values that do not match the server-configured domain are rejected.

## 1.9.0 (2026-11-23)
* **Features:**
  * Add Private Data Source Connect (PDC) / Secure SOCKS Proxy support for routing Cloud Logging gRPC and OAuth2/impersonation requests through Grafana's Secure SOCKS Proxy (#93, #247).
  * Add Grafana Ad Hoc filters support for dashboard variables and Logs panel filtering, with field/value suggestions and Cloud Logging Query Language validation (#80, #248).
* **Bug Fixes & Improvements:**
  * Fix the query editor resetting a saved project to the default project when the project is not in the first 100 results of the project list; the editor now checks whether the project exists before resetting it (#240).
  * Surface `ListLogs` pagination and syntax errors instead of silently returning empty or truncated results, and fix a `QueryEditor` bucket-fetch race (#249).
  * Respect explicit `Default Project ID` when using GCE / local Application Default Credentials (ADC) authentication (#44, #246).
  * Fix nil-pointer panic in `Dispose()` when using OAuth passthrough authentication (#250).
  * Eliminate React prop mutations and stale component state in `ConfigEditor` (#137, #245).
* **Dependencies:**
  * Upgrade Grafana Go plugin SDK (`github.com/grafana/grafana-plugin-sdk-go` to `v0.302.0`, `grafana-google-sdk-go` to `v0.4.3`), build with Go `1.27.4`, and update Go security dependencies (`github.com/klauspost/compress` to `v1.20.5`, `golang.org/x/net` to `v0.63.0`, `golang.org/x/crypto` to `v0.59.0`) and OpenTelemetry Go modules (`go.opentelemetry.io/otel/sdk` to `v1.47.0`, `otlptrace`/`otlptracegrpc` to `v1.47.0`).
  * Update frontend transitive dependencies (`zod` to `^4.6.7` for CVE-2023-54404, plus `brace-expansion`, `fast-uri`, `postcss-selector-parser`, `qs`, `source-map-js`) (#235, #236, #237, #238, #241, #243, #244).
* **Upgrade Notes:**
  * **GCE / ADC Default Project (#246):** Existing GCE datasources that have a leftover `Default Project ID` saved in `jsonData` (for example, datasources previously switched from JWT to GCE) will now use that explicit `Default Project ID` for new queries, resets, and projectless trace links instead of the GCE metadata project. Clear `Default Project ID` in the datasource settings if you want GCE metadata detection.
  * **Query Error Surfacing (#249):** Errors during `ListLogs` pagination (such as quota exhaustion or invalid filter syntax) now fail the query visibly instead of silently returning partial or empty results.

## 1.8.1 (2026-09-12)
* Address security findings from the Grafana plugin review of v1.8.0:
  * Update google.golang.org/grpc from v1.83.1 to v1.83.2 to fix CVE-2026-84445 (xDS server denial of service); golang.org/x/net moves to v0.58.0 as a consequence
  * Update js-yaml in the frontend build toolchain to 3.15.2 and 4.3.2 to fix CVE-2026-84375
  * datasource-syncer: enforce TLS 1.2 as the minimum protocol version for the Grafana API client and only disable certificate verification when `--insecure-skip-verify` is explicitly passed (gosec G402)
* GO-2026-5932 (unmaintained `golang.org/x/crypto/openpgp`) remains reported by govulncheck; the package is not used by this plugin and has no fixed version

## 1.8.0 (2026-09-03)
* **Breaking: logs responses now use Grafana's dataplane `log-lines` format** ([#221](https://github.com/GoogleCloudPlatform/cloud-logging-data-source-plugin/issues/221)). Each query returns a single frame with one row per log entry instead of one frame per entry. Fields are `timestamp`, `body`, `severity`, `id` (the entry's insert ID), `labels` (per-row JSON object) and `traceId`; previously they were `time` and `content` with the metadata attached as labels on `content`. Grafana can now identify each log line uniquely, which fixes log details expanding every line at once, the log list jumping to the top on click, broken permalinks and dedup, and the Logs Table showing only the first line. Dashboards that reference the old `content` or `time` field names in transformations or Table panels need updating
* "View trace" links are resolved per log line. The project comes from each entry's own trace path (or the query/default project, as before), so a single result set spanning several projects links each line to the right trace
* An empty result now returns an empty frame with the logs schema instead of no frame
* Fix the query variable editor getting stuck on "Loading..." ([#212](https://github.com/GoogleCloudPlatform/cloud-logging-data-source-plugin/issues/212)). The editor no longer fetches buckets for an empty project or lists projects before they are needed; option lists load per scope, failures are shown inline instead of freezing the editor, and variable query errors (for example a disabled Cloud Resource Manager API) now surface in Grafana instead of silently producing no values. Selecting a scope is saved immediately
* Fix an empty query text producing an unparseable filter (a leading `AND`); the time range alone is sent instead
* Fix JWT authentication failing with "An error occurred within the plugin" when the data source is provisioned (YAML, Terraform, environment variables) and the private key contains literal `\n` escape sequences instead of line breaks ([#76](https://github.com/GoogleCloudPlatform/cloud-logging-data-source-plugin/issues/76), [#202](https://github.com/GoogleCloudPlatform/cloud-logging-data-source-plugin/issues/202)). The key is now read the same way as in the Google Cloud Monitoring data source, which also adds support for `privateKeyPath`. A key that still fails to parse produces an explanatory error instead of a generic one
* Update golang.org/x/crypto to v0.56.0 to address GO-2026-6303, GO-2026-6354 and GO-2026-6355 flagged by govulncheck in the Grafana plugin review. The remaining GO-2026-5932 advisory concerns the unmaintained `openpgp` package, which this plugin does not use and which has no fixed version
* README: link to public documentation for enabling the Cloud Resource Manager API and add the equivalent `gcloud` command

## 1.7.2 (2026-08-17)
* Update dependencies to address security vulnerabilities flagged by the Grafana plugin review: js-yaml (CVE-2026-59869) and nanoid (CVE-2026-67213) in the frontend build toolchain
* Upgrade the Grafana Go plugin SDK from v0.290.0 to v0.296.2
* Build with Go 1.26.6 to pick up standard-library security fixes flagged by govulncheck

## 1.7.1 (2026-08-17)
* Add **Get trace project from the query** option to the Logs to traces settings (`logsToTraces.projectIdFromQuery`). When enabled, "View trace" links use the project of the query that produced the log entry (falling back to the default project) instead of the project embedded in the entry's `trace` path — for setups where logs are routed through a central logging project that stamps its own ID into the trace path. The setting is preserved when the trace data source is changed or cleared
* Fix "View trace" links under GCE authentication intermittently missing for entries whose `trace` label is not a canonical resource path: the auto-detected default project is now resolved whenever a trace data source is configured (concurrently with the query), shared across simultaneous queries, and no longer re-fetched before every query after a failed lookup

## 1.7.0 (2026-07-20)
* Add **Logs to traces** correlation: select a Google Cloud Trace data source in the data source settings, and log entries carrying a trace ID get a "View trace" link in the log details. The picker is restricted to Google Cloud Trace data sources, since the link query uses Cloud Trace's query format. When a log entry's `trace` value is not in the canonical `projects/<project>/traces/<id>` form, the link uses the data source's default project, or is omitted when no project can be determined
* Support queries arriving via Grafana's trace-to-logs span links (`query` field): interpolate template variables and fall back to the default project when the span link carries no project ID. The fallback also covers GCE authentication (auto-detected project) and applies only to span-link queries, so dashboard queries with an empty project ID still surface an error

## 1.6.4 (2026-05-06)
* **Bump minimum Grafana version to 11.2.0.** Earlier versions have an upstream `<Select>` rendering bug ([#89530](https://github.com/grafana/grafana/issues/89530), fixed in 11.2.0) that can cause the project picker to visually display stale options after switching datasources in Explore.
* Fix stale project ID persisting in query editor when switching between datasources
* Update OpenTelemetry SDK and other dependencies

## 1.6.3 (2026-04-05)
* Add Project List Filter to restrict which projects appear in dropdowns using regex patterns
* Add Log Bucket Filter with include/exclude support — prefix patterns with `!` to exclude matching buckets (e.g., `!.*/_Default` to hide Default buckets)
* Fix race condition in variable query where default project could be unresolved before bucket/view queries run
* Fix for [CVE-2026-33671](https://nvd.nist.gov/vuln/detail/CVE-2026-33671) (picomatch ReDoS — bumped via yarn `resolutions` override)

## 1.6.2 (2026-03-18)
* Fix project dropdown search failing with "contains global restriction" error
* Fix `useEffect` dependency causing excessive API calls for log buckets and views
* Fix log views being fetched before buckets have loaded, causing errors for projects without the default bucket
* Return error responses as JSON so Grafana displays actual error messages instead of generic "Unexpected error"
* Suppress duplicate error toast notifications — errors now only appear in the inline alert
* Fix inline error alert showing raw JSON instead of the error message text

## 1.6.1 (2026-03-15)
* Improve the project dropdown performance
* Fix a few minor issues

## 1.6.0 (2026-03-09)
* Fix authentication bug where access token auth could fail (#151)
* Fix project dropdown only showing limited results (#144)
* Sanitize HTML error messages for invalid universe domain configuration
* Narrow HTML detection regex to avoid false positives from Go error messages
* Disable browser autocomplete on sensitive configuration fields
* Update build tooling from grafana-toolkit
* Update OpenTelemetry SDK and other dependencies

## 1.5.2 (2026-01-08)
* Add OAuth Passthrough authentication support - allows users to authenticate using their Grafana Google OAuth token
* Requires Grafana to be configured with Google authentication including the `https://www.googleapis.com/auth/logging.read` scope

## 1.5.1 (2025-08-14)
* Added pagination to ListProjects

## 1.5.0 (2025-05-29)
* Update plugin to support access token auth
* Add datasource syncer
* Fix message from jsonPayload doesn't show up in Grafana
* Update a few dependencies

## 1.4.1 (2024-03-22)
* Fix an encoding issue for parentheses
* Fix cloud logging link scope issue
* Add annotation support
* Update a few dependencies

## 1.4.0 (2023-09-26)
* Support service account impersonation
* Update README for alerting

## 1.3.0 (2023-07-12)

* Map default log level from debug to info
* Add trace info
* Correctly display protoPayload (#38)
* Support log scope variables (#32)
  
## 1.2.1 (2023-05-05)

* Support log scope (need [roles/logging.viewAccessor](https://cloud.google.com/logging/docs/access-control#logging.viewAccessor))
* Fix httpRequest
  
## 1.2.0 (2023-03-17)

* Support GCE service account
* Support field-based filters in Explore page
* Interpolate variables in queries
* Correctly extract label/value pairs from structs
* Added a sample dashboard
  
## 1.1.1 (2023-02-03)

* Move hide logic to datasource.ts filter and reuse client for test connection
* Update dependencies in package.json

## 1.1.0 (2023-01-26)

* Adds Cloud Logging Service Endpoint to configuration
* Fixes hide not working for Cloud Logging query
* Fixes inability to retrieve projects displaying an error

## 1.0.0 (2023-01-17)

Initial release.
