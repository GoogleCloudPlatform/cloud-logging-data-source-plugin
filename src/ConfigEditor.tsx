/**
 * Copyright 2022 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

import { DataSourcePluginOptionsEditorProps, SelectableValue } from '@grafana/data';
import { ConnectionConfig, GoogleAuthType } from '@grafana/google-sdk';
import { config, DataSourcePicker } from '@grafana/runtime';
import { Checkbox, Field, FieldSet, Input, SecretInput, SecureSocksProxySettings, Select, TextArea } from '@grafana/ui';
import React, { PureComponent } from 'react';
import { authTypes, CloudLoggingOptions, DataSourceSecureJsonData, LogsToTracesOptions } from './types';

export type Props = DataSourcePluginOptionsEditorProps<CloudLoggingOptions, DataSourceSecureJsonData>;

export class ConfigEditor extends PureComponent<Props> {
  render() {
    const { options, onOptionsChange } = this.props;
    const secureJsonData = options.secureJsonData || {};
    const usingImpersonation = Boolean(options.jsonData.usingImpersonation);
    const serviceAccountToImpersonate = options.jsonData.serviceAccountToImpersonate || '';

    const handleImpersonationToggle = () => {
      onOptionsChange({
        ...options,
        jsonData: {
          ...options.jsonData,
          usingImpersonation: !usingImpersonation,
        },
      });
    };

    const handleAuthTypeChange = (e: SelectableValue<string>) => {
      if (e.value === 'oauthPassthrough') {
        onOptionsChange({
          ...options,
          jsonData: {
            ...options.jsonData,
            authenticationType: 'oauthPassthrough' as GoogleAuthType,
            oauthPassThru: true,
          },
        });
      } else {
        onOptionsChange({
          ...options,
          jsonData: {
            ...options.jsonData,
            authenticationType: (e.value as GoogleAuthType) || GoogleAuthType.JWT,
            oauthPassThru: false,
          },
          secureJsonData: {
            ...options.secureJsonData,
            accessToken: '',
          },
          secureJsonFields: {
            ...options.secureJsonFields,
            accessToken: false,
          },
        });
      }
    };

    return (
      <>
        <Field
          label={'Authentication'}
          description={'Choose the type of authentication for Google Cloud Logging services'}
          htmlFor="authentication-type"
        >
          <Select
            width={30}
            value={authTypes.find((opt) => opt.value === options.jsonData.authenticationType)}
            options={authTypes}
            onChange={handleAuthTypeChange}
            disabled={false}
          />
        </Field>
        {options.jsonData.authenticationType === GoogleAuthType.JWT ||
          options.jsonData.authenticationType === GoogleAuthType.GCE ? (
          <ConnectionConfig {...this.props}></ConnectionConfig>
        ) : null}
        {!options.jsonData.oauthPassThru ? (
          <div>
            <Checkbox
              label="To impersonate an existing Google Cloud service account."
              value={usingImpersonation}
              onChange={handleImpersonationToggle}
              onPointerEnterCapture={undefined}
              onPointerLeaveCapture={undefined}
            />
            {usingImpersonation && (
              <Field label="Service Account" htmlFor="serviceAccount">
                <Input
                  id="serviceAccount"
                  width={60}
                  value={serviceAccountToImpersonate}
                  onChange={(e: React.ChangeEvent<HTMLInputElement>) => {
                    onOptionsChange({
                      ...options,
                      jsonData: {
                        ...options.jsonData,
                        serviceAccountToImpersonate: e.currentTarget.value,
                      },
                    });
                  }}
                  onPointerEnterCapture={undefined}
                  onPointerLeaveCapture={undefined}
                />
              </Field>
            )}
          </div>
        ) : null}
        {options.jsonData.authenticationType === ('accessToken' as GoogleAuthType) ? (
          <>
            <p>
              Alternatively, configure a temporary access token and a project ID. This will override other
              authentication methods.
            </p>
            <Field label="Access Token">
              <SecretInput
                autoComplete="new-password"
                value={secureJsonData.accessToken || ''}
                onChange={(e: React.ChangeEvent<HTMLInputElement>) => {
                  onOptionsChange({
                    ...options,
                    secureJsonData: {
                      ...secureJsonData,
                      accessToken: e.target.value,
                    },
                  });
                }}
                isConfigured={!!options.secureJsonFields?.accessToken}
                onReset={() => {
                  onOptionsChange({
                    ...options,
                    secureJsonData: {
                      ...secureJsonData,
                      accessToken: '',
                    },
                    secureJsonFields: {
                      ...options.secureJsonFields,
                      accessToken: false,
                    },
                  });
                }}
                onPointerEnterCapture={undefined}
                onPointerLeaveCapture={undefined}
              />
            </Field>
          </>
        ) : null}
        {defaultProject(this.props)}
        {logsToTraces(this.props)}
        {Boolean((config as unknown as { secureSocksDSProxyEnabled?: boolean }).secureSocksDSProxyEnabled) && (
          <div data-testid="secure-socks-proxy-settings">
            <SecureSocksProxySettings options={options} onOptionsChange={onOptionsChange} />
          </div>
        )}
      </>
    );
  }
}

const logsToTraces = (props: Props) => {
  const { options, onOptionsChange } = props;
  // Merge-style updater so changing one option (e.g. swapping the trace
  // data source) never silently drops the others.
  const setLogsToTraces = (patch: Partial<LogsToTracesOptions>) =>
    onOptionsChange({
      ...options,
      jsonData: {
        ...options.jsonData,
        logsToTraces: { ...options.jsonData.logsToTraces, ...patch },
      },
    });
  return (
    <FieldSet label="Logs to traces">
      <Field
        label="Trace data source"
        description="Log entries containing a trace ID get a 'View trace' link that opens the selected Google Cloud Trace data source."
        htmlFor="logs-to-traces-datasource"
      >
        <DataSourcePicker
          inputId="logs-to-traces-datasource"
          // The link query built in datasource.ts uses Cloud Trace's query
          // shape, so only that datasource type can consume it.
          filter={(ds) => ds.type === 'googlecloud-trace-datasource'}
          noDefault={true}
          width={40}
          current={options.jsonData.logsToTraces?.datasourceUid ?? null}
          onChange={(ds) => setLogsToTraces({ datasourceUid: ds.uid })}
          onClear={() => setLogsToTraces({ datasourceUid: undefined })}
        />
      </Field>
      {/* Options survive clearing the picker, so keep the row visible while
          the flag is set — it must never become hidden, uneditable state. */}
      {(options.jsonData.logsToTraces?.datasourceUid || options.jsonData.logsToTraces?.projectIdFromQuery) && (
        <Checkbox
          id="logs-to-traces-project-from-query"
          label="Get trace project from the query"
          description="Use the query's project ID (or the default project) for 'View trace' links instead of the project in the log entry's trace field. If neither resolves, the link is omitted. Enable this when logs are routed through a central logging project that stamps its own ID into the trace path."
          value={options.jsonData.logsToTraces?.projectIdFromQuery ?? false}
          onChange={(e) => setLogsToTraces({ projectIdFromQuery: e.currentTarget.checked })}
          onPointerEnterCapture={undefined}
          onPointerLeaveCapture={undefined}
        />
      )}
    </FieldSet>
  );
};

const defaultProject = (props: Props) => {
  const { options, onOptionsChange } = props;
  return (
    <>
      <Field
        label="Default Project ID"
        description="Required for OAuth passthrough; optional override for GCE / local Application Default Credentials"
        htmlFor="default-project"
      >
        <Input
          id="default-project"
          autoComplete="off"
          value={options.jsonData.defaultProject || ''}
          onChange={(e: React.ChangeEvent<HTMLInputElement>) => {
            onOptionsChange({
              ...options,
              jsonData: {
                ...options.jsonData,
                defaultProject: e.target.value,
              },
            });
          }}
          onPointerEnterCapture={undefined}
          onPointerLeaveCapture={undefined}
        />
      </Field>
      <Field
        label="Universe Domain"
        description="Optional. Defaults to googleapis.com. Custom domains require setting GOOGLE_CLOUD_UNIVERSE_DOMAIN on the Grafana server (and forwarding host env vars on Grafana 12.4+)."
        htmlFor="universe-domain"
      >
        <Input
          id="universe-domain"
          autoComplete="off"
          placeholder="googleapis.com (default)"
          value={options.jsonData.universeDomain || ''}
          onChange={(e: React.ChangeEvent<HTMLInputElement>) => {
            onOptionsChange({
              ...options,
              jsonData: {
                ...options.jsonData,
                universeDomain: e.target.value,
              },
            });
          }}
          onPointerEnterCapture={undefined}
          onPointerLeaveCapture={undefined}
        />
      </Field>
      <Field
        label="Project List Filter"
        description="Enter project IDs or regex patterns, one per line. Only matching projects will appear in the project dropdown. Leave empty to show all projects."
      >
        <TextArea
          value={options.jsonData.projectListFilter || ''}
          placeholder={'my-project-id\nteam-.*\nprod-.*-logging'}
          rows={4}
          onChange={(e: React.ChangeEvent<HTMLTextAreaElement>) => {
            onOptionsChange({
              ...options,
              jsonData: {
                ...options.jsonData,
                projectListFilter: e.target.value,
              },
            });
          }}
          onPointerEnterCapture={undefined}
          onPointerLeaveCapture={undefined}
        />
      </Field>
      <Field
        label="Log Bucket Filter"
        description="Filter log buckets in dropdowns. Enter patterns one per line. Prefix a line with ! to exclude matching buckets. Without !, only matching buckets are included. Patterns are regex matched against the full bucket path. Leave empty to show all buckets."
      >
        <TextArea
          value={options.jsonData.logBucketFilter || ''}
          placeholder={'!.*/_Default\nmy-custom-bucket-.*'}
          rows={4}
          onChange={(e: React.ChangeEvent<HTMLTextAreaElement>) => {
            onOptionsChange({
              ...options,
              jsonData: {
                ...options.jsonData,
                logBucketFilter: e.target.value,
              },
            });
          }}
          onPointerEnterCapture={undefined}
          onPointerLeaveCapture={undefined}
        />
      </Field>
    </>
  );
};
