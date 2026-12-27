# mlflow-tools-mcp

Read-only tools over the OpenShift AI MLflow server: experiments, runs and
traces. Registered on the platform's MCP gateway
(`cluster/observability-mcp/`, prefix `mlflow_`), consumed through the
governed gateway like any other tool.

| tool | what it returns |
|---|---|
| `mlflow_list_experiments(workspace)` | the experiments of a workspace and the workspaces this server may read |
| `mlflow_search_traces(experiment, workspace, hours, status, tag, limit)` | traces newest first: time, duration, OK or ERROR, tags, request and response preview |
| `mlflow_get_trace(trace_id, workspace, detail)` | one trace span by span: depth, type, start offset, duration, status, error text, inputs and outputs |
| `mlflow_search_runs(experiment, workspace, filter, limit)` | runs newest first with status, times, parameters and latest metrics |

Guardrails: a workspace (an OpenShift project) must be on the
`MLFLOW_WORKSPACES` allow-list; the server's account holds Red Hat's
`mlflow-operator-mlflow-view` role there and no other permission, so it
cannot write; every text value is cut to a fixed length (previews by
default); credential-shaped strings and values under credential-like keys are
redacted from every response.

A caller that may use these tools can read every recorded agent turn in the
listed workspaces, prompt and answer included. Grant it per caller (the
annotation `agentoffice.ai/mcp-servers` on the caller's key Secret), not
platform-wide.

Build in-cluster: `oc apply -f cluster/observability-mcp/build/build-image.yaml`
once, then `oc create -f cluster/observability-mcp/build/run/taskrun.yaml`
(after pushing this directory), then bump the image tag in
`cluster/observability-mcp/mlflow-tools-deployment.yaml`.
