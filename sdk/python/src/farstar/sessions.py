"""Sessions and environments (see docs/sessions.md and docs/environments.md).

A session is a named, long-lived unit of work in a sandbox: the sandbox, the
checkout in it, the tool that runs there and where the work came from. It
keeps running when its client goes away, its sandbox is stopped when idle,
and any client can list, resume and end it.

An environment is a snapshot with a repository's dependencies and tools
installed, plus the recipe that produced it. It can only be restored on the
connection it was built on.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime, timedelta
from enum import Enum
from typing import Dict, List, Mapping, Optional, Sequence

from ._transport import AsyncControlPlane, ControlPlane
from ._wire import (
    Duration,
    JSONObject,
    JSONValue,
    get_bool,
    get_duration,
    get_object,
    get_objects,
    get_str,
    get_str_map,
    get_strs,
    get_timestamp,
    optional_duration_to_proto,
)
from .types import (
    Resources,
    SandboxState,
    SandboxToken,
    resources_to_json,
    sandbox_state_from_json,
)

__all__ = [
    "AsyncEnvironments",
    "AsyncSessions",
    "CreatedSession",
    "Environment",
    "Environments",
    "ResumedSession",
    "Session",
    "SessionActivity",
    "SessionSandbox",
    "SessionSource",
    "SessionState",
    "Sessions",
]

SESSION_SERVICE = "farstar.v1.SessionService"
ENVIRONMENT_SERVICE = "farstar.v1.EnvironmentService"


class SessionState(str, Enum):
    UNSPECIFIED = "unspecified"
    #: The sandbox is being created or started.
    STARTING = "starting"
    RUNNING = "running"
    #: Stopped by its owner or for being idle; ``resume`` starts it.
    STOPPED = "stopped"
    #: The sandbox failed or was deleted without ending the session.
    LOST = "lost"
    ENDED = "ended"


def _session_state(value: JSONValue) -> SessionState:
    if isinstance(value, str):
        prefix = "SESSION_STATE_"
        name = value[len(prefix) :] if value.startswith(prefix) else value
        try:
            return SessionState[name]
        except KeyError:
            pass
    return SessionState.UNSPECIFIED


@dataclass(frozen=True)
class SessionSource:
    """Where a session's work came from."""

    #: Identity of the repository on every clone: "github.com/acme/app", or
    #: "root:<sha>" of its first commit when it has no remote.
    repo: str = ""
    #: Absolute path of the local checkout, on ``host``.
    repo_path: str = ""
    host: str = ""
    base_branch: str = ""
    base_commit: str = ""

    def to_json(self) -> Dict[str, JSONValue]:
        return _compact(
            {
                "repo": self.repo,
                "repoPath": self.repo_path,
                "host": self.host,
                "baseBranch": self.base_branch,
                "baseCommit": self.base_commit,
            }
        )


@dataclass(frozen=True)
class SessionActivity:
    """What the sandbox's agent last reported about activity."""

    busy: bool = False
    #: Such as "exec", "terminal", "port-forward", "hold:NAME", "process:NAME".
    reasons: List[str] = field(default_factory=list)
    last_active_at: Optional[datetime] = None
    checked_at: Optional[datetime] = None


@dataclass(frozen=True)
class Session:
    id: str
    name: str = ""
    state: SessionState = SessionState.UNSPECIFIED
    sandbox_id: str = ""
    sandbox_state: SandboxState = SandboxState.UNSPECIFIED
    #: The tool running in the session, such as "opencode" or "t3code".
    tool: str = ""
    tool_config: Dict[str, str] = field(default_factory=dict)
    source: SessionSource = field(default_factory=SessionSource)
    directory: str = ""
    branch: str = ""
    #: The environment the session started from, if any.
    environment: str = ""
    #: Idle time after which the sandbox is stopped; zero means never.
    auto_stop_after: timedelta = timedelta(0)
    activity: Optional[SessionActivity] = None
    #: "idle" or "user" while the sandbox is stopped.
    stop_reason: str = ""
    #: False when the provider cannot stop sandboxes: an idle session keeps
    #: costing money.
    can_stop: bool = False
    connection_id: str = ""
    provider: str = ""
    created_at: Optional[datetime] = None
    updated_at: Optional[datetime] = None
    ended_at: Optional[datetime] = None


def session_from_json(obj: JSONObject) -> Session:
    src = get_object(obj, "source") or {}
    act = get_object(obj, "activity")
    return Session(
        id=get_str(obj, "id"),
        name=get_str(obj, "name"),
        state=_session_state(obj.get("state")),
        sandbox_id=get_str(obj, "sandboxId"),
        sandbox_state=sandbox_state_from_json(obj.get("sandboxState")),
        tool=get_str(obj, "tool"),
        tool_config=get_str_map(obj, "toolConfig"),
        source=SessionSource(
            repo=get_str(src, "repo"),
            repo_path=get_str(src, "repoPath"),
            host=get_str(src, "host"),
            base_branch=get_str(src, "baseBranch"),
            base_commit=get_str(src, "baseCommit"),
        ),
        directory=get_str(obj, "directory"),
        branch=get_str(obj, "branch"),
        environment=get_str(obj, "environment"),
        auto_stop_after=get_duration(obj, "autoStopAfter") or timedelta(0),
        activity=None
        if act is None
        else SessionActivity(
            busy=get_bool(act, "busy"),
            reasons=get_strs(act, "reasons"),
            last_active_at=get_timestamp(act, "lastActiveAt"),
            checked_at=get_timestamp(act, "checkedAt"),
        ),
        stop_reason=get_str(obj, "stopReason"),
        can_stop=get_bool(obj, "canStop"),
        connection_id=get_str(obj, "connectionId"),
        provider=get_str(obj, "provider"),
        created_at=get_timestamp(obj, "createdAt"),
        updated_at=get_timestamp(obj, "updatedAt"),
        ended_at=get_timestamp(obj, "endedAt"),
    )


@dataclass(frozen=True)
class SessionSandbox:
    """The sandbox a new session creates."""

    image: str = ""
    #: Restore from this snapshot ID.
    snapshot: str = ""
    resources: Optional[Resources] = None
    env: Mapping[str, str] = field(default_factory=dict)
    labels: Mapping[str, str] = field(default_factory=dict)
    connections: Sequence[str] = ()
    region: str = ""
    lifetime: Optional[Duration] = None
    secrets: Sequence[str] = ()
    allowed_hosts: Sequence[str] = ()

    def to_json(self) -> Dict[str, JSONValue]:
        return _compact(
            {
                "image": self.image,
                "snapshotId": self.snapshot,
                "resources": None if self.resources is None else resources_to_json(self.resources),
                "env": dict(self.env),
                "labels": dict(self.labels),
                "connections": list(self.connections),
                "region": self.region,
                "lifetime": optional_duration_to_proto(self.lifetime),
                "secrets": list(self.secrets),
                "allowedHosts": list(self.allowed_hosts),
            }
        )


@dataclass(frozen=True)
class CreatedSession:
    session: Session
    #: Set when the call created the sandbox.
    created_sandbox_id: Optional[str]
    #: A sandbox token with the exec, files and ports scopes.
    token: SandboxToken


@dataclass(frozen=True)
class ResumedSession:
    session: Session
    #: True when the call started a stopped sandbox.
    started: bool
    token: SandboxToken


@dataclass(frozen=True)
class Environment:
    id: str
    name: str = ""
    repo: str = ""
    snapshot_id: str = ""
    #: The snapshot can only be restored on this connection.
    connection_id: str = ""
    provider: str = ""
    recipe: str = ""
    recipe_path: str = ""
    #: SHA-256 of the recipe file; a different local hash means it is stale.
    recipe_hash: str = ""
    image: str = ""
    base_commit: str = ""
    tools: Dict[str, str] = field(default_factory=dict)
    ports: List[int] = field(default_factory=list)
    #: The recipe's default for sessions; zero means unset.
    auto_stop_after: timedelta = timedelta(0)
    directory: str = ""
    built_at: Optional[datetime] = None
    build_duration: timedelta = timedelta(0)


def environment_from_json(obj: JSONObject) -> Environment:
    raw_ports = obj.get("ports")
    ports = [p for p in raw_ports if isinstance(p, int)] if isinstance(raw_ports, list) else []
    return Environment(
        id=get_str(obj, "id"),
        name=get_str(obj, "name"),
        repo=get_str(obj, "repo"),
        snapshot_id=get_str(obj, "snapshotId"),
        connection_id=get_str(obj, "connectionId"),
        provider=get_str(obj, "provider"),
        recipe=get_str(obj, "recipe"),
        recipe_path=get_str(obj, "recipePath"),
        recipe_hash=get_str(obj, "recipeHash"),
        image=get_str(obj, "image"),
        base_commit=get_str(obj, "baseCommit"),
        tools=get_str_map(obj, "tools"),
        ports=ports,
        auto_stop_after=get_duration(obj, "autoStopAfter") or timedelta(0),
        directory=get_str(obj, "directory"),
        built_at=get_timestamp(obj, "builtAt"),
        build_duration=get_duration(obj, "buildDuration") or timedelta(0),
    )


# -- requests ----------------------------------------------------------------


def _compact(fields: Mapping[str, JSONValue]) -> Dict[str, JSONValue]:
    out: Dict[str, JSONValue] = {}
    for k, v in fields.items():
        if v is None or v is False or v == "" or (isinstance(v, (list, dict)) and len(v) == 0):
            continue
        out[k] = v
    return out


def _create_session_request(
    *,
    name: str,
    sandbox_id: str,
    sandbox: Optional[SessionSandbox],
    tool: str,
    tool_config: Optional[Mapping[str, str]],
    source: Optional[SessionSource],
    directory: str,
    branch: str,
    environment: str,
    auto_stop_after: Optional[Duration],
) -> Dict[str, JSONValue]:
    req = _compact(
        {
            "name": name,
            "sandboxId": sandbox_id,
            "sandbox": None if sandbox is None else sandbox.to_json(),
            "tool": tool,
            "toolConfig": dict(tool_config or {}),
            "source": None if source is None else source.to_json(),
            "directory": directory,
            "branch": branch,
            "environment": environment,
        }
    )
    # Zero is meaningful here ("never"), so it is sent explicitly.
    stop = optional_duration_to_proto(auto_stop_after)
    if stop is not None:
        req["autoStopAfter"] = stop
    if sandbox is not None and "sandbox" not in req:
        req["sandbox"] = {}
    return req


def _update_session_request(
    id: str,
    *,
    tool_config: Optional[Mapping[str, str]],
    branch: Optional[str],
    directory: Optional[str],
    auto_stop_after: Optional[Duration],
    base_commit: Optional[str],
) -> Dict[str, JSONValue]:
    req: Dict[str, JSONValue] = {"id": id}
    if tool_config:
        # An empty value removes a key, so empty values are kept.
        req["toolConfig"] = dict(tool_config)
    for key, value in (("branch", branch), ("directory", directory), ("baseCommit", base_commit)):
        if value is not None:
            req[key] = value
    stop = optional_duration_to_proto(auto_stop_after)
    if stop is not None:
        req["autoStopAfter"] = stop
    return req


def _token(obj: JSONObject) -> SandboxToken:
    return SandboxToken(
        token=get_str(obj, "token"), expires_at=get_timestamp(obj, "tokenExpiresAt")
    )


def _created(obj: JSONObject) -> CreatedSession:
    created = get_object(obj, "createdSandbox")
    return CreatedSession(
        session=session_from_json(get_object(obj, "session") or {}),
        created_sandbox_id=None if created is None else get_str(created, "id"),
        token=_token(obj),
    )


def _resumed(obj: JSONObject) -> ResumedSession:
    return ResumedSession(
        session=session_from_json(get_object(obj, "session") or {}),
        started=get_bool(obj, "started"),
        token=_token(obj),
    )


def _put_environment_request(
    name: str,
    *,
    snapshot_id: str,
    repo: str,
    recipe: str,
    recipe_path: str,
    recipe_hash: str,
    image: str,
    base_commit: str,
    tools: Optional[Mapping[str, str]],
    ports: Optional[Sequence[int]],
    auto_stop_after: Optional[Duration],
    directory: str,
    build_duration: Optional[Duration],
) -> Dict[str, JSONValue]:
    return _compact(
        {
            "name": name,
            "repo": repo,
            "snapshotId": snapshot_id,
            "recipe": recipe,
            "recipePath": recipe_path,
            "recipeHash": recipe_hash,
            "image": image,
            "baseCommit": base_commit,
            "tools": dict(tools or {}),
            "ports": list(ports or ()),
            "autoStopAfter": optional_duration_to_proto(auto_stop_after),
            "directory": directory,
            "buildDuration": optional_duration_to_proto(build_duration),
        }
    )


def _list_sessions_request(include_ended: bool, repo: str, tool: str) -> Dict[str, JSONValue]:
    return _compact({"includeEnded": include_ended, "repo": repo, "tool": tool})


# -- sync --------------------------------------------------------------------


class Sessions:
    """Named, long-lived units of work in sandboxes."""

    def __init__(self, control: ControlPlane) -> None:
        self._control = control

    def create(
        self,
        *,
        name: str = "",
        sandbox_id: str = "",
        sandbox: Optional[SessionSandbox] = None,
        tool: str = "",
        tool_config: Optional[Mapping[str, str]] = None,
        source: Optional[SessionSource] = None,
        directory: str = "",
        branch: str = "",
        environment: str = "",
        auto_stop_after: Optional[Duration] = None,
    ) -> CreatedSession:
        """Creates a session on ``sandbox_id``, or creates its ``sandbox`` too.

        ``auto_stop_after`` defaults to 30 minutes on the server; 0 means never.
        """
        request = _create_session_request(
            name=name,
            sandbox_id=sandbox_id,
            sandbox=sandbox,
            tool=tool,
            tool_config=tool_config,
            source=source,
            directory=directory,
            branch=branch,
            environment=environment,
            auto_stop_after=auto_stop_after,
        )
        return _created(self._control.call(SESSION_SERVICE, "CreateSession", request))

    def get(self, id_or_name: str) -> Session:
        """By ID, or by the name of a session that has not ended."""
        reply = self._control.call(SESSION_SERVICE, "GetSession", {"id": id_or_name})
        return session_from_json(get_object(reply, "session") or {})

    def list(self, *, include_ended: bool = False, repo: str = "", tool: str = "") -> List[Session]:
        reply = self._control.call(
            SESSION_SERVICE, "ListSessions", _list_sessions_request(include_ended, repo, tool)
        )
        return [session_from_json(s) for s in get_objects(reply, "sessions")]

    def update(
        self,
        id_or_name: str,
        *,
        tool_config: Optional[Mapping[str, str]] = None,
        branch: Optional[str] = None,
        directory: Optional[str] = None,
        auto_stop_after: Optional[Duration] = None,
        base_commit: Optional[str] = None,
    ) -> Session:
        """``tool_config`` is merged into the stored one; an empty value removes a key."""
        request = _update_session_request(
            id_or_name,
            tool_config=tool_config,
            branch=branch,
            directory=directory,
            auto_stop_after=auto_stop_after,
            base_commit=base_commit,
        )
        reply = self._control.call(SESSION_SERVICE, "UpdateSession", request)
        return session_from_json(get_object(reply, "session") or {})

    def resume(self, id_or_name: str) -> ResumedSession:
        """Starts the session's sandbox when it is stopped; returns a token for it."""
        return _resumed(self._control.call(SESSION_SERVICE, "ResumeSession", {"id": id_or_name}))

    def end(self, id_or_name: str, *, keep_sandbox: bool = False) -> Session:
        """Ends the session and deletes its sandbox unless ``keep_sandbox``."""
        request = _compact({"id": id_or_name, "keepSandbox": keep_sandbox})
        reply = self._control.call(SESSION_SERVICE, "EndSession", request)
        return session_from_json(get_object(reply, "session") or {})


class Environments:
    """Snapshots with a repository's dependencies and tools installed."""

    def __init__(self, control: ControlPlane) -> None:
        self._control = control

    def put(
        self,
        name: str,
        *,
        snapshot_id: str,
        repo: str = "",
        recipe: str = "",
        recipe_path: str = "",
        recipe_hash: str = "",
        image: str = "",
        base_commit: str = "",
        tools: Optional[Mapping[str, str]] = None,
        ports: Optional[Sequence[int]] = None,
        auto_stop_after: Optional[Duration] = None,
        directory: str = "",
        build_duration: Optional[Duration] = None,
    ) -> Environment:
        """Records an environment, replacing one of the same name and deleting its old snapshot."""
        request = _put_environment_request(
            name,
            snapshot_id=snapshot_id,
            repo=repo,
            recipe=recipe,
            recipe_path=recipe_path,
            recipe_hash=recipe_hash,
            image=image,
            base_commit=base_commit,
            tools=tools,
            ports=ports,
            auto_stop_after=auto_stop_after,
            directory=directory,
            build_duration=build_duration,
        )
        reply = self._control.call(ENVIRONMENT_SERVICE, "PutEnvironment", request)
        return environment_from_json(get_object(reply, "environment") or {})

    def get(self, name: str) -> Environment:
        reply = self._control.call(ENVIRONMENT_SERVICE, "GetEnvironment", {"name": name})
        return environment_from_json(get_object(reply, "environment") or {})

    def list(self, *, repo: str = "") -> List[Environment]:
        reply = self._control.call(
            ENVIRONMENT_SERVICE, "ListEnvironments", _compact({"repo": repo})
        )
        return [environment_from_json(e) for e in get_objects(reply, "environments")]

    def delete(self, name: str) -> None:
        """Deletes the environment and its snapshot."""
        self._control.call(ENVIRONMENT_SERVICE, "DeleteEnvironment", {"name": name})


# -- async -------------------------------------------------------------------


class AsyncSessions:
    """Async twin of Sessions."""

    def __init__(self, control: AsyncControlPlane) -> None:
        self._control = control

    async def create(
        self,
        *,
        name: str = "",
        sandbox_id: str = "",
        sandbox: Optional[SessionSandbox] = None,
        tool: str = "",
        tool_config: Optional[Mapping[str, str]] = None,
        source: Optional[SessionSource] = None,
        directory: str = "",
        branch: str = "",
        environment: str = "",
        auto_stop_after: Optional[Duration] = None,
    ) -> CreatedSession:
        request = _create_session_request(
            name=name,
            sandbox_id=sandbox_id,
            sandbox=sandbox,
            tool=tool,
            tool_config=tool_config,
            source=source,
            directory=directory,
            branch=branch,
            environment=environment,
            auto_stop_after=auto_stop_after,
        )
        return _created(await self._control.call(SESSION_SERVICE, "CreateSession", request))

    async def get(self, id_or_name: str) -> Session:
        reply = await self._control.call(SESSION_SERVICE, "GetSession", {"id": id_or_name})
        return session_from_json(get_object(reply, "session") or {})

    async def list(
        self, *, include_ended: bool = False, repo: str = "", tool: str = ""
    ) -> List[Session]:
        reply = await self._control.call(
            SESSION_SERVICE, "ListSessions", _list_sessions_request(include_ended, repo, tool)
        )
        return [session_from_json(s) for s in get_objects(reply, "sessions")]

    async def update(
        self,
        id_or_name: str,
        *,
        tool_config: Optional[Mapping[str, str]] = None,
        branch: Optional[str] = None,
        directory: Optional[str] = None,
        auto_stop_after: Optional[Duration] = None,
        base_commit: Optional[str] = None,
    ) -> Session:
        request = _update_session_request(
            id_or_name,
            tool_config=tool_config,
            branch=branch,
            directory=directory,
            auto_stop_after=auto_stop_after,
            base_commit=base_commit,
        )
        reply = await self._control.call(SESSION_SERVICE, "UpdateSession", request)
        return session_from_json(get_object(reply, "session") or {})

    async def resume(self, id_or_name: str) -> ResumedSession:
        return _resumed(
            await self._control.call(SESSION_SERVICE, "ResumeSession", {"id": id_or_name})
        )

    async def end(self, id_or_name: str, *, keep_sandbox: bool = False) -> Session:
        request = _compact({"id": id_or_name, "keepSandbox": keep_sandbox})
        reply = await self._control.call(SESSION_SERVICE, "EndSession", request)
        return session_from_json(get_object(reply, "session") or {})


class AsyncEnvironments:
    """Async twin of Environments."""

    def __init__(self, control: AsyncControlPlane) -> None:
        self._control = control

    async def put(
        self,
        name: str,
        *,
        snapshot_id: str,
        repo: str = "",
        recipe: str = "",
        recipe_path: str = "",
        recipe_hash: str = "",
        image: str = "",
        base_commit: str = "",
        tools: Optional[Mapping[str, str]] = None,
        ports: Optional[Sequence[int]] = None,
        auto_stop_after: Optional[Duration] = None,
        directory: str = "",
        build_duration: Optional[Duration] = None,
    ) -> Environment:
        request = _put_environment_request(
            name,
            snapshot_id=snapshot_id,
            repo=repo,
            recipe=recipe,
            recipe_path=recipe_path,
            recipe_hash=recipe_hash,
            image=image,
            base_commit=base_commit,
            tools=tools,
            ports=ports,
            auto_stop_after=auto_stop_after,
            directory=directory,
            build_duration=build_duration,
        )
        reply = await self._control.call(ENVIRONMENT_SERVICE, "PutEnvironment", request)
        return environment_from_json(get_object(reply, "environment") or {})

    async def get(self, name: str) -> Environment:
        reply = await self._control.call(ENVIRONMENT_SERVICE, "GetEnvironment", {"name": name})
        return environment_from_json(get_object(reply, "environment") or {})

    async def list(self, *, repo: str = "") -> List[Environment]:
        reply = await self._control.call(
            ENVIRONMENT_SERVICE, "ListEnvironments", _compact({"repo": repo})
        )
        return [environment_from_json(e) for e in get_objects(reply, "environments")]

    async def delete(self, name: str) -> None:
        await self._control.call(ENVIRONMENT_SERVICE, "DeleteEnvironment", {"name": name})
