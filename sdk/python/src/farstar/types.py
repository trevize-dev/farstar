"""Data types returned by the Farstar SDK, with their JSON decoders."""

from __future__ import annotations

import base64
import binascii
from dataclasses import dataclass, field
from datetime import datetime, timedelta
from enum import Enum
from typing import Dict, List, Mapping, Optional

from ._wire import (
    JSONObject,
    JSONValue,
    get_bool,
    get_duration,
    get_float,
    get_int,
    get_object,
    get_objects,
    get_str,
    get_str_map,
    get_strs,
    get_timestamp,
    objects,
)

__all__ = [
    "AgentInfo",
    "Capabilities",
    "Connection",
    "ConnectionHealth",
    "ConnectionTestResult",
    "ConnectionUsage",
    "ExecEvent",
    "ExecResult",
    "FileEntry",
    "PlacementAttempt",
    "Pool",
    "ProbeStep",
    "Provider",
    "Resources",
    "SandboxInfo",
    "SandboxState",
    "SandboxStatus",
    "SandboxToken",
    "Secret",
    "SecretReference",
    "SecretStore",
    "SecretVersion",
    "Snapshot",
    "Usage",
    "VaultStoreConfig",
]


# -- control plane -----------------------------------------------------------


class SandboxState(str, Enum):
    UNSPECIFIED = "unspecified"
    #: Accepted; no provider sandbox exists yet.
    PENDING = "pending"
    #: The provider sandbox exists and the agent is being installed.
    PROVISIONING = "provisioning"
    #: The agent is connected to the relay.
    RUNNING = "running"
    STOPPED = "stopped"
    #: Creation failed on every placement candidate, or the sandbox was lost.
    FAILED = "failed"
    DELETED = "deleted"


class ConnectionHealth(str, Enum):
    UNSPECIFIED = "unspecified"
    HEALTHY = "healthy"
    #: Recent creates failed; skipped during placement until a trial succeeds.
    UNHEALTHY = "unhealthy"
    #: An OAuth-backed connection lost its grant; the account must sign in again.
    NEEDS_SIGN_IN = "needs_sign_in"


def sandbox_state_from_json(value: JSONValue) -> SandboxState:
    if isinstance(value, str):
        name = value[len("SANDBOX_STATE_") :] if value.startswith("SANDBOX_STATE_") else value
        try:
            return SandboxState[name]
        except KeyError:
            pass
    return SandboxState.UNSPECIFIED


def connection_health_from_json(value: JSONValue) -> ConnectionHealth:
    if isinstance(value, str):
        prefix = "CONNECTION_HEALTH_"
        name = value[len(prefix) :] if value.startswith(prefix) else value
        try:
            return ConnectionHealth[name]
        except KeyError:
            pass
    return ConnectionHealth.UNSPECIFIED


@dataclass(frozen=True)
class Resources:
    """Sandbox size. Zero or empty means the provider's default."""

    #: CPU cores; fractional values are allowed where the provider supports it.
    cpu: float = 0.0
    memory_mb: int = 0
    disk_gb: int = 0
    #: GPU type; only honoured on connections with the gpu capability.
    gpu: str = ""


def resources_to_json(value: Resources) -> Dict[str, JSONValue]:
    out: Dict[str, JSONValue] = {}
    if value.cpu:
        out["cpu"] = value.cpu
    if value.memory_mb:
        out["memoryMb"] = value.memory_mb
    if value.disk_gb:
        out["diskGb"] = value.disk_gb
    if value.gpu:
        out["gpu"] = value.gpu
    return out


def resources_from_json(obj: Optional[JSONObject]) -> Resources:
    if obj is None:
        return Resources()
    return Resources(
        cpu=get_float(obj, "cpu"),
        memory_mb=get_int(obj, "memoryMb"),
        disk_gb=get_int(obj, "diskGb"),
        gpu=get_str(obj, "gpu"),
    )


@dataclass(frozen=True)
class PlacementAttempt:
    """One attempt to place a sandbox on a connection while creating it."""

    connection_id: str = ""
    provider: str = ""
    #: Empty when the attempt succeeded.
    error: str = ""
    #: The provider error kind, such as "capacity" or "rate_limited".
    error_kind: str = ""
    duration: Optional[timedelta] = None


def placement_attempt_from_json(obj: JSONObject) -> PlacementAttempt:
    return PlacementAttempt(
        connection_id=get_str(obj, "connectionId"),
        provider=get_str(obj, "provider"),
        error=get_str(obj, "error"),
        error_kind=get_str(obj, "errorKind"),
        duration=get_duration(obj, "duration"),
    )


@dataclass(frozen=True)
class SandboxInfo:
    """The control plane's record of a sandbox."""

    id: str
    state: SandboxState = SandboxState.UNSPECIFIED
    #: The connection the sandbox was placed on. A sandbox never moves.
    connection_id: str = ""
    provider: str = ""
    provider_sandbox_id: str = ""
    image: str = ""
    region: str = ""
    resources: Resources = field(default_factory=Resources)
    labels: Mapping[str, str] = field(default_factory=dict)
    created_at: Optional[datetime] = None
    #: When the sandbox is deleted automatically; None means never.
    expires_at: Optional[datetime] = None
    #: Base URL of the relay serving this sandbox.
    relay_url: str = ""
    #: Host suffix for previews: port P is at <preview_scheme>://P-<id>.<preview_domain>.
    preview_domain: str = ""
    #: "https", or "http" on an installation that serves previews without TLS.
    preview_scheme: str = "https"
    #: Why the sandbox is FAILED.
    error: str = ""
    attempts: List[PlacementAttempt] = field(default_factory=list)
    #: Name of the warm pool this sandbox came from, if any.
    pool: str = ""
    #: Hosts the sandbox may reach through the egress proxy without a secret.
    allowed_hosts: List[str] = field(default_factory=list)


def preview_scheme_from_json(value: JSONValue) -> str:
    """Servers older than the field leave it empty; they serve previews on https."""
    return "http" if value == "http" else "https"


def sandbox_info_from_json(obj: JSONObject) -> SandboxInfo:
    return SandboxInfo(
        id=get_str(obj, "id"),
        state=sandbox_state_from_json(obj.get("state")),
        connection_id=get_str(obj, "connectionId"),
        provider=get_str(obj, "provider"),
        provider_sandbox_id=get_str(obj, "providerSandboxId"),
        image=get_str(obj, "image"),
        region=get_str(obj, "region"),
        resources=resources_from_json(get_object(obj, "resources")),
        labels=get_str_map(obj, "labels"),
        created_at=get_timestamp(obj, "createdAt"),
        expires_at=get_timestamp(obj, "expiresAt"),
        relay_url=get_str(obj, "relayUrl"),
        preview_domain=get_str(obj, "previewDomain"),
        preview_scheme=preview_scheme_from_json(obj.get("previewScheme")),
        error=get_str(obj, "error"),
        attempts=[placement_attempt_from_json(a) for a in get_objects(obj, "attempts")],
        pool=get_str(obj, "pool"),
        allowed_hosts=get_strs(obj, "allowedHosts"),
    )


@dataclass(frozen=True)
class SandboxToken:
    """A signed sandbox token for the relay."""

    token: str = field(repr=False)
    expires_at: Optional[datetime] = None


def sandbox_token_from_json(obj: JSONObject) -> SandboxToken:
    return SandboxToken(token=get_str(obj, "token"), expires_at=get_timestamp(obj, "expiresAt"))


@dataclass(frozen=True)
class Snapshot:
    id: str
    name: str = ""
    sandbox_id: str = ""
    connection_id: str = ""
    provider: str = ""
    #: True when the snapshot includes process memory, not only disk.
    includes_memory: bool = False
    created_at: Optional[datetime] = None


def snapshot_from_json(obj: JSONObject) -> Snapshot:
    return Snapshot(
        id=get_str(obj, "id"),
        name=get_str(obj, "name"),
        sandbox_id=get_str(obj, "sandboxId"),
        connection_id=get_str(obj, "connectionId"),
        provider=get_str(obj, "provider"),
        includes_memory=get_bool(obj, "includesMemory"),
        created_at=get_timestamp(obj, "createdAt"),
    )


@dataclass(frozen=True)
class Capabilities:
    """What a provider connection can do."""

    custom_image: bool = False
    stop: bool = False
    snapshot: bool = False
    memory_snapshot: bool = False
    fork: bool = False
    native_egress_policy: bool = False
    gpu: bool = False
    #: None or zero means unlimited.
    max_lifetime: Optional[timedelta] = None
    regions: List[str] = field(default_factory=list)


def capabilities_from_json(obj: Optional[JSONObject]) -> Capabilities:
    if obj is None:
        return Capabilities()
    return Capabilities(
        custom_image=get_bool(obj, "customImage"),
        stop=get_bool(obj, "stop"),
        snapshot=get_bool(obj, "snapshot"),
        memory_snapshot=get_bool(obj, "memorySnapshot"),
        fork=get_bool(obj, "fork"),
        native_egress_policy=get_bool(obj, "nativeEgressPolicy"),
        gpu=get_bool(obj, "gpu"),
        max_lifetime=get_duration(obj, "maxLifetime"),
        regions=get_strs(obj, "regions"),
    )


@dataclass(frozen=True)
class Provider:
    name: str
    #: Credential keys the provider reads, such as "api_key".
    credential_keys: List[str] = field(default_factory=list)


def provider_from_json(obj: JSONObject) -> Provider:
    return Provider(name=get_str(obj, "name"), credential_keys=get_strs(obj, "credentialKeys"))


@dataclass(frozen=True)
class Connection:
    """One account at one sandbox provider."""

    id: str
    #: Unique per tenant; usable wherever a connection ID is accepted.
    name: str = ""
    provider: str = ""
    #: Lower numbers are tried first during placement.
    priority: int = 0
    capabilities: Capabilities = field(default_factory=Capabilities)
    health: ConnectionHealth = ConnectionHealth.UNSPECIFIED
    created_at: Optional[datetime] = None


def connection_from_json(obj: JSONObject) -> Connection:
    return Connection(
        id=get_str(obj, "id"),
        name=get_str(obj, "name"),
        provider=get_str(obj, "provider"),
        priority=get_int(obj, "priority"),
        capabilities=capabilities_from_json(get_object(obj, "capabilities")),
        health=connection_health_from_json(obj.get("health")),
        created_at=get_timestamp(obj, "createdAt"),
    )


@dataclass(frozen=True)
class ProbeStep:
    name: str
    ok: bool = False
    error: str = ""
    duration: Optional[timedelta] = None


@dataclass(frozen=True)
class ConnectionTestResult:
    """The outcome of the conformance probe run by ``connections.test``."""

    ok: bool
    steps: List[ProbeStep] = field(default_factory=list)


def connection_test_result_from_json(obj: JSONObject) -> ConnectionTestResult:
    return ConnectionTestResult(
        ok=get_bool(obj, "ok"),
        steps=[
            ProbeStep(
                name=get_str(s, "name"),
                ok=get_bool(s, "ok"),
                error=get_str(s, "error"),
                duration=get_duration(s, "duration"),
            )
            for s in get_objects(obj, "steps")
        ],
    )


@dataclass(frozen=True)
class SecretReference:
    """A value kept in an external secret store, read when a sandbox needs it."""

    #: Name of a secret store.
    store: str
    #: Path of the secret in the store, such as "app/github".
    path: str
    #: Field of the secret holding the value.
    key: str
    #: Pins a version of the store's secret; 0 follows the latest.
    version: int = 0


@dataclass(frozen=True)
class Secret:
    """A secret's metadata. The value is never returned."""

    name: str
    #: Hosts the secret may be sent to, such as "api.github.com".
    hosts: List[str] = field(default_factory=list)
    #: Environment variable set in the sandbox to the placeholder value.
    env: str = ""
    #: The placeholder the sandbox sees in place of the value.
    placeholder: str = ""
    updated_at: Optional[datetime] = None
    description: str = ""
    #: Header rule: the placeholder is only replaced in this header...
    header_name: str = ""
    #: ...in this form: "bearer", "basic" or "raw"; empty for no rule.
    header_format: str = ""
    #: Current version of an inline value; 0 for a reference.
    version: int = 0
    #: Set when the value lives in a secret store.
    reference: Optional[SecretReference] = None


_HEADER_FORMATS = {
    "HEADER_FORMAT_BEARER": "bearer",
    "HEADER_FORMAT_BASIC": "basic",
    "HEADER_FORMAT_RAW": "raw",
}


def header_format_to_proto(fmt: str) -> str:
    for proto, name in _HEADER_FORMATS.items():
        if name == fmt:
            return proto
    raise ValueError("header_format must be bearer, basic or raw")


def secret_from_json(obj: JSONObject) -> Secret:
    ref = get_object(obj, "reference")
    return Secret(
        name=get_str(obj, "name"),
        hosts=get_strs(obj, "hosts"),
        env=get_str(obj, "env"),
        placeholder=get_str(obj, "placeholder"),
        updated_at=get_timestamp(obj, "updatedAt"),
        description=get_str(obj, "description"),
        header_name=get_str(obj, "headerName"),
        header_format=_HEADER_FORMATS.get(get_str(obj, "headerFormat"), ""),
        version=get_int(obj, "version"),
        reference=None
        if ref is None
        else SecretReference(
            store=get_str(ref, "store"),
            path=get_str(ref, "path"),
            key=get_str(ref, "key"),
            version=get_int(ref, "version"),
        ),
    )


@dataclass(frozen=True)
class SecretVersion:
    """One retained version of an inline secret. The value is never returned."""

    version: int
    created_at: Optional[datetime] = None
    current: bool = False


def secret_version_from_json(obj: JSONObject) -> SecretVersion:
    return SecretVersion(
        version=get_int(obj, "version"),
        created_at=get_timestamp(obj, "createdAt"),
        current=get_bool(obj, "current"),
    )


@dataclass(frozen=True)
class VaultStoreConfig:
    """The non-secret configuration of a HashiCorp Vault (KV v2) store."""

    address: str
    mount: str = ""
    namespace: str = ""
    ca_cert: str = ""
    auth_method: str = ""
    approle_mount: str = ""


@dataclass(frozen=True)
class SecretStore:
    """An external secret store. Credentials are never returned."""

    name: str
    kind: str = ""
    vault: Optional[VaultStoreConfig] = None
    #: How long a value is cached in memory; None means the server default (60 s).
    cache_ttl: Optional[timedelta] = None
    created_at: Optional[datetime] = None
    updated_at: Optional[datetime] = None


def secret_store_from_json(obj: JSONObject) -> SecretStore:
    v = get_object(obj, "vault")
    return SecretStore(
        name=get_str(obj, "name"),
        kind=get_str(obj, "kind"),
        vault=None
        if v is None
        else VaultStoreConfig(
            address=get_str(v, "address"),
            mount=get_str(v, "mount"),
            namespace=get_str(v, "namespace"),
            ca_cert=get_str(v, "caCert"),
            auth_method=get_str(v, "authMethod"),
            approle_mount=get_str(v, "approleMount"),
        ),
        cache_ttl=get_duration(obj, "cacheTtl"),
        created_at=get_timestamp(obj, "createdAt"),
        updated_at=get_timestamp(obj, "updatedAt"),
    )


@dataclass(frozen=True)
class Pool:
    """A warm pool of sandboxes created ahead of time."""

    name: str
    connection_id: str = ""
    image: str = ""
    resources: Resources = field(default_factory=Resources)
    region: str = ""
    #: How many ready sandboxes to keep.
    size: int = 0
    #: How many are ready now.
    ready: int = 0
    max_age: Optional[timedelta] = None


@dataclass(frozen=True)
class PublicPort:
    """A port published on a public hostname, reachable without a Farstar token.

    ``url`` is where the port is reachable. Use it as given: it is not built
    from ``label``, and the route behind it may change.
    """

    sandbox_id: str
    port: int
    #: The hostname's first label.
    label: str = ""
    url: str = ""
    created_at: Optional[datetime] = None


def public_port_from_json(obj: JSONObject) -> PublicPort:
    return PublicPort(
        sandbox_id=get_str(obj, "sandboxId"),
        port=get_int(obj, "port"),
        label=get_str(obj, "label"),
        url=get_str(obj, "url"),
        created_at=get_timestamp(obj, "createdAt"),
    )


def pool_from_json(obj: JSONObject) -> Pool:
    return Pool(
        name=get_str(obj, "name"),
        connection_id=get_str(obj, "connectionId"),
        image=get_str(obj, "image"),
        resources=resources_from_json(get_object(obj, "resources")),
        region=get_str(obj, "region"),
        size=get_int(obj, "size"),
        ready=get_int(obj, "ready"),
        max_age=get_duration(obj, "maxAge"),
    )


@dataclass(frozen=True)
class ConnectionUsage:
    """Sandbox time used on one connection within a period."""

    connection_id: str = ""
    provider: str = ""
    #: Seconds sandboxes on this connection spent started within the period.
    sandbox_seconds: int = 0
    #: Sandboxes that were started at any point within the period.
    sandboxes: int = 0


@dataclass(frozen=True)
class Usage:
    """Sandbox time used within a period, in total and per connection."""

    #: Start of the period, inclusive.
    start: Optional[datetime] = None
    #: End of the period, exclusive.
    end: Optional[datetime] = None
    #: Seconds sandboxes spent started within the period.
    sandbox_seconds: int = 0
    #: Sandboxes that were started at any point within the period.
    sandboxes: int = 0
    connections: List[ConnectionUsage] = field(default_factory=list)


def usage_from_json(obj: JSONObject) -> Usage:
    return Usage(
        start=get_timestamp(obj, "start"),
        end=get_timestamp(obj, "end"),
        # int64 fields arrive as strings in proto3 JSON.
        sandbox_seconds=get_int(obj, "sandboxSeconds"),
        sandboxes=get_int(obj, "sandboxes"),
        connections=[
            ConnectionUsage(
                connection_id=get_str(c, "connectionId"),
                provider=get_str(c, "provider"),
                sandbox_seconds=get_int(c, "sandboxSeconds"),
                sandboxes=get_int(c, "sandboxes"),
            )
            for c in get_objects(obj, "connections")
        ],
    )


# -- relay -------------------------------------------------------------------


@dataclass(frozen=True)
class ExecEvent:
    """One event of a streamed command.

    ``type`` is "stdout" or "stderr" (``data`` holds the bytes) or "exit"
    (``exit_code`` is set; -1 means killed by a signal). The exit event is
    always the last one.
    """

    type: str
    data: bytes = b""
    exit_code: Optional[int] = None
    #: The text of ``data``, decoded by the stream so that a codepoint split
    #: across two events comes out whole. None for an event made by hand.
    decoded: Optional[str] = field(default=None, repr=False, compare=False)

    @property
    def text(self) -> str:
        """``data`` decoded as UTF-8, safe across event boundaries.

        A codepoint split across two events is part of the later event's
        text. The stream ends a cut-off codepoint with U+FFFD in an event
        with empty ``data`` just before the exit event.
        """
        if self.decoded is not None:
            return self.decoded
        return self.data.decode("utf-8", errors="replace")


def exec_event_from_json(obj: JSONObject) -> ExecEvent:
    kind = get_str(obj, "type")
    if kind == "exit":
        return ExecEvent(type=kind, exit_code=get_int(obj, "code"))
    raw = get_str(obj, "data")
    try:
        data = base64.b64decode(raw, validate=True) if raw else b""
    except (binascii.Error, ValueError) as exc:
        raise ValueError(f"exec event carries invalid base64 data: {exc}") from exc
    return ExecEvent(type=kind, data=data)


@dataclass(frozen=True)
class ExecResult:
    """A finished command. ``stdout`` and ``stderr`` are UTF-8 text; the raw
    bytes are in ``stdout_bytes`` and ``stderr_bytes``."""

    stdout: str
    stderr: str
    #: -1 means the command was killed by a signal.
    exit_code: int
    stdout_bytes: bytes = field(default=b"", repr=False)
    stderr_bytes: bytes = field(default=b"", repr=False)

    @property
    def ok(self) -> bool:
        return self.exit_code == 0


@dataclass(frozen=True)
class FileEntry:
    """One entry of a directory listing."""

    name: str
    size: int = 0
    #: Permission bits, such as 0o644.
    mode: int = 0
    is_dir: bool = False
    modified_at: Optional[datetime] = None


def file_entries_from_json(value: JSONValue) -> List[FileEntry]:
    return [
        FileEntry(
            name=get_str(obj, "name"),
            size=get_int(obj, "size"),
            mode=get_int(obj, "mode"),
            is_dir=get_bool(obj, "is_dir"),
            modified_at=get_timestamp(obj, "mod_time"),
        )
        for obj in objects(value)
    ]


@dataclass(frozen=True)
class AgentInfo:
    """The in-sandbox agent's description of itself."""

    version: str = ""
    hostname: str = ""
    os: str = ""
    arch: str = ""


def agent_info_from_json(obj: JSONObject) -> AgentInfo:
    return AgentInfo(
        version=get_str(obj, "version"),
        hostname=get_str(obj, "hostname"),
        os=get_str(obj, "os"),
        arch=get_str(obj, "arch"),
    )


@dataclass(frozen=True)
class SandboxStatus:
    """The relay's view of a sandbox's agent connection."""

    connected: bool = False
    #: Tunnel classes currently connected: "control" and/or "data".
    classes: List[str] = field(default_factory=list)


def sandbox_status_from_json(obj: JSONObject) -> SandboxStatus:
    return SandboxStatus(connected=get_bool(obj, "connected"), classes=get_strs(obj, "classes"))
