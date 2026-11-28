"""Sessions and environments: requests and decoding (sync and async)."""

import json
from datetime import timedelta

import pytest

from farstar import (
    NotFoundError,
    SandboxState,
    SessionSandbox,
    SessionSource,
    SessionState,
)

SESSION = {
    "id": "ses_1",
    "name": "fix-login",
    "state": "SESSION_STATE_STOPPED",
    "sandboxId": "sbx1",
    "sandboxState": "SANDBOX_STATE_STOPPED",
    "tool": "opencode",
    "toolConfig": {"port": "4096", "process": "opencode"},
    "source": {"repo": "github.com/acme/app", "repoPath": "/home/me/app", "baseCommit": "abc"},
    "directory": "/home/me/app",
    "environment": "app",
    "autoStopAfter": "1800s",
    "activity": {
        "busy": True,
        "reasons": ["hold:agent"],
        "lastActiveAt": "2026-11-27T10:00:00Z",
        "checkedAt": "2026-11-27T10:00:30Z",
    },
    "stopReason": "idle",
    "canStop": True,
    "provider": "docker",
}

ENVIRONMENT = {
    "id": "env_1",
    "name": "app",
    "repo": "github.com/acme/app",
    "snapshotId": "snp_1",
    "connectionId": "con_1",
    "provider": "docker",
    "recipeHash": "h1",
    "tools": {"opencode": "2.4.1"},
    "ports": [4096, 5173],
    "autoStopAfter": "600s",
    "buildDuration": "42.500s",
}


def test_create_session_with_its_sandbox(h):
    h.fake.rpc(
        "SessionService",
        "CreateSession",
        {
            "session": dict(SESSION, state="SESSION_STATE_RUNNING"),
            "createdSandbox": {"id": "sbx1"},
            "token": "tok-s",
            "tokenExpiresAt": "2026-11-27T11:00:00Z",
        },
    )
    created = h.run(
        h.farstar().sessions.create(
            name="fix-login",
            sandbox=SessionSandbox(image="node:22", secrets=["anthropic"], lifetime="4h"),
            tool="opencode",
            tool_config={"port": "4096"},
            source=SessionSource(repo="github.com/acme/app", repo_path="/home/me/app"),
            auto_stop_after=0,
        )
    )
    assert created.session.state is SessionState.RUNNING
    assert created.created_sandbox_id == "sbx1"
    assert created.token.token == "tok-s"
    assert h.fake.bodies(".SessionService/CreateSession") == [
        {
            "name": "fix-login",
            "sandbox": {"image": "node:22", "lifetime": "14400s", "secrets": ["anthropic"]},
            "tool": "opencode",
            "toolConfig": {"port": "4096"},
            "source": {"repo": "github.com/acme/app", "repoPath": "/home/me/app"},
            "autoStopAfter": "0s",
        }
    ]


def test_get_decodes_a_session(h):
    h.fake.rpc("SessionService", "GetSession", {"session": SESSION})
    s = h.run(h.farstar().sessions.get("fix-login"))
    assert s.name == "fix-login"
    assert s.state is SessionState.STOPPED
    assert s.sandbox_state is SandboxState.STOPPED
    assert s.stop_reason == "idle" and s.can_stop
    assert s.auto_stop_after == timedelta(minutes=30)
    assert s.source.repo == "github.com/acme/app" and s.source.base_commit == "abc"
    assert s.activity is not None and s.activity.busy and s.activity.reasons == ["hold:agent"]
    assert s.tool_config == {"port": "4096", "process": "opencode"}
    assert h.fake.bodies(".SessionService/GetSession") == [{"id": "fix-login"}]


def test_list_update_resume_end(h):
    h.fake.rpc("SessionService", "ListSessions", {"sessions": [SESSION]})
    h.fake.rpc("SessionService", "UpdateSession", {"session": SESSION})
    h.fake.rpc(
        "SessionService",
        "ResumeSession",
        {
            "session": dict(SESSION, state="SESSION_STATE_RUNNING"),
            "token": "tok-r",
            "started": True,
        },
    )
    h.fake.rpc(
        "SessionService",
        "EndSession",
        {"session": dict(SESSION, state="SESSION_STATE_ENDED", endedAt="2026-11-27T12:00:00Z")},
    )
    f = h.farstar()
    assert [s.name for s in h.run(f.sessions.list(repo="github.com/acme/app"))] == ["fix-login"]
    h.run(
        f.sessions.update(
            "fix-login",
            tool_config={"process": "", "version": "2.4.1"},
            branch="x",
            auto_stop_after="15m",
        )
    )
    resumed = h.run(f.sessions.resume("fix-login"))
    assert (
        resumed.started
        and resumed.token.token == "tok-r"
        and resumed.session.state is SessionState.RUNNING
    )
    ended = h.run(f.sessions.end("fix-login", keep_sandbox=True))
    assert ended.state is SessionState.ENDED and ended.ended_at is not None
    assert h.fake.bodies(".SessionService/ListSessions") == [{"repo": "github.com/acme/app"}]
    assert h.fake.bodies(".SessionService/UpdateSession") == [
        {
            "id": "fix-login",
            "toolConfig": {"process": "", "version": "2.4.1"},
            "branch": "x",
            "autoStopAfter": "900s",
        }
    ]
    assert h.fake.bodies(".SessionService/EndSession") == [{"id": "fix-login", "keepSandbox": True}]


def test_not_found(h):
    h.fake.rpc(
        "SessionService",
        "GetSession",
        lambda request: __import__("httpx").Response(
            404, json={"code": "not_found", "message": "session missing"}
        ),
    )
    with pytest.raises(NotFoundError):
        h.run(h.farstar().sessions.get("missing"))


def test_environments(h):
    h.fake.rpc("EnvironmentService", "PutEnvironment", {"environment": ENVIRONMENT})
    h.fake.rpc("EnvironmentService", "GetEnvironment", {"environment": ENVIRONMENT})
    h.fake.rpc("EnvironmentService", "ListEnvironments", {"environments": [ENVIRONMENT]})
    h.fake.rpc("EnvironmentService", "DeleteEnvironment", {})
    f = h.farstar()
    env = h.run(
        f.environments.put(
            "app",
            snapshot_id="snp_1",
            repo="github.com/acme/app",
            tools={"opencode": "2.4.1"},
            ports=[4096],
            build_duration=42.5,
        )
    )
    assert env.ports == [4096, 5173] and env.auto_stop_after == timedelta(minutes=10)
    assert env.build_duration == timedelta(seconds=42.5)
    assert h.fake.bodies(".EnvironmentService/PutEnvironment") == [
        {
            "name": "app",
            "repo": "github.com/acme/app",
            "snapshotId": "snp_1",
            "tools": {"opencode": "2.4.1"},
            "ports": [4096],
            "buildDuration": "42.5s",
        }
    ]
    assert [e.name for e in h.run(f.environments.list(repo="github.com/acme/app"))] == ["app"]
    assert h.run(f.environments.get("app")).tools == {"opencode": "2.4.1"}
    h.run(f.environments.delete("app"))
    assert h.fake.bodies(".EnvironmentService/DeleteEnvironment") == [{"name": "app"}]
    assert json.loads(h.fake.calls(".EnvironmentService/GetEnvironment")[0].content) == {
        "name": "app"
    }
