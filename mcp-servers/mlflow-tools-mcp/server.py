"""
mlflow-tools-mcp — governed, read-only tools over the OpenShift AI MLflow
server: its experiments, runs and traces.

Registered on the platform's Kuadrant MCP gateway like every other tool
server (HTTPRoute + MCPServerRegistration, prefix `mlflow_`). A caller never
holds an MLflow or cluster credential: this server runs as its own
ServiceAccount, and the MLflow server authorizes each request for that
account in the workspace named in the X-MLFLOW-WORKSPACE header (a workspace
is an OpenShift project). The account holds Red Hat's
`mlflow-operator-mlflow-view` role in the listed workspaces and nothing else,
so nothing here can write.

Three fences on what leaves:
  * workspaces are an allow-list (MLFLOW_WORKSPACES); any other name is
    refused before a request is made;
  * every text value is cut to a fixed length, previews by default;
  * values that look like credentials are redacted, by pattern and by key
    name (the patterns seat-triage-mcp uses).
"""
import contextlib
import datetime as dt
import json
import math
import os
import re
import threading
import time

from mcp.server.fastmcp import FastMCP

PORT = int(os.environ.get("PORT", "8080"))
MLFLOW_URI = os.environ.get("MLFLOW_URI", "https://mlflow.redhat-ods-applications.svc.cluster.local:8443").rstrip("/")
WORKSPACES = [w.strip() for w in os.environ.get("MLFLOW_WORKSPACES", "").split(",") if w.strip()]
PREVIEW_CHARS = int(os.environ.get("PREVIEW_CHARS", "300"))
FULL_CHARS = int(os.environ.get("FULL_CHARS", "4000"))
MAX_SPANS = int(os.environ.get("MAX_SPANS", "200"))
SA_DIR = os.environ.get("SA_DIR", "/var/run/secrets/kubernetes.io/serviceaccount")

# The MLflow client's own defaults are 120 s per request and seven retries.
# A tool call must not hang for minutes on a slow or absent server.
os.environ.setdefault("MLFLOW_HTTP_REQUEST_TIMEOUT", "20")
os.environ.setdefault("MLFLOW_HTTP_REQUEST_MAX_RETRIES", "1")

mcp = FastMCP("mlflow-tools", host="0.0.0.0", port=PORT)

# --------------------------------------------------------------- redaction
REDACT = [
    (re.compile(r"(?i)(bearer\s+)[A-Za-z0-9._\-]{12,}"), r"\1***"),
    (re.compile(r"\b(sk|ghs|ghp|gho|ghu|glpat|xox[abp])[-_][A-Za-z0-9._\-]{8,}"), "***"),
    (re.compile(r"\beyJ[A-Za-z0-9._\-]{20,}"), "***"),
    (re.compile(r"(?i)(token|secret|password|api[-_]?key)([\"':=\s]+)[^\s\"',;]{8,}"), r"\1\2***"),
]
# A key that names a credential hides its value whatever the value looks
# like. "token" counts only as a whole word, so counters such as
# total_tokens and max_tokens stay readable.
SENSITIVE_KEY = re.compile(r"(?i)(?<![a-z])token(?![a-z])|secret|password|passwd|api[-_]?key|authorization|credential")


def redact(text):
    if not isinstance(text, str):
        text = json.dumps(text, default=str, ensure_ascii=False)
    for rx, rep in REDACT:
        text = rx.sub(rep, text)
    return text


def _clip(value, limit):
    """A value as response text: JSON for structures, credential-shaped
    strings redacted, cut to `limit` characters. Redaction runs before the
    cut, so a token cannot survive as a fragment at the edge."""
    if value is None:
        return None
    text = redact(value)
    if len(text) > limit:
        text = text[:limit] + f" … [{len(text) - limit} more characters]"
    return text


def _pairs(mapping, limit=40):
    """A dict for a response: MLflow's own bookkeeping keys dropped, values
    under a credential-like key hidden, numbers kept as numbers, text
    clipped, at most `limit` entries."""
    out = {}
    keys = sorted(k for k in (mapping or {}) if not str(k).startswith("mlflow."))
    for key in keys[:limit]:
        value = mapping[key]
        if SENSITIVE_KEY.search(str(key)):
            out[key] = "***"
        elif isinstance(value, bool) or (isinstance(value, int) and not isinstance(value, bool)):
            out[key] = value
        elif isinstance(value, float):
            out[key] = value if math.isfinite(value) else str(value)
        else:
            out[key] = _clip(value, 200)
    if len(keys) > limit:
        out["(not shown)"] = f"{len(keys) - limit} more"
    return out


def _iso(ms):
    """Milliseconds since the epoch as an ISO time in UTC."""
    if not ms:
        return None
    return dt.datetime.fromtimestamp(ms / 1000, dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


# ------------------------------------------------------------ MLflow access
_lock = threading.Lock()
_client = None
_workspace = ""  # the workspace of the call in progress; the header provider reads it


def _allowed(workspace):
    """The workspace a call may read, or raise. An empty name means the first
    workspace of the allow-list."""
    ws = (workspace or (WORKSPACES[0] if WORKSPACES else "")).strip()
    if ws not in WORKSPACES:
        raise ValueError(f"workspace must be one of: {', '.join(WORKSPACES) or '(none configured)'}")
    return ws


def _mlflow():
    """The MLflow client, built once. The service account token is read again
    on every call (the kubelet rotates the file) and the client picks it up
    from the environment with each request."""
    global _client
    if _client is None:
        ca = f"{SA_DIR}/service-ca.crt"
        if MLFLOW_URI.startswith("https") and os.path.exists(ca):
            os.environ.setdefault("MLFLOW_TRACKING_SERVER_CERT_PATH", ca)
        import mlflow
        from mlflow.tracking.request_header.abstract_request_header_provider import RequestHeaderProvider
        from mlflow.tracking.request_header.registry import _request_header_provider_registry

        class _WorkspaceHeader(RequestHeaderProvider):
            def in_context(self):
                return True

            def request_headers(self):
                return {"X-MLFLOW-WORKSPACE": _workspace}

        _request_header_provider_registry.register(_WorkspaceHeader)
        mlflow.set_tracking_uri(MLFLOW_URI)
        _client = mlflow.MlflowClient()
    with open(f"{SA_DIR}/token") as f:
        os.environ["MLFLOW_TRACKING_TOKEN"] = f.read().strip()
    return _client


@contextlib.contextmanager
def _session(workspace):
    """One call against one workspace. Calls run one at a time: the workspace
    header is process-wide state, and the MLflow client fetches trace data on
    its own worker threads, which only a process-wide value reaches."""
    global _workspace
    ws = _allowed(workspace)
    with _lock:
        _workspace = ws
        try:
            yield _mlflow(), ws
        except ValueError:
            raise
        except Exception as e:  # MLflow and transport errors: short, and never with a credential in it
            raise ValueError(redact(f"MLflow answered with an error ({type(e).__name__}): {str(e)[:400]}")) from None


def _experiment(client, experiment):
    """An experiment by id or by name; raises with the names that exist."""
    experiment = (experiment or "").strip()
    found = None
    if experiment.isdigit():
        try:
            found = client.get_experiment(experiment)
        except Exception:
            found = None
    if found is None and experiment:
        found = client.get_experiment_by_name(experiment)
    if found is None:
        names = [e.name for e in client.search_experiments(max_results=50)]
        raise ValueError(f"no experiment '{experiment[:80]}' in this workspace; it has: {', '.join(names) or 'none'}")
    return found


def _limit(limit, most=100):
    try:
        return max(1, min(int(limit), most))
    except (TypeError, ValueError):
        return 20


def _trace_row(info):
    row = {
        "trace_id": info.trace_id,
        "time": _iso(info.request_time),
        "duration_ms": info.execution_duration,
        "state": getattr(info.state, "value", str(info.state)),
        "tags": _pairs(info.tags),
        "request": _clip(info.request_preview, PREVIEW_CHARS),
        "response": _clip(info.response_preview, PREVIEW_CHARS),
    }
    usage = (getattr(info, "trace_metadata", None) or {}).get("mlflow.trace.tokenUsage")
    if usage:
        try:
            row["tokens"] = json.loads(usage)
        except (TypeError, ValueError):
            pass
    return row


def _span_rows(spans, started_ns, chars):
    """Spans in start order, each with its depth in the tree."""
    by_id = {s.span_id: s for s in spans}

    def depth(span):
        d, seen = 0, set()
        while span.parent_id and span.parent_id in by_id and span.span_id not in seen:
            seen.add(span.span_id)
            span = by_id[span.parent_id]
            d += 1
        return d

    rows = []
    for s in sorted(spans, key=lambda s: s.start_time_ns or 0)[:MAX_SPANS]:
        code = getattr(s.status, "status_code", None)
        row = {
            "name": _clip(s.name, 120),
            "type": s.span_type,
            "depth": depth(s),
            "start_ms": ((s.start_time_ns or started_ns) - started_ns) // 1_000_000,
            "duration_ms": (s.end_time_ns - s.start_time_ns) // 1_000_000 if s.end_time_ns and s.start_time_ns else None,
            "status": getattr(code, "value", str(code)),
        }
        problem = getattr(s.status, "description", "") or ""
        for event in s.events or []:
            if event.name == "exception" and not problem:
                a = event.attributes or {}
                problem = f"{a.get('exception.type', '')}: {a.get('exception.message', '')}".strip(": ")
        if problem:
            row["error"] = _clip(problem, 500)
        attributes = _pairs(s.attributes, limit=20)
        if attributes:
            row["attributes"] = attributes
        if chars:
            if s.inputs is not None:
                row["inputs"] = _clip(s.inputs, chars)
            if s.outputs is not None:
                row["outputs"] = _clip(s.outputs, chars)
        rows.append(row)
    return rows


def _run_row(run):
    info, data = run.info, run.data
    return {
        "run_id": info.run_id,
        "name": info.run_name,
        "status": info.status,
        "started": _iso(info.start_time),
        "ended": _iso(info.end_time),
        "duration_s": round((info.end_time - info.start_time) / 1000, 1) if info.end_time and info.start_time else None,
        "params": _pairs(data.params),
        "metrics": _pairs(data.metrics),
        "tags": _pairs(data.tags),
    }


# -------------------------------------------------------------------- tools
@mcp.tool()
def list_experiments(workspace: str = "") -> dict:
    """Experiments in an MLflow workspace (a workspace is an OpenShift
    project). Start here: the other tools take an experiment name or id from
    this list. Leave workspace empty for the default one; the answer names
    the workspaces this server may read."""
    with _session(workspace) as (client, ws):
        experiments = client.search_experiments(max_results=200)
        return {
            "workspace": ws,
            "workspaces": WORKSPACES,
            "experiments": [
                {
                    "id": e.experiment_id,
                    "name": e.name,
                    "created": _iso(e.creation_time),
                    "updated": _iso(e.last_update_time),
                    "tags": _pairs(e.tags),
                }
                for e in experiments
            ],
        }


@mcp.tool()
def search_traces(experiment: str, workspace: str = "", hours: int = 24, status: str = "", tag: str = "", limit: int = 20) -> dict:
    """Traces in an experiment, newest first: when, how long, OK or ERROR,
    tags, and a short preview of the request and the response. One trace is
    one recorded run of an agent or application (in the experiment
    agent-turns: one agent turn). hours: how far back to look, 0 for no
    limit. status: OK or ERROR. tag: key=value, for example agent=<name>.
    Follow with get_trace for the steps inside one trace."""
    parts = []
    try:
        hours = float(hours)
    except (TypeError, ValueError):
        raise ValueError("hours must be a number") from None
    if hours > 0:
        parts.append(f"timestamp_ms > {int((time.time() - hours * 3600) * 1000)}")
    status = (status or "").strip().upper()
    if status:
        if status not in ("OK", "ERROR", "IN_PROGRESS"):
            raise ValueError("status must be OK, ERROR or IN_PROGRESS")
        parts.append(f"status = '{status}'")
    tag = (tag or "").strip()
    if tag:
        m = re.fullmatch(r"([A-Za-z0-9_]{1,60})=([^'\\\n]{1,120})", tag)
        if not m:
            raise ValueError("tag must look like key=value (letters, digits and _ in the key, no quote in the value)")
        parts.append(f"tags.{m.group(1)} = '{m.group(2)}'")
    limit = _limit(limit)
    with _session(workspace) as (client, ws):
        exp = _experiment(client, experiment)
        found = client.search_traces(
            locations=[exp.experiment_id],
            filter_string=" AND ".join(parts) or None,
            max_results=limit,
            order_by=["timestamp_ms DESC"],
            include_spans=False,
        )
        return {
            "workspace": ws,
            "experiment": {"id": exp.experiment_id, "name": exp.name},
            "hours": hours,
            "count": len(found),
            "more": bool(getattr(found, "token", None)),
            "traces": [_trace_row(t.info) for t in found],
        }


@mcp.tool()
def get_trace(trace_id: str, workspace: str = "", detail: str = "preview") -> dict:
    """One trace step by step: every span in start order with its depth in
    the tree, type (AGENT, LLM, TOOL, CHAIN ...), start offset, duration,
    status and error text, plus what went in and what came out. detail: none
    (structure and timings only), preview (the first 300 characters of each
    input and output, the default) or full (up to 4000 characters each)."""
    if not re.fullmatch(r"[A-Za-z0-9_\-]{8,80}", trace_id or ""):
        raise ValueError("trace_id must be an id from search_traces")
    detail = (detail or "preview").strip().lower()
    if detail not in ("none", "preview", "full"):
        raise ValueError("detail must be none, preview or full")
    chars = {"none": 0, "preview": PREVIEW_CHARS, "full": FULL_CHARS}[detail]
    with _session(workspace) as (client, ws):
        trace = client.get_trace(trace_id)
        spans = list(trace.data.spans) if trace.data else []
        started_ns = min((s.start_time_ns for s in spans if s.start_time_ns), default=0)
        out = {"workspace": ws}
        out.update(_trace_row(trace.info))
        out["span_count"] = len(spans)
        if len(spans) > MAX_SPANS:
            out["spans_not_shown"] = len(spans) - MAX_SPANS
        out["spans"] = _span_rows(spans, started_ns, chars)
        return out


@mcp.tool()
def search_runs(experiment: str, workspace: str = "", filter: str = "", limit: int = 20) -> dict:
    """Runs in an experiment, newest first, each with its status, times,
    parameters and latest metric values. filter is MLflow's own search
    syntax, for example: metrics.accuracy > 0.9, params.model = 'x',
    attributes.status = 'FAILED'."""
    filter = (filter or "").strip()
    if len(filter) > 500:
        raise ValueError("filter is longer than 500 characters")
    limit = _limit(limit)
    with _session(workspace) as (client, ws):
        exp = _experiment(client, experiment)
        found = client.search_runs(
            [exp.experiment_id],
            filter_string=filter,
            max_results=limit,
            order_by=["attributes.start_time DESC"],
        )
        return {
            "workspace": ws,
            "experiment": {"id": exp.experiment_id, "name": exp.name},
            "count": len(found),
            "more": bool(getattr(found, "token", None)),
            "runs": [_run_row(r) for r in found],
        }


if __name__ == "__main__":
    if not WORKSPACES:
        raise SystemExit("MLFLOW_WORKSPACES is empty: name at least one workspace this server may read")
    mcp.run(transport="streamable-http")
