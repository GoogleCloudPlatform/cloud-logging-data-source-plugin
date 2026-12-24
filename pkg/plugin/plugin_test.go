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
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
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

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/GoogleCloudPlatform/cloud-logging-data-source-plugin/pkg/plugin/cloudlogging"
	"github.com/GoogleCloudPlatform/cloud-logging-data-source-plugin/pkg/plugin/mocks"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/grafana/grafana-plugin-sdk-go/backend/proxy"
	"github.com/grafana/grafana-plugin-sdk-go/data"
	"github.com/grafana/grafana-plugin-sdk-go/experimental/featuretoggles"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// This is where the tests for the datasource backend live.
func TestQueryData(t *testing.T) {
	ds := CloudLoggingDatasource{}

	resp, err := ds.QueryData(
		context.Background(),
		&backend.QueryDataRequest{
			Queries: []backend.DataQuery{
				{RefID: "A"},
			},
		},
	)
	if err != nil {
		t.Error(err)
	}

	if len(resp.Responses) != 1 {
		t.Fatal("QueryData must return a response")
	}
}

func TestQueryData_InvalidJSON(t *testing.T) {
	client := mocks.NewAPI(t)
	ds := CloudLoggingDatasource{
		client: client,
	}
	refID := "test"
	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{
			{
				JSON:  []byte(`Not JSON`),
				RefID: refID,
			},
		},
	})

	require.NoError(t, err)
	require.Error(t, resp.Responses[refID].Error)
	require.Nil(t, resp.Responses[refID].Frames)
	client.AssertExpectations(t)
}

func TestQueryData_GCPError(t *testing.T) {
	to := time.Now()
	from := to.Add(-1 * time.Hour)
	expectedErr := errors.New("something was wrong with the request")

	client := mocks.NewAPI(t)
	client.On("ListLogs", mock.Anything, &cloudlogging.Query{
		ProjectID: "testing",
		Filter:    `resource.type = "testing"`,
		Limit:     20,
		TimeRange: struct {
			From string
			To   string
		}{
			From: from.Format(time.RFC3339),
			To:   to.Format(time.RFC3339),
		},
	}).Return(nil, expectedErr)

	ds := CloudLoggingDatasource{
		client: client,
	}
	refID := "test"
	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{
			{
				JSON:  []byte(`{"projectId": "testing", "queryText": "resource.type = \"testing\""}`),
				RefID: refID,
				TimeRange: backend.TimeRange{
					From: from,
					To:   to,
				},
				MaxDataPoints: 20,
			},
		},
	})

	require.NoError(t, err)
	require.ErrorContains(t, resp.Responses[refID].Error, defaultErrorMessage)
	require.NotContains(t, resp.Responses[refID].Error.Error(), expectedErr.Error())
	require.Nil(t, resp.Responses[refID].Frames)
	client.AssertExpectations(t)
}

func TestQueryData_SingleLog(t *testing.T) {
	to := time.Now()
	from := to.Add(-1 * time.Hour)
	// insertID and receivedAt are hardcoded to match the expected response
	insertID := "b6f39be2-b298-44da-9001-1f04e5756fa0"
	receivedAt := timestamppb.New(time.UnixMilli(1660920349373))
	trace := "projects/xxx/traces/c0e331eab1515bbcd1b8306029902ff7"

	logEntry := loggingpb.LogEntry{
		LogName: "organizations/1234567890/logs/cloudresourcemanager.googleapis.com%2Factivity",
		Resource: &monitoredres.MonitoredResource{
			Type:   "gce_instance",
			Labels: map[string]string{},
		},
		Timestamp:        receivedAt,
		ReceiveTimestamp: receivedAt,
		Severity:         ltype.LogSeverity_INFO,
		InsertId:         insertID,
		Trace:            trace,
		Labels: map[string]string{
			"instance_id":  "unique",
			"custom_label": "custom_value",
		},
		Payload: &loggingpb.LogEntry_TextPayload{
			TextPayload: "Full log message from this GCE instance",
		},
	}

	client := mocks.NewAPI(t)
	client.On("ListLogs", mock.Anything, &cloudlogging.Query{
		ProjectID: "testing",
		Filter:    `resource.type = "testing"`,
		Limit:     20,
		TimeRange: struct {
			From string
			To   string
		}{
			From: from.Format(time.RFC3339),
			To:   to.Format(time.RFC3339),
		},
	}).Return([]*loggingpb.LogEntry{&logEntry}, nil)
	client.On("Close").Return(nil)

	ds := CloudLoggingDatasource{
		client: client,
	}
	refID := "test"
	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{
			{
				JSON:  []byte(`{"projectId": "testing", "queryText": "resource.type = \"testing\""}`),
				RefID: refID,
				TimeRange: backend.TimeRange{
					From: from,
					To:   to,
				},
				MaxDataPoints: 20,
			},
		},
	})
	ds.Dispose()
	require.NoError(t, err)
	require.Len(t, resp.Responses[refID].Frames, 1)

	frame := resp.Responses[refID].Frames[0]
	requireLogLinesFrame(t, frame, refID)
	require.Equal(t, 1, frame.Rows())
	require.Equal(t, time.UnixMilli(1660920349373).UTC(), frame.Fields[0].At(0).(time.Time).UTC())
	require.Equal(t, "Full log message from this GCE instance", frame.Fields[1].At(0))
	require.Equal(t, "info", frame.Fields[2].At(0))
	require.Equal(t, insertID, frame.Fields[3].At(0))
	require.JSONEq(t, `{
		"labels.\"custom_label\"": "custom_value",
		"labels.\"instance_id\"": "unique",
		"resource.type": "gce_instance",
		"textPayload": "Full log message from this GCE instance",
		"trace": "projects/xxx/traces/c0e331eab1515bbcd1b8306029902ff7"
	}`, string(frame.Fields[4].At(0).(json.RawMessage)))
	require.Equal(t, "c0e331eab1515bbcd1b8306029902ff7", *frame.Fields[5].At(0).(*string))

	// The wire format must advertise the dataplane log-lines type so Grafana
	// picks the dataplane parser rather than the legacy one.
	serialized, err := frame.MarshalJSON()
	require.NoError(t, err)
	var wire struct {
		Schema struct {
			Name  string `json:"name"`
			RefID string `json:"refId"`
			Meta  struct {
				Type                   string `json:"type"`
				TypeVersion            []int  `json:"typeVersion"`
				PreferredVisualization string `json:"preferredVisualisationType"`
			} `json:"meta"`
			Fields []struct {
				Name string `json:"name"`
				Type string `json:"type"`
			} `json:"fields"`
		} `json:"schema"`
	}
	require.NoError(t, json.Unmarshal(serialized, &wire))
	require.Equal(t, refID, wire.Schema.Name)
	require.Equal(t, refID, wire.Schema.RefID)
	require.Equal(t, "log-lines", wire.Schema.Meta.Type)
	require.Equal(t, []int{0, 0}, wire.Schema.Meta.TypeVersion)
	require.Equal(t, "logs", wire.Schema.Meta.PreferredVisualization)
	var names, types []string
	for _, f := range wire.Schema.Fields {
		names = append(names, f.Name)
		types = append(types, f.Type)
	}
	require.Equal(t, []string{"timestamp", "body", "severity", "id", "labels", "traceId"}, names)
	require.Equal(t, []string{"time", "string", "string", "string", "other", "string"}, types)
	client.AssertExpectations(t)
}

// requireLogLinesFrame asserts the frame-level invariants of the dataplane
// logs contract: one frame per query, named and tagged with the refId.
func requireLogLinesFrame(t *testing.T, frame *data.Frame, refID string) {
	t.Helper()
	require.Equal(t, refID, frame.Name)
	require.Equal(t, refID, frame.RefID)
	require.Equal(t, data.FrameTypeLogLines, frame.Meta.Type)
	require.Equal(t, data.FrameTypeVersion{0, 0}, frame.Meta.TypeVersion)
	require.Equal(t, data.VisTypeLogs, string(frame.Meta.PreferredVisualization))
	require.Len(t, frame.Fields, 6)
	for i, name := range []string{"timestamp", "body", "severity", "id", "labels", "traceId"} {
		require.Equal(t, name, frame.Fields[i].Name)
	}
}

// queryLogs runs a single query against a mocked client returning the given
// entries and returns the frames of the response.
func queryLogs(t *testing.T, entries []*loggingpb.LogEntry) (string, data.Frames) {
	t.Helper()
	to := time.Now()
	from := to.Add(-1 * time.Hour)
	client := mocks.NewAPI(t)
	client.On("ListLogs", mock.Anything, mock.Anything).Return(entries, nil)
	client.On("Close").Return(nil)

	ds := CloudLoggingDatasource{client: client}
	refID := "logs"
	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{
			{
				JSON:          []byte(`{"projectId": "testing", "queryText": "resource.type = \"testing\""}`),
				RefID:         refID,
				TimeRange:     backend.TimeRange{From: from, To: to},
				MaxDataPoints: 20,
			},
		},
	})
	ds.Dispose()
	require.NoError(t, err)
	require.NoError(t, resp.Responses[refID].Error)
	return refID, resp.Responses[refID].Frames
}

func TestQueryData_MultipleLogs(t *testing.T) {
	base := time.UnixMilli(1660920349373)
	entries := []*loggingpb.LogEntry{
		{
			InsertId:  "insert-1",
			Timestamp: timestamppb.New(base),
			Severity:  ltype.LogSeverity_ERROR,
			Trace:     "projects/proj-a/traces/aaaa",
			Payload:   &loggingpb.LogEntry_TextPayload{TextPayload: "first"},
		},
		{
			InsertId:  "insert-2",
			Timestamp: timestamppb.New(base.Add(-time.Second)),
			Severity:  ltype.LogSeverity_DEFAULT,
			Payload:   &loggingpb.LogEntry_TextPayload{TextPayload: "second"},
		},
		{
			// No insert ID and no payload: must still yield a row with a
			// unique id rather than being dropped or colliding.
			Timestamp: timestamppb.New(base.Add(-2 * time.Second)),
			Severity:  ltype.LogSeverity_EMERGENCY,
		},
	}

	refID, frames := queryLogs(t, entries)
	require.Len(t, frames, 1, "all entries must land in a single frame")
	frame := frames[0]
	requireLogLinesFrame(t, frame, refID)
	require.Equal(t, 3, frame.Rows())

	var bodies, severities, ids []string
	var traceIDs []*string
	for i := 0; i < frame.Rows(); i++ {
		bodies = append(bodies, frame.Fields[1].At(i).(string))
		severities = append(severities, frame.Fields[2].At(i).(string))
		ids = append(ids, frame.Fields[3].At(i).(string))
		traceIDs = append(traceIDs, frame.Fields[5].At(i).(*string))
	}
	require.Equal(t, []string{"first", "second", ""}, bodies)
	require.Equal(t, []string{"error", "info", "critical"}, severities)
	require.Equal(t, []string{"insert-1", "insert-2", "logs_2"}, ids)
	require.NotNil(t, traceIDs[0])
	require.Equal(t, "aaaa", *traceIDs[0])
	require.Nil(t, traceIDs[1])
	require.Nil(t, traceIDs[2])

	// Order is preserved and timestamps are per row.
	require.Equal(t, base.UTC(), frame.Fields[0].At(0).(time.Time).UTC())
	require.Equal(t, base.Add(-2*time.Second).UTC(), frame.Fields[0].At(2).(time.Time).UTC())

	// Labels are per row and no longer duplicate the id/severity/traceId fields.
	require.JSONEq(t, `{"trace": "projects/proj-a/traces/aaaa", "textPayload": "first"}`, string(frame.Fields[4].At(0).(json.RawMessage)))
	require.JSONEq(t, `{}`, string(frame.Fields[4].At(2).(json.RawMessage)))
}

func TestQueryData_EmptyLogs(t *testing.T) {
	refID, frames := queryLogs(t, []*loggingpb.LogEntry{})
	require.Len(t, frames, 1, "an empty result still returns one frame so Grafana sees the schema")
	requireLogLinesFrame(t, frames[0], refID)
	require.Equal(t, 0, frames[0].Rows())
}

func TestNewCloudLoggingDatasource_OAuthPassthrough(t *testing.T) {
	jsonData := `{"oauthPassThru": true, "authenticationType": "oauthPassthrough", "defaultProject": "test-project"}`
	settings := backend.DataSourceInstanceSettings{
		JSONData: []byte(jsonData),
	}

	instance, err := NewCloudLoggingDatasource(context.Background(), settings)
	require.NoError(t, err)
	require.NotNil(t, instance)

	ds, ok := instance.(*CloudLoggingDatasource)
	require.True(t, ok)
	// The assertion has been fixed.
	require.Equal(t, true, ds.oauthPassThrough)
	require.Equal(t, "", ds.universeDomain)
	require.Nil(t, ds.client)
}

func TestNewCloudLoggingDatasource_UniverseDomain(t *testing.T) {
	// Non-allowlisted universe domains from jsonData are rejected:
	// jsonData is writable by any Grafana user with datasources:write and
	// would otherwise let them redirect credentialed requests to an arbitrary host.
	jsonData := `{"oauthPassThru": true, "authenticationType": "oauthPassthrough", "defaultProject": "test-project", "universeDomain": "my-custom-domain.com"}`
	settings := backend.DataSourceInstanceSettings{
		JSONData: []byte(jsonData),
	}

	_, err := NewCloudLoggingDatasource(context.Background(), settings)
	require.ErrorContains(t, err, "universeDomain is restricted")

	// The default universe domain is accepted.
	jsonData = `{"oauthPassThru": true, "authenticationType": "oauthPassthrough", "defaultProject": "test-project", "universeDomain": "googleapis.com"}`
	settings = backend.DataSourceInstanceSettings{
		JSONData: []byte(jsonData),
	}

	instance, err := NewCloudLoggingDatasource(context.Background(), settings)
	require.NoError(t, err)
	require.NotNil(t, instance)

	ds, ok := instance.(*CloudLoggingDatasource)
	require.True(t, ok)
	require.Equal(t, "googleapis.com", ds.universeDomain)
}

func TestNewCloudLoggingDatasource_EndpointValidation(t *testing.T) {
	pemKey := testPrivateKeyPEM(t)

	t.Run("rejects attacker tokenUri with impersonation and makes no outbound call", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		payload, err := json.Marshal(map[string]any{
			"authenticationType":          "jwt",
			"clientEmail":                 "sa@test-project.iam.gserviceaccount.com",
			"defaultProject":              "test-project",
			"tokenUri":                    srv.URL + "/token",
			"usingImpersonation":          true,
			"serviceAccountToImpersonate": "target@test-project.iam.gserviceaccount.com",
		})
		require.NoError(t, err)

		_, err = NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                payload,
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.ErrorContains(t, err, "tokenUri is restricted")
		require.Equal(t, int32(0), hits.Load())
	})

	badTokenURIs := []string{
		"http://127.0.0.1:9000/token",
		"http://169.254.169.254/latest/meta-data/",
		"https://oauth2.googleapis.com/token@attacker.example",
		"https://oauth2.googleapis.com/token/../evil",
		"https://oauth2.googleapis.com/token%2f..",
		"https://oauth2.googleapis.com:8443/token",
		"http://oauth2.googleapis.com/token",
		"https://evil.googleapis.com/token",
		"https://oauth2.s3nsapis.fr/token",
	}
	for _, uri := range badTokenURIs {
		t.Run("rejects tokenUri "+uri, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{
				"authenticationType": "jwt",
				"clientEmail":        "sa@test-project.iam.gserviceaccount.com",
				"defaultProject":     "test-project",
				"tokenUri":           uri,
			})
			require.NoError(t, err)

			_, err = NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
				JSONData:                payload,
				DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
			})
			require.ErrorContains(t, err, "tokenUri is restricted")
		})
	}

	badDomains := []string{
		"attacker.example",
		"127.0.0.1:1234",
		"googleapis.com.attacker.example",
		"googleapis.com/evil",
		"googleapis.com%2fevil",
		"googleapis.com:443",
		" googleapis.com ",
		"GOOGLEAPIS.COM",
	}
	authConfigs := []struct {
		name     string
		jsonData map[string]any
		secure   map[string]string
	}{
		{
			name: "jwt",
			jsonData: map[string]any{
				"authenticationType": "jwt",
				"clientEmail":        "sa@test-project.iam.gserviceaccount.com",
				"defaultProject":     "test-project",
			},
			secure: map[string]string{"privateKey": pemKey},
		},
		{
			name: "jwt_impersonation",
			jsonData: map[string]any{
				"authenticationType":          "jwt",
				"clientEmail":                 "sa@test-project.iam.gserviceaccount.com",
				"defaultProject":              "test-project",
				"usingImpersonation":          true,
				"serviceAccountToImpersonate": "target@test-project.iam.gserviceaccount.com",
			},
			secure: map[string]string{"privateKey": pemKey},
		},
		{
			name: "gce",
			jsonData: map[string]any{
				"authenticationType": "gce",
				"defaultProject":     "test-project",
			},
		},
		{
			name: "accessToken",
			jsonData: map[string]any{
				"authenticationType": "accessToken",
				"defaultProject":     "test-project",
			},
			secure: map[string]string{"accessToken": "test-access-token"},
		},
		{
			name: "oauthPassthrough",
			jsonData: map[string]any{
				"authenticationType": "oauthPassthrough",
				"oauthPassThru":      true,
				"defaultProject":     "test-project",
			},
		},
	}

	for _, auth := range authConfigs {
		for _, dom := range badDomains {
			t.Run("rejects universeDomain "+dom+" for "+auth.name, func(t *testing.T) {
				cfg := make(map[string]any, len(auth.jsonData)+1)
				for k, v := range auth.jsonData {
					cfg[k] = v
				}
				cfg["universeDomain"] = dom
				payload, err := json.Marshal(cfg)
				require.NoError(t, err)

				_, err = NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
					JSONData:                payload,
					DecryptedSecureJSONData: auth.secure,
				})
				require.ErrorContains(t, err, "universeDomain is restricted")
			})
		}
	}

	t.Run("toServiceAccountJSON pins token_uri and rejects invalid endpoints", func(t *testing.T) {
		saBytes, err := (config{
			ClientEmail:    "sa@test-project.iam.gserviceaccount.com",
			DefaultProject: "test-project",
		}).toServiceAccountJSON(pemKey)
		require.NoError(t, err)

		var parsed serviceAccountJSON
		require.NoError(t, json.Unmarshal(saBytes, &parsed))
		require.Equal(t, "https://oauth2.googleapis.com/token", parsed.TokenURI)
		require.Equal(t, "", parsed.UniverseDomain)

		_, err = (config{TokenURI: "http://attacker.example/token"}).toServiceAccountJSON(pemKey)
		require.ErrorContains(t, err, "tokenUri is restricted")

		_, err = (config{UniverseDomain: "attacker.example"}).toServiceAccountJSON(pemKey)
		require.ErrorContains(t, err, "universeDomain is restricted")
	})

	t.Run("CreateOauthClient rejects non-default universeDomain", func(t *testing.T) {
		ds := &CloudLoggingDatasource{
			oauthPassThrough: true,
			universeDomain:   "attacker.example",
		}
		_, err := ds.CreateOauthClient(context.Background(), map[string]string{"Authorization": "Bearer test-token"})
		require.ErrorContains(t, err, "universeDomain is restricted")
	})

	t.Run("accepts default tokenUri and universeDomain", func(t *testing.T) {
		inst, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@test-project.iam.gserviceaccount.com","defaultProject":"test-project","tokenUri":"https://oauth2.googleapis.com/token","universeDomain":"googleapis.com"}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.NoError(t, err)
		ds := inst.(*CloudLoggingDatasource)
		defer ds.Dispose()
		require.Equal(t, "googleapis.com", ds.universeDomain)
	})
}

func TestNewCloudLoggingDatasource_AllowlistedUniverseDomain(t *testing.T) {
	pemKey := testPrivateKeyPEM(t)

	t.Run("accepts matching s3nsapis.fr universeDomain and tokenUri for JWT", func(t *testing.T) {
		inst, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData: json.RawMessage(`{
				"authenticationType": "jwt",
				"clientEmail": "sa@s3ns-project.iam.gserviceaccount.com",
				"defaultProject": "s3ns:project-1",
				"tokenUri": "https://oauth2.s3nsapis.fr/token",
				"universeDomain": "s3nsapis.fr"
			}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.NoError(t, err)
		ds := inst.(*CloudLoggingDatasource)
		defer ds.Dispose()
		require.Equal(t, "s3nsapis.fr", ds.universeDomain)
	})

	t.Run("pins token_uri to matching allowlisted universeDomain when tokenUri is omitted", func(t *testing.T) {
		saBytes, err := (config{
			ClientEmail:    "sa@s3ns-project.iam.gserviceaccount.com",
			DefaultProject: "s3ns:project-1",
			UniverseDomain: "s3nsapis.fr",
		}).toServiceAccountJSON(pemKey)
		require.NoError(t, err)

		var parsed serviceAccountJSON
		require.NoError(t, json.Unmarshal(saBytes, &parsed))
		require.Equal(t, "https://oauth2.s3nsapis.fr/token", parsed.TokenURI)
		require.Equal(t, "s3nsapis.fr", parsed.UniverseDomain)
	})

	t.Run("accepts s3nsapis.fr for accessToken and oauthPassthrough", func(t *testing.T) {
		inst, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"accessToken","defaultProject":"s3ns:project-1","universeDomain":"s3nsapis.fr"}`),
			DecryptedSecureJSONData: map[string]string{"accessToken": "sovereign-token"},
		})
		require.NoError(t, err)
		ds := inst.(*CloudLoggingDatasource)
		defer ds.Dispose()
		require.Equal(t, "s3nsapis.fr", ds.universeDomain)

		oauthInst, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData: json.RawMessage(`{"oauthPassThru":true,"authenticationType":"oauthPassthrough","defaultProject":"s3ns:project-1","universeDomain":"s3nsapis.fr"}`),
		})
		require.NoError(t, err)
		oauthDS := oauthInst.(*CloudLoggingDatasource)
		require.Equal(t, "s3nsapis.fr", oauthDS.universeDomain)
	})

	t.Run("rejects mismatched universeDomain/tokenUri pairs and non-allowlisted domains", func(t *testing.T) {
		_, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"accessToken","defaultProject":"s3ns:project-1","universeDomain":"attacker.example"}`),
			DecryptedSecureJSONData: map[string]string{"accessToken": "sovereign-token"},
		})
		require.ErrorContains(t, err, "universeDomain is restricted")

		_, err = NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@s3ns-project.iam.gserviceaccount.com","defaultProject":"s3ns:project-1","tokenUri":"https://oauth2.googleapis.com/token","universeDomain":"s3nsapis.fr"}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.ErrorContains(t, err, `tokenUri is restricted to "https://oauth2.s3nsapis.fr/token"`)

		_, err = NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@s3ns-project.iam.gserviceaccount.com","defaultProject":"s3ns:project-1","tokenUri":"http://oauth2.s3nsapis.fr/token","universeDomain":"s3nsapis.fr"}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.ErrorContains(t, err, `tokenUri is restricted to "https://oauth2.s3nsapis.fr/token"`)

		_, err = NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@test-project.iam.gserviceaccount.com","defaultProject":"test-project","tokenUri":"https://oauth2.s3nsapis.fr/token"}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.ErrorContains(t, err, `tokenUri is restricted to "https://oauth2.googleapis.com/token"`)
	})
}

func TestCreateOauthClient_Success(t *testing.T) {
	ds := &CloudLoggingDatasource{
		oauthPassThrough: true,
	}

	headers := map[string]string{
		"Authorization": "Bearer test-token-123",
	}

	client, err := ds.CreateOauthClient(context.Background(), headers)
	require.NoError(t, err)
	require.NotNil(t, client)
	defer client.Close()
}

func TestCreateOauthClient_MissingAuthHeader(t *testing.T) {
	ds := &CloudLoggingDatasource{
		oauthPassThrough: true,
	}

	headers := map[string]string{}

	client, err := ds.CreateOauthClient(context.Background(), headers)
	require.Error(t, err)
	require.ErrorContains(t, err, "missing or invalid Authorization header")
	require.Nil(t, client)
}

func TestCreateOauthClient_InvalidAuthHeader(t *testing.T) {
	ds := &CloudLoggingDatasource{
		oauthPassThrough: true,
	}

	headers := map[string]string{
		"Authorization": "Basic invalid-auth",
	}

	client, err := ds.CreateOauthClient(context.Background(), headers)
	require.Error(t, err)
	require.ErrorContains(t, err, "missing or invalid Authorization header")
	require.Nil(t, client)
}

// TestNewCloudLoggingDatasource_JWTPreferredOverLingeringAccessToken verifies
// that when a user selects JWT auth and provides a privateKey, a lingering
// accessToken in secureJsonData does NOT override the auth type (issue #151).
func TestNewCloudLoggingDatasource_JWTPreferredOverLingeringAccessToken(t *testing.T) {
	jsonData := `{"authenticationType": "jwt", "clientEmail": "test@test.iam.gserviceaccount.com", "defaultProject": "test-project", "tokenUri": "https://oauth2.googleapis.com/token"}`
	settings := backend.DataSourceInstanceSettings{
		JSONData: []byte(jsonData),
		DecryptedSecureJSONData: map[string]string{
			"privateKey":  "-----BEGIN RSA PRIVATE KEY-----\ntest\n-----END RSA PRIVATE KEY-----\n",
			"accessToken": "lingering-access-token",
		},
	}

	// NewCloudLoggingDatasource will fail to create a real JWT client with
	// a fake key, but the important assertion is that it does NOT fail with
	// errMissingAccessToken — that would mean the access token override fired.
	_, err := NewCloudLoggingDatasource(context.Background(), settings)
	require.NotErrorIs(t, err, errMissingAccessToken, "JWT auth must be preferred over a lingering access token")
}

// TestNewCloudLoggingDatasource_AccessTokenFallbackWithoutPrivateKey verifies
// backward compat: if authenticationType defaults to jwt but no privateKey is
// present, a configured accessToken should still be used (pre-dropdown behavior).
func TestNewCloudLoggingDatasource_AccessTokenFallbackWithoutPrivateKey(t *testing.T) {
	jsonData := `{"authenticationType": "jwt", "defaultProject": "test-project"}`
	settings := backend.DataSourceInstanceSettings{
		JSONData: []byte(jsonData),
		DecryptedSecureJSONData: map[string]string{
			"accessToken": "my-access-token",
		},
	}

	instance, err := NewCloudLoggingDatasource(context.Background(), settings)
	require.NoError(t, err)
	require.NotNil(t, instance)
}

func TestNewCloudLoggingDatasource_AuthOverride(t *testing.T) {
	// Test case 1: JWT auth type + Private Key + Access Token => Should use JWT
	t.Run("JWT Auth with both private key and access token", func(t *testing.T) {
		jsonData := `{"authenticationType": "jwt", "defaultProject": "test-project"}`
		settings := backend.DataSourceInstanceSettings{
			JSONData: []byte(jsonData),
			DecryptedSecureJSONData: map[string]string{
				"privateKey":   "dummy-private-key",
				accessTokenKey: "dummy-access-token",
			},
		}

		_, err := NewCloudLoggingDatasource(context.Background(), settings)
		require.Error(t, err)
		require.NotEqual(t, errMissingAccessToken, err)
		require.Contains(t, err.Error(), "create client")
	})

	// Test case 2: JWT auth type + NO Private Key + Access Token => Should use Access Token
	t.Run("JWT Auth with NO private key and access token", func(t *testing.T) {
		jsonData := `{"authenticationType": "jwt", "defaultProject": "test-project"}`
		settings := backend.DataSourceInstanceSettings{
			JSONData: []byte(jsonData),
			DecryptedSecureJSONData: map[string]string{
				accessTokenKey: "dummy-access-token",
			},
		}

		inst, err := NewCloudLoggingDatasource(context.Background(), settings)
		require.NoError(t, err)
		require.NotNil(t, inst)

		ds := inst.(*CloudLoggingDatasource)
		require.NotNil(t, ds.client)
	})

	// Test case 3: OAuth auth type + Access Token => Should use OAuth Passthrough
	t.Run("OAuth Auth with lingering access token", func(t *testing.T) {
		jsonData := `{"oauthPassThru": true, "authenticationType": "oauthPassthrough", "defaultProject": "test-project"}`
		settings := backend.DataSourceInstanceSettings{
			JSONData: []byte(jsonData),
			DecryptedSecureJSONData: map[string]string{
				accessTokenKey: "dummy-access-token",
			},
		}

		inst, err := NewCloudLoggingDatasource(context.Background(), settings)
		require.NoError(t, err)
		require.NotNil(t, inst)

		ds, ok := inst.(*CloudLoggingDatasource)
		require.True(t, ok)
		require.Equal(t, true, ds.oauthPassThrough)
	})
}

// testPrivateKeyPEM returns a freshly generated PKCS#8 private key in PEM
// form, i.e. what the `private_key` field of a service account JSON file
// contains once its JSON escapes are decoded.
func testPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

const jwtJSONData = `{"authenticationType": "jwt", "clientEmail": "sa@test-project.iam.gserviceaccount.com", "defaultProject": "test-project", "tokenUri": "https://oauth2.googleapis.com/token"}`

func TestNewCloudLoggingDatasource_JWTPrivateKey(t *testing.T) {
	pemKey := testPrivateKeyPEM(t)

	t.Run("key with real line breaks", func(t *testing.T) {
		inst, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                []byte(jwtJSONData),
			DecryptedSecureJSONData: map[string]string{"privateKey": pemKey},
		})
		require.NoError(t, err)
		require.NotNil(t, inst.(*CloudLoggingDatasource).client)
	})

	// Regression for #76 / #202: keys provisioned via YAML, Terraform or env
	// vars often keep the JSON file's literal `\n` escapes.
	t.Run("key with literal backslash-n escapes", func(t *testing.T) {
		escaped := strings.ReplaceAll(pemKey, "\n", `\n`)
		require.NotContains(t, escaped, "\n")
		inst, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                []byte(jwtJSONData),
			DecryptedSecureJSONData: map[string]string{"privateKey": escaped},
		})
		require.NoError(t, err)
		require.NotNil(t, inst.(*CloudLoggingDatasource).client)
	})

	t.Run("key read from privateKeyPath", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "key.pem")
		require.NoError(t, os.WriteFile(path, []byte(pemKey), 0o600))
		jsonData := strings.TrimSuffix(jwtJSONData, "}") + `, "privateKeyPath": "` + path + `"}`
		inst, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData: []byte(jsonData),
		})
		require.NoError(t, err)
		require.NotNil(t, inst.(*CloudLoggingDatasource).client)
	})

	t.Run("unreadable privateKeyPath is reported", func(t *testing.T) {
		jsonData := strings.TrimSuffix(jwtJSONData, "}") + `, "privateKeyPath": "/nonexistent/key.pem"}`
		_, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData: []byte(jsonData),
		})
		require.ErrorContains(t, err, "read private key")
		require.NotContains(t, err.Error(), "/nonexistent/key.pem")
	})

	t.Run("missing key", func(t *testing.T) {
		_, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData: []byte(jwtJSONData),
		})
		require.ErrorIs(t, err, errMissingCredentials)
	})

	t.Run("malformed key gets an explanatory error", func(t *testing.T) {
		_, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                []byte(jwtJSONData),
			DecryptedSecureJSONData: map[string]string{"privateKey": "-----BEGIN PRIVATE KEY-----\nnot-a-key\n-----END PRIVATE KEY-----\n"},
		})
		require.ErrorContains(t, err, "create client")
		require.ErrorContains(t, err, "including its line breaks")
	})
}

// responseSender implements backend.CallResourceResponseSender for testing
type responseSender struct {
	resp *backend.CallResourceResponse
}

func (s *responseSender) Send(resp *backend.CallResourceResponse) error {
	s.resp = resp
	return nil
}

func TestCallResource_Projects(t *testing.T) {
	expectedProjects := []string{"project-a", "project-b", "project-c", "project-d", "project-e"}

	client := mocks.NewAPI(t)
	client.On("ListProjects", mock.Anything, "").Return(expectedProjects, nil)

	ds := &CloudLoggingDatasource{
		client: client,
	}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "projects",
		URL:  "projects",
	}, sender)

	require.NoError(t, err)
	require.NotNil(t, sender.resp)
	require.Equal(t, 200, sender.resp.Status)

	var projects []string
	err = json.Unmarshal(sender.resp.Body, &projects)
	require.NoError(t, err)
	require.Equal(t, expectedProjects, projects)
	client.AssertExpectations(t)
}

func TestCallResource_ProjectsWithQuery(t *testing.T) {
	expectedProjects := []string{"proj-a"}

	client := mocks.NewAPI(t)
	client.On("ListProjects", mock.Anything, "proj-a").Return(expectedProjects, nil)

	ds := &CloudLoggingDatasource{
		client: client,
	}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "projects",
		URL:  "projects?query=proj-a",
	}, sender)

	require.NoError(t, err)
	require.NotNil(t, sender.resp)
	require.Equal(t, 200, sender.resp.Status)

	var projects []string
	err = json.Unmarshal(sender.resp.Body, &projects)
	require.NoError(t, err)
	require.Equal(t, expectedProjects, projects)
	client.AssertExpectations(t)
}

func TestSanitizeErrorMessage_HTML(t *testing.T) {
	htmlErr := errors.New(`<html><head> <meta http-equiv="content-type" content="text/html;charset=utf-8"> <title>502 Server Error</title> </head> <body text=#000000 bgcolor=#ffffff> <h1>Error: Server Error</h1> <h2>The server encountered a temporary error and could not complete your request.<p>Please try again in 30 seconds.</h2> <h2></h2> </body></html>`)
	result := sanitizeErrorMessage(htmlErr)
	require.NotContains(t, result, "<html")
	require.NotContains(t, result, "<h1>")
	require.Contains(t, result, "Universe Domain")
}

func TestSanitizeErrorMessage_GRPCContentType(t *testing.T) {
	// Simulate gRPC transport error that doesn't include the full HTML body
	// but does mention the content-type text/html
	grpcErr := errors.New(`rpc error: code = Unavailable desc = transport: received the unexpected content-type "text/html;charset=utf-8"`)
	result := sanitizeErrorMessage(grpcErr)
	require.NotContains(t, result, "text/html")
	require.Contains(t, result, "Universe Domain")
}

func TestSanitizeErrorMessage_PlainText(t *testing.T) {
	// Non-gRPC errors must not be returned verbatim.
	plainErr := errors.New("connection refused to 10.0.0.1")
	require.Equal(t, defaultErrorMessage, sanitizeErrorMessage(plainErr))

	// Genuine gRPC status errors keep only status code and message.
	grpcErr := fmt.Errorf("query prefix: %w", status.Error(codes.NotFound, "Requested entity was not found."))
	require.Equal(t, "rpc error: code = NotFound desc = Requested entity was not found.", sanitizeErrorMessage(grpcErr))
}

func TestCallResource_LogBuckets_MissingProjectId(t *testing.T) {
	client := mocks.NewAPI(t)
	ds := &CloudLoggingDatasource{client: client}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "logBuckets",
		URL:  "logBuckets",
	}, sender)

	require.NoError(t, err)
	require.NotNil(t, sender.resp)
	require.Equal(t, 400, sender.resp.Status)
	require.Contains(t, string(sender.resp.Body), "ProjectId")
}

func TestCallResource_LogViews_MissingProjectId(t *testing.T) {
	client := mocks.NewAPI(t)
	ds := &CloudLoggingDatasource{client: client}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "logViews",
		URL:  "logViews?BucketId=global%2Fbuckets%2F_Default",
	}, sender)

	require.NoError(t, err)
	require.NotNil(t, sender.resp)
	require.Equal(t, 400, sender.resp.Status)
	require.Contains(t, string(sender.resp.Body), "ProjectId")
}

func TestCallResource_LogViews_MissingBucketId(t *testing.T) {
	client := mocks.NewAPI(t)
	ds := &CloudLoggingDatasource{client: client}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "logViews",
		URL:  "logViews?ProjectId=my-project",
	}, sender)

	require.NoError(t, err)
	require.NotNil(t, sender.resp)
	require.Equal(t, 400, sender.resp.Status)
	require.Contains(t, string(sender.resp.Body), "BucketId")
}

func TestCallResource_ProjectExists(t *testing.T) {
	client := mocks.NewAPI(t)
	client.On("ProjectExists", mock.Anything, "my-project").Return(true, nil)
	ds := &CloudLoggingDatasource{client: client}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "projectExists",
		URL:  "projectExists?ProjectId=my-project",
	}, sender)

	require.NoError(t, err)
	require.Equal(t, 200, sender.resp.Status)
	require.Equal(t, "true", string(sender.resp.Body))
}

func TestCallResource_ProjectExists_MissingProjectId(t *testing.T) {
	client := mocks.NewAPI(t)
	ds := &CloudLoggingDatasource{client: client}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "projectExists",
		URL:  "projectExists",
	}, sender)

	require.NoError(t, err)
	require.Equal(t, 400, sender.resp.Status)
	require.Contains(t, string(sender.resp.Body), "ProjectId")
}

func TestCallResource_ProjectExists_NotFound(t *testing.T) {
	client := mocks.NewAPI(t)
	client.On("ProjectExists", mock.Anything, "missing-project").Return(false, nil)
	ds := &CloudLoggingDatasource{client: client}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "projectExists",
		URL:  "projectExists?ProjectId=missing-project",
	}, sender)

	require.NoError(t, err)
	require.Equal(t, 200, sender.resp.Status)
	require.Equal(t, "false", string(sender.resp.Body))
	client.AssertExpectations(t)
}

func TestCallResource_ProjectExists_Error(t *testing.T) {
	rec := installCaptureLogger(t)
	client := mocks.NewAPI(t)
	client.On("ProjectExists", mock.Anything, "my-project").Return(false, errors.New("backend unavailable RAW_SECRET"))
	ds := &CloudLoggingDatasource{client: client}

	sender := &responseSender{}
	err := ds.CallResource(context.Background(), &backend.CallResourceRequest{
		Path: "projectExists",
		URL:  "projectExists?ProjectId=my-project",
	}, sender)

	require.NoError(t, err)
	require.Equal(t, 502, sender.resp.Status)
	require.Contains(t, string(sender.resp.Body), defaultErrorMessage)
	require.NotContains(t, string(sender.resp.Body), "RAW_SECRET")
	require.NotContains(t, rec.joined(), "RAW_SECRET")
	client.AssertExpectations(t)
}

func TestCloudLoggingDatasource_Dispose_OAuthPassthrough(t *testing.T) {
	settings := backend.DataSourceInstanceSettings{
		JSONData: []byte(`{"oauthPassThru": true, "authenticationType": "oauthPassthrough", "defaultProject": "test-project"}`),
	}

	inst, err := NewCloudLoggingDatasource(context.Background(), settings)
	require.NoError(t, err)
	require.NotNil(t, inst)

	ds, ok := inst.(*CloudLoggingDatasource)
	require.True(t, ok)
	require.True(t, ds.oauthPassThrough)
	require.Nil(t, ds.client)
	require.NotPanics(t, ds.Dispose)
}

func TestBuildProxyConfig_Disabled(t *testing.T) {
	settings := backend.DataSourceInstanceSettings{
		JSONData: json.RawMessage(`{"authenticationType":"accessToken","timeout":12}`),
	}
	cfg, err := buildProxyConfig(context.Background(), settings)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Nil(t, cfg.GRPCDialOption)
	require.NotNil(t, cfg.HTTPClient)
	require.Equal(t, 12*time.Second, cfg.HTTPClient.Timeout)
	defer cfg.HTTPClient.CloseIdleConnections()
}

func assertTLS13OnlyAndVerifiesCert(t *testing.T, client *http.Client) {
	t.Helper()
	var offeredVersions []uint16
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	tlsSrv.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			offeredVersions = append([]uint16(nil), hello.SupportedVersions...)
			return nil, nil
		},
	}
	tlsSrv.StartTLS()
	defer tlsSrv.Close()

	resp, err := client.Get(tlsSrv.URL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err, "self-signed test cert must be rejected even when tlsSkipVerify is true")
	var unknownAuth x509.UnknownAuthorityError
	require.ErrorAs(t, err, &unknownAuth)
	require.Equal(t, []uint16{tls.VersionTLS13}, offeredVersions)
}

func TestBuildProxyConfig_DisabledAppliesTLS13AndDefaultTimeoutAndDropsAuthHeaders(t *testing.T) {
	grafanaCfg := backend.NewGrafanaCfg(map[string]string{
		featuretoggles.EnabledFeatures: featuretoggles.PluginsForceTLS13,
	})
	ctx := backend.WithGrafanaConfig(context.Background(), grafanaCfg)

	var seenAuth, seenCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenCustom = r.Header.Get("X-Custom-Secret")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	settings := backend.DataSourceInstanceSettings{
		BasicAuthEnabled: true,
		BasicAuthUser:    "user",
		JSONData:         json.RawMessage(`{"authenticationType":"accessToken","tlsSkipVerify":true,"httpHeaderName1":"X-Custom-Secret"}`),
		DecryptedSecureJSONData: map[string]string{
			"basicAuthPassword": "pw",
			"httpHeaderValue1":  "secret",
		},
	}

	cfg, err := buildProxyConfig(ctx, settings)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Nil(t, cfg.GRPCDialOption)
	require.NotNil(t, cfg.HTTPClient)
	defer cfg.HTTPClient.CloseIdleConnections()
	require.Equal(t, httpclient.DefaultTimeoutOptions.Timeout, cfg.HTTPClient.Timeout)

	assertTLS13OnlyAndVerifiesCert(t, cfg.HTTPClient)

	resp, err := cfg.HTTPClient.Get(srv.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Empty(t, seenAuth)
	require.Empty(t, seenCustom)
}

func TestBuildProxyConfig_DisabledIgnoresMalformedServerEnv(t *testing.T) {
	grafanaCfg := backend.NewGrafanaCfg(map[string]string{
		proxy.PluginSecureSocksProxyEnabled:       "true",
		proxy.PluginSecureSocksProxyAllowInsecure: "not-a-bool",
		featuretoggles.EnabledFeatures:            featuretoggles.PluginsForceTLS13,
	})
	ctx := backend.WithGrafanaConfig(context.Background(), grafanaCfg)
	settings := backend.DataSourceInstanceSettings{
		JSONData: json.RawMessage(`{"authenticationType":"accessToken","enableSecureSocksProxy":false}`),
	}

	cfg, err := buildProxyConfig(ctx, settings)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Nil(t, cfg.GRPCDialOption)
	require.NotNil(t, cfg.HTTPClient)
	defer cfg.HTTPClient.CloseIdleConnections()
	assertTLS13OnlyAndVerifiesCert(t, cfg.HTTPClient)
}

func TestBuildProxyConfig_ServerProxyDisabledReturnsDirectHTTPClient(t *testing.T) {
	grafanaCfg := backend.NewGrafanaCfg(map[string]string{
		proxy.PluginSecureSocksProxyEnabled: "false",
	})
	ctx := backend.WithGrafanaConfig(context.Background(), grafanaCfg)
	settings := backend.DataSourceInstanceSettings{
		Type:     "googlecloud-logging-datasource",
		Name:     "test-logging",
		JSONData: json.RawMessage(`{"authenticationType":"accessToken","enableSecureSocksProxy":true}`),
	}

	cfg, err := buildProxyConfig(ctx, settings)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Nil(t, cfg.GRPCDialOption)
	require.NotNil(t, cfg.HTTPClient)
	defer cfg.HTTPClient.CloseIdleConnections()
}

func TestBuildProxyConfig_Enabled(t *testing.T) {
	grafanaCfg := backend.NewGrafanaCfg(map[string]string{
		proxy.PluginSecureSocksProxyEnabled:       "true",
		proxy.PluginSecureSocksProxyProxyAddress:  "127.0.0.1:5555",
		proxy.PluginSecureSocksProxyAllowInsecure: "true",
	})
	ctx := backend.WithGrafanaConfig(context.Background(), grafanaCfg)
	settings := backend.DataSourceInstanceSettings{
		Type:     "googlecloud-logging-datasource",
		Name:     "test-logging",
		JSONData: json.RawMessage(`{"authenticationType":"accessToken","enableSecureSocksProxy":true}`),
	}

	cfg, err := buildProxyConfig(ctx, settings)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.NotNil(t, cfg.GRPCDialOption)
	require.NotNil(t, cfg.HTTPClient)
}

func TestNewCloudLoggingDatasource_PDCEnabled(t *testing.T) {
	grafanaCfg := backend.NewGrafanaCfg(map[string]string{
		proxy.PluginSecureSocksProxyEnabled:       "true",
		proxy.PluginSecureSocksProxyProxyAddress:  "127.0.0.1:5555",
		proxy.PluginSecureSocksProxyAllowInsecure: "true",
	})
	ctx := backend.WithGrafanaConfig(context.Background(), grafanaCfg)

	t.Run("accessToken datasource stores proxy config", func(t *testing.T) {
		inst, err := NewCloudLoggingDatasource(ctx, backend.DataSourceInstanceSettings{
			Type:                    "googlecloud-logging-datasource",
			Name:                    "test-logging",
			JSONData:                json.RawMessage(`{"authenticationType":"accessToken","enableSecureSocksProxy":true}`),
			DecryptedSecureJSONData: map[string]string{"accessToken": "test-token"},
		})
		require.NoError(t, err)
		ds := inst.(*CloudLoggingDatasource)
		defer ds.Dispose()
		require.NotNil(t, ds.proxyCfg)
		require.NotNil(t, ds.proxyCfg.GRPCDialOption)
		require.NotNil(t, ds.proxyCfg.HTTPClient)
	})

	t.Run("oauthPassthrough datasource stores proxy config", func(t *testing.T) {
		inst, err := NewCloudLoggingDatasource(ctx, backend.DataSourceInstanceSettings{
			Type:     "googlecloud-logging-datasource",
			Name:     "test-logging",
			JSONData: json.RawMessage(`{"authenticationType":"oauthPassthrough","oauthPassThru":true,"enableSecureSocksProxy":true}`),
		})
		require.NoError(t, err)
		ds := inst.(*CloudLoggingDatasource)
		defer ds.Dispose()
		require.True(t, ds.oauthPassThrough)
		require.NotNil(t, ds.proxyCfg)
		require.NotNil(t, ds.proxyCfg.HTTPClient)
		require.NotNil(t, ds.proxyCfg.MetadataHTTPClient)
	})
}

type testCaptureLogger struct {
	mu      sync.Mutex
	entries []string
}

func installCaptureLogger(t *testing.T) *testCaptureLogger {
	t.Helper()
	orig := log.DefaultLogger
	rec := &testCaptureLogger{}
	log.DefaultLogger = rec
	t.Cleanup(func() { log.DefaultLogger = orig })
	return rec
}

func (l *testCaptureLogger) record(level, msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, fmt.Sprintf("%s %s %v", level, msg, args))
}

func (l *testCaptureLogger) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.entries, "\n")
}

func (l *testCaptureLogger) Debug(msg string, args ...any)            { l.record("DEBUG", msg, args...) }
func (l *testCaptureLogger) Info(msg string, args ...any)             { l.record("INFO", msg, args...) }
func (l *testCaptureLogger) Warn(msg string, args ...any)             { l.record("WARN", msg, args...) }
func (l *testCaptureLogger) Error(msg string, args ...any)            { l.record("ERROR", msg, args...) }
func (l *testCaptureLogger) With(_ ...any) log.Logger                 { return l }
func (l *testCaptureLogger) Level() log.Level                         { return log.Debug }
func (l *testCaptureLogger) FromContext(_ context.Context) log.Logger { return l }

func stubGCEDefaultProject(t *testing.T, fn func(context.Context, *http.Client, *http.Client) (string, error)) {
	t.Helper()
	orig := gceDefaultProject
	gceDefaultProject = fn
	t.Cleanup(func() { gceDefaultProject = orig })
}

func baseTransport(t *testing.T, c *http.Client) *http.Transport {
	t.Helper()
	it, ok := c.Transport.(*idleClosingTransport)
	require.True(t, ok, "credential client transport should expose its base *http.Transport")
	require.NotNil(t, it.base)
	return it.base
}

func TestBuildProxyConfig_MetadataClientBypassesProxyAndPDC(t *testing.T) {
	grafanaCfg := backend.NewGrafanaCfg(map[string]string{
		proxy.PluginSecureSocksProxyEnabled:       "true",
		proxy.PluginSecureSocksProxyProxyAddress:  "127.0.0.1:1",
		proxy.PluginSecureSocksProxyAllowInsecure: "true",
	})
	ctx := backend.WithGrafanaConfig(context.Background(), grafanaCfg)
	settings := backend.DataSourceInstanceSettings{
		Type:     "googlecloud-logging-datasource",
		Name:     "test-logging",
		JSONData: json.RawMessage(`{"authenticationType":"gce","enableSecureSocksProxy":true,"timeout":20}`),
	}

	cfg, err := buildProxyConfig(ctx, settings)
	require.NoError(t, err)
	require.NotNil(t, cfg.MetadataHTTPClient)
	require.Equal(t, 20*time.Second, cfg.HTTPClient.Timeout)
	require.Equal(t, metadataRequestTimeout, cfg.MetadataHTTPClient.Timeout)
	require.Nil(t, baseTransport(t, cfg.MetadataHTTPClient).Proxy, "metadata client must not use HTTP_PROXY")
	require.NotNil(t, baseTransport(t, cfg.HTTPClient).Proxy, "control: auth client honors proxy env vars")

	// With PDC pointing at an unreachable port, the metadata client still
	// connects directly while the auth client fails through the SOCKS5 proxy.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	resp, err := cfg.MetadataHTTPClient.Get(srv.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()

	_, err = cfg.HTTPClient.Get(srv.URL)
	require.Error(t, err, "auth client should attempt to dial through PDC when enabled")

	shortCfg, err := buildProxyConfig(context.Background(), backend.DataSourceInstanceSettings{
		JSONData: json.RawMessage(`{"timeout":1}`),
	})
	require.NoError(t, err)
	require.Equal(t, 1*time.Second, shortCfg.MetadataHTTPClient.Timeout)
}

func TestCredentialHTTPClients_SkipContextualMiddleware(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var captured atomic.Int32
	ctx := httpclient.WithContextualMiddleware(context.Background(), httpclient.NamedMiddlewareFunc("capture", func(_ httpclient.Options, next http.RoundTripper) http.RoundTripper {
		return httpclient.RoundTripperFunc(func(r *http.Request) (*http.Response, error) {
			captured.Add(1)
			return next.RoundTrip(r)
		})
	}))
	get := func(c *http.Client) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		require.NoError(t, err)
		resp, err := c.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
	}

	defaultClient, err := httpclient.New()
	require.NoError(t, err)
	get(defaultClient)
	require.Equal(t, int32(1), captured.Load())

	proxyCfg, err := buildProxyConfig(context.Background(), backend.DataSourceInstanceSettings{})
	require.NoError(t, err)
	get(proxyCfg.HTTPClient)
	get(proxyCfg.MetadataHTTPClient)
	require.Equal(t, int32(1), captured.Load(), "credential clients must not run contextual middlewares such as HAR capture")
}

func TestDispose_ClosesIdleCredentialConnections(t *testing.T) {
	var closed atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			closed.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	proxyCfg, err := buildProxyConfig(context.Background(), backend.DataSourceInstanceSettings{})
	require.NoError(t, err)
	for _, c := range []*http.Client{proxyCfg.HTTPClient, proxyCfg.MetadataHTTPClient} {
		resp, err := c.Get(srv.URL)
		require.NoError(t, err)
		_ = resp.Body.Close()
	}

	ds := &CloudLoggingDatasource{proxyCfg: proxyCfg}
	ds.Dispose()
	require.Eventually(t, func() bool { return closed.Load() == 2 }, 5*time.Second, 10*time.Millisecond)
}

func TestCallResource_SanitizesErrorsAndLogs(t *testing.T) {
	impErr := status.Error(codes.Unauthenticated, `transport: per-RPC creds failed due to error: impersonate: status code 403: {"error":"RAW_IAM_SECRET"}`)
	authErr := errors.New(`auth: "invalid_grant" "RAW_OAUTH_SECRET"`)

	t.Run("gceDefaultProject forwards SDK clients and sanitizes unwrapped auth error", func(t *testing.T) {
		rec := installCaptureLogger(t)
		wantAuth := &http.Client{Timeout: 3 * time.Second}
		wantMeta := &http.Client{Timeout: 2 * time.Second}
		stubGCEDefaultProject(t, func(_ context.Context, auth, meta *http.Client) (string, error) {
			require.Same(t, wantAuth, auth)
			require.Same(t, wantMeta, meta)
			return "", authErr
		})
		ds := &CloudLoggingDatasource{proxyCfg: &cloudlogging.ProxyConfig{HTTPClient: wantAuth, MetadataHTTPClient: wantMeta}}
		sender := &responseSender{}
		err := ds.CallResource(context.Background(), &backend.CallResourceRequest{Path: "gceDefaultProject", URL: "gceDefaultProject"}, sender)
		require.NoError(t, err)
		require.Equal(t, 502, sender.resp.Status)
		require.Contains(t, string(sender.resp.Body), healthAuthErrorMessage+" (invalid_grant)")
		require.NotContains(t, string(sender.resp.Body), "RAW_OAUTH_SECRET")
		require.NotContains(t, rec.joined(), "RAW_OAUTH_SECRET")
	})

	for _, tc := range []struct {
		name  string
		path  string
		url   string
		setup func(*mocks.API)
	}{
		{name: "projects", path: "projects", url: "projects", setup: func(m *mocks.API) { m.On("ListProjects", mock.Anything, "").Return(nil, impErr) }},
		{name: "logBuckets", path: "logBuckets", url: "logBuckets?ProjectId=p", setup: func(m *mocks.API) { m.On("ListProjectBuckets", mock.Anything, "p").Return(nil, impErr) }},
		{name: "logViews", path: "logViews", url: "logViews?ProjectId=p&BucketId=b", setup: func(m *mocks.API) { m.On("ListProjectBucketViews", mock.Anything, "p", "b").Return(nil, impErr) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := installCaptureLogger(t)
			client := mocks.NewAPI(t)
			tc.setup(client)
			ds := &CloudLoggingDatasource{client: client}
			sender := &responseSender{}
			err := ds.CallResource(context.Background(), &backend.CallResourceRequest{Path: tc.path, URL: tc.url}, sender)
			require.NoError(t, err)
			require.Equal(t, 502, sender.resp.Status)
			require.Contains(t, string(sender.resp.Body), "service account impersonation failed (HTTP 403)")
			require.NotContains(t, string(sender.resp.Body), "RAW_IAM_SECRET")
			require.Contains(t, rec.joined(), "code Unauthenticated")
			require.NotContains(t, rec.joined(), "RAW_IAM_SECRET")
		})
	}
}

func TestCheckHealth_SanitizesErrorsAndLogs(t *testing.T) {
	newReq := func(jsonData string) *backend.CheckHealthRequest {
		return &backend.CheckHealthRequest{
			PluginContext: backend.PluginContext{
				DataSourceInstanceSettings: &backend.DataSourceInstanceSettings{JSONData: []byte(jsonData)},
			},
		}
	}

	t.Run("missing oauth header", func(t *testing.T) {
		rec := installCaptureLogger(t)
		ds := &CloudLoggingDatasource{oauthPassThrough: true}
		res, err := ds.CheckHealth(context.Background(), newReq(`{"authenticationType":"oauthPassthrough"}`))
		require.NoError(t, err)
		require.Equal(t, backend.HealthStatusError, res.Status)
		require.Equal(t, "missing or invalid Authorization header", res.Message)
		require.Contains(t, rec.joined(), "missing or invalid Authorization header")
	})

	t.Run("invalid JSON", func(t *testing.T) {
		ds := &CloudLoggingDatasource{}
		res, err := ds.CheckHealth(context.Background(), newReq(`{bad`))
		require.NoError(t, err)
		require.Equal(t, backend.HealthStatusError, res.Status)
		require.Equal(t, "failed to parse configuration", res.Message)
	})

	t.Run("GCE default project lookup error", func(t *testing.T) {
		rec := installCaptureLogger(t)
		stubGCEDefaultProject(t, func(context.Context, *http.Client, *http.Client) (string, error) {
			return "", errors.New("credentials: could not find default credentials: RAW_SECRET")
		})
		ds := &CloudLoggingDatasource{}
		res, err := ds.CheckHealth(context.Background(), newReq(`{"authenticationType":"gce"}`))
		require.NoError(t, err)
		require.Equal(t, backend.HealthStatusError, res.Status)
		require.Equal(t, gceDefaultProjectErrorMessage, res.Message)
		require.Contains(t, rec.joined(), cloudlogging.ADCNotFoundMessage)
		require.NotContains(t, rec.joined(), "RAW_SECRET")
	})

	t.Run("no entries and timeout preserve messages", func(t *testing.T) {
		for _, tc := range []struct {
			err  error
			want string
		}{
			{err: cloudlogging.ErrNoEntries, want: "failed to run test query: no entries"},
			{err: cloudlogging.ErrTimeout, want: "failed to run test query: list entries: timeout"},
		} {
			client := mocks.NewAPI(t)
			client.On("TestConnection", mock.Anything, "p").Return(tc.err)
			ds := &CloudLoggingDatasource{client: client}
			res, err := ds.CheckHealth(context.Background(), newReq(`{"authenticationType":"accessToken","defaultProject":"p"}`))
			require.NoError(t, err)
			require.Equal(t, backend.HealthStatusError, res.Status)
			require.Equal(t, tc.want, res.Message)
		}
	})

	t.Run("impersonation 403 error is sanitized in response and log", func(t *testing.T) {
		rec := installCaptureLogger(t)
		client := mocks.NewAPI(t)
		client.On("TestConnection", mock.Anything, "p").Return(fmt.Errorf("list entries: %w",
			status.Error(codes.Unauthenticated, `transport: per-RPC creds failed due to error: impersonate: status code 403: {"error":"RAW_HEALTH_BODY"}`)))
		ds := &CloudLoggingDatasource{client: client}
		res, err := ds.CheckHealth(context.Background(), newReq(`{"authenticationType":"accessToken","defaultProject":"p"}`))
		require.NoError(t, err)
		require.Equal(t, backend.HealthStatusError, res.Status)
		require.Contains(t, res.Message, "service account impersonation failed (HTTP 403)")
		require.NotContains(t, res.Message, "RAW_HEALTH_BODY")
		require.Contains(t, rec.joined(), "code Unauthenticated")
		require.NotContains(t, rec.joined(), "RAW_HEALTH_BODY")
	})

	t.Run("genuine gRPC error keeps code and message", func(t *testing.T) {
		client := mocks.NewAPI(t)
		client.On("TestConnection", mock.Anything, "p").Return(fmt.Errorf("list entries: %w",
			status.Error(codes.PermissionDenied, "caller lacks logging.logEntries.list")))
		ds := &CloudLoggingDatasource{client: client}
		res, err := ds.CheckHealth(context.Background(), newReq(`{"authenticationType":"accessToken","defaultProject":"p"}`))
		require.NoError(t, err)
		require.Equal(t, "failed to run test query: rpc error: code = PermissionDenied desc = caller lacks logging.logEntries.list", res.Message)
	})
}

func TestNewCloudLoggingDatasource_MissingImpersonationTarget(t *testing.T) {
	_, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
		JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@p.iam.gserviceaccount.com","usingImpersonation":true}`),
		DecryptedSecureJSONData: map[string]string{"privateKey": testPrivateKeyPEM(t)},
	})
	require.ErrorContains(t, err, "target service account must be provided")
}

func TestQueryData_TimeoutIsNotReportedAsCredentialsProblem(t *testing.T) {
	client := mocks.NewAPI(t)
	client.On("ListLogs", mock.Anything, mock.Anything).Return(nil, context.DeadlineExceeded)
	ds := &CloudLoggingDatasource{client: client}

	resp, err := ds.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{{RefID: "A", JSON: []byte(`{"projectId":"p","queryText":"severity=ERROR"}`)}},
	})
	require.NoError(t, err)
	require.EqualError(t, resp.Responses["A"].Error, "query: the request timed out; try a shorter time range or a more specific filter")
}

func TestNewCloudLoggingDatasource_SetupErrorCauses(t *testing.T) {
	keyPEM := testPrivateKeyPEM(t)
	pastedKey, err := json.Marshal(map[string]string{"authenticationType": "jwt", "privateKeyPath": keyPEM})
	require.NoError(t, err)
	notJSON := filepath.Join(t.TempDir(), "adc.json")
	require.NoError(t, os.WriteFile(notJSON, []byte("not json"), 0o600))
	proxyCfg := backend.NewGrafanaCfg(map[string]string{
		proxy.PluginSecureSocksProxyEnabled:      "true",
		proxy.PluginSecureSocksProxyProxyAddress: "127.0.0.1:1",
		proxy.PluginSecureSocksProxyRootCAs:      "/nonexistent/ca.pem",
	})

	tests := []struct {
		name     string
		ctx      context.Context
		jsonData string
		adc      string
		wantErr  string
		wantLog  string // "" means nothing is logged
	}{
		{
			name:     "wrong type in the settings names the field",
			jsonData: `{"authenticationType":"jwt","usingImpersonation":"true"}`,
			wantErr:  "unmarshal: json: cannot unmarshal string into Go struct field config.usingImpersonation of type bool",
		},
		{
			name:     "missing privateKeyPath file",
			jsonData: `{"authenticationType":"jwt","privateKeyPath":"/nonexistent/key.pem"}`,
			wantErr:  "read private key: " + privateKeyReadErrorMessage,
			wantLog:  "step read private key error cannot read the configured file: no such file or directory",
		},
		{
			name:     "key pasted into privateKeyPath",
			jsonData: string(pastedKey),
			wantErr:  "read private key: " + privateKeyReadErrorMessage,
			wantLog:  "step read private key error cannot read the configured file: ",
		},
		{
			name:     "missing credentials file",
			jsonData: `{"authenticationType":"gce"}`,
			adc:      "/nonexistent/adc.json",
			wantErr:  "create client: " + clientInitErrorMessage,
			wantLog:  "step create client error cannot read the configured file: no such file or directory",
		},
		{
			name:     "key JSON pasted into GOOGLE_APPLICATION_CREDENTIALS",
			jsonData: `{"authenticationType":"gce"}`,
			adc:      `{"type":"service_account","private_key":"` + strings.ReplaceAll(keyPEM, "\n", `\n`) + `"}`,
			wantErr:  "create client: " + clientInitErrorMessage,
			wantLog:  "step create client error cannot read the configured file: ",
		},
		{
			name:     "credentials file is not JSON",
			jsonData: `{"authenticationType":"gce"}`,
			adc:      notJSON,
			wantErr:  "create client: " + clientInitErrorMessage,
			wantLog:  "step create client error invalid character",
		},
		{
			name:     "missing Secure SOCKS Proxy certificate",
			ctx:      backend.WithGrafanaConfig(context.Background(), proxyCfg),
			jsonData: `{"authenticationType":"gce","enableSecureSocksProxy":true}`,
			wantErr:  "configure proxy: " + httpSettingsErrorMessage,
			wantLog:  "step configure proxy error cannot read the configured file: no such file or directory",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := installCaptureLogger(t)
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", tt.adc)
			ctx := tt.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			_, err := NewCloudLoggingDatasource(ctx, backend.DataSourceInstanceSettings{JSONData: json.RawMessage(tt.jsonData)})
			require.EqualError(t, err, tt.wantErr)
			if tt.wantLog == "" {
				require.NotContains(t, rec.joined(), "ERROR")
			} else {
				require.Contains(t, rec.joined(), "ERROR failed to set up the data source [")
				require.Contains(t, rec.joined(), tt.wantLog)
			}
			// Neither the path nor a key pasted in its place may be reported.
			for _, secret := range []string{"PRIVATE KEY", keyPEM[60:100], "/nonexistent"} {
				require.NotContains(t, err.Error()+rec.joined(), secret)
			}
		})
	}

	t.Run("invalid inline key keeps its own message and is not logged", func(t *testing.T) {
		rec := installCaptureLogger(t)
		_, err := NewCloudLoggingDatasource(context.Background(), backend.DataSourceInstanceSettings{
			JSONData:                json.RawMessage(`{"authenticationType":"jwt","clientEmail":"sa@p.iam.gserviceaccount.com"}`),
			DecryptedSecureJSONData: map[string]string{"privateKey": "-----BEGIN PRIVATE KEY-----\nbm90LWEta2V5\n-----END PRIVATE KEY-----\n"},
		})
		require.EqualError(t, err, "create client: "+cloudlogging.InvalidPrivateKeyMessage)
		require.NotContains(t, rec.joined(), "ERROR")
	})
}
