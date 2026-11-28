"""Control-plane request and response messages in proto3 JSON form.

Mirrors proto/farstar/v1/farstar.proto. Field names are lowerCamelCase, enums
are their string names, durations are strings like "3600s". Fields at their
default value are omitted, as proto3 JSON allows.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime
from typing import Dict, List, Mapping, Optional, Sequence

from ._wire import (
    Duration,
    JSONObject,
    JSONValue,
    get_objects,
    get_str,
    get_timestamp,
    optional_duration_to_proto,
    optional_timestamp_to_proto,
    require_object,
)
from .types import (
    Connection,
    Pool,
    Provider,
    PublicPort,
    Resources,
    SandboxInfo,
    Secret,
    SecretReference,
    SecretStore,
    SecretVersion,
    Snapshot,
    Usage,
    connection_from_json,
    header_format_to_proto,
    pool_from_json,
    provider_from_json,
    public_port_from_json,
    resources_to_json,
    sandbox_info_from_json,
    secret_from_json,
    secret_store_from_json,
    secret_version_from_json,
    snapshot_from_json,
    usage_from_json,
)

SANDBOX_SERVICE = "farstar.v1.SandboxService"
CONNECTION_SERVICE = "farstar.v1.ConnectionService"
SECRET_SERVICE = "farstar.v1.SecretService"
SECRET_STORE_SERVICE = "farstar.v1.SecretStoreService"
POOL_SERVICE = "farstar.v1.PoolService"
USAGE_SERVICE = "farstar.v1.UsageService"
PUBLIC_PORT_SERVICE = "farstar.v1.PublicPortService"


def _compact(fields: Mapping[str, JSONValue]) -> Dict[str, JSONValue]:
    """Drops fields at their proto3 default (None, "", 0, false, empty)."""
    return {k: v for k, v in fields.items() if not _is_default(v)}


def _is_default(value: JSONValue) -> bool:
    if value is None or isinstance(value, bool):
        return not value
    if isinstance(value, (int, float)):
        return value == 0
    return len(value) == 0


def _resources(value: Optional[Resources]) -> Optional[Dict[str, JSONValue]]:
    return None if value is None else resources_to_json(value)


# -- sandboxes ---------------------------------------------------------------


@dataclass(frozen=True)
class CreateSandboxRequest:
    image: str = ""
    snapshot_id: str = ""
    resources: Optional[Resources] = None
    env: Mapping[str, str] = field(default_factory=dict)
    labels: Mapping[str, str] = field(default_factory=dict)
    connections: Sequence[str] = ()
    region: str = ""
    idempotency_key: str = ""
    lifetime: Optional[Duration] = None
    auto_stop_after: Optional[Duration] = None
    secrets: Sequence[str] = ()
    pool: str = ""
    no_wait: bool = False
    allowed_hosts: Sequence[str] = ()

    def to_json(self) -> Dict[str, JSONValue]:
        return _compact(
            {
                "image": self.image,
                "snapshotId": self.snapshot_id,
                "resources": _resources(self.resources),
                "env": dict(self.env),
                "labels": dict(self.labels),
                "connections": list(self.connections),
                "region": self.region,
                "idempotencyKey": self.idempotency_key,
                "lifetime": optional_duration_to_proto(self.lifetime),
                "autoStopAfter": optional_duration_to_proto(self.auto_stop_after),
                "secrets": list(self.secrets),
                "pool": self.pool,
                "noWait": self.no_wait,
                "allowedHosts": list(self.allowed_hosts),
            }
        )


@dataclass(frozen=True)
class CreateSandboxResponse:
    sandbox: SandboxInfo
    token: str = field(default="", repr=False)
    token_expires_at: Optional[datetime] = None

    @staticmethod
    def from_json(obj: JSONObject) -> CreateSandboxResponse:
        return CreateSandboxResponse(
            sandbox=sandbox_from_response(obj),
            token=get_str(obj, "token"),
            token_expires_at=get_timestamp(obj, "tokenExpiresAt"),
        )


@dataclass(frozen=True)
class SandboxIDRequest:
    """GetSandbox, DeleteSandbox, StopSandbox and StartSandbox requests."""

    id: str

    def to_json(self) -> Dict[str, JSONValue]:
        return {"id": self.id}


@dataclass(frozen=True)
class ListSandboxesRequest:
    labels: Mapping[str, str] = field(default_factory=dict)
    include_terminated: bool = False
    page_size: int = 0
    page_token: str = ""

    def to_json(self) -> Dict[str, JSONValue]:
        return _compact(
            {
                "labels": dict(self.labels),
                "includeTerminated": self.include_terminated,
                "pageSize": self.page_size,
                "pageToken": self.page_token,
            }
        )


@dataclass(frozen=True)
class ListSandboxesResponse:
    sandboxes: List[SandboxInfo]
    next_page_token: str = ""

    @staticmethod
    def from_json(obj: JSONObject) -> ListSandboxesResponse:
        return ListSandboxesResponse(
            sandboxes=[sandbox_info_from_json(s) for s in get_objects(obj, "sandboxes")],
            next_page_token=get_str(obj, "nextPageToken"),
        )


@dataclass(frozen=True)
class CreateSandboxTokenRequest:
    sandbox_id: str
    scopes: Sequence[str] = ()
    ttl: Optional[Duration] = None

    def to_json(self) -> Dict[str, JSONValue]:
        return _compact(
            {
                "sandboxId": self.sandbox_id,
                "scopes": list(self.scopes),
                "ttl": optional_duration_to_proto(self.ttl),
            }
        )


@dataclass(frozen=True)
class CreateSnapshotRequest:
    sandbox_id: str
    name: str = ""

    def to_json(self) -> Dict[str, JSONValue]:
        return _compact({"sandboxId": self.sandbox_id, "name": self.name})


def sandbox_from_response(obj: JSONObject) -> SandboxInfo:
    """Decodes the ``sandbox`` field of a Create/Get/Stop/Start response."""
    return sandbox_info_from_json(require_object(obj, "sandbox"))


def snapshot_from_response(obj: JSONObject) -> Snapshot:
    return snapshot_from_json(require_object(obj, "snapshot"))


def snapshots_from_response(obj: JSONObject) -> List[Snapshot]:
    return [snapshot_from_json(s) for s in get_objects(obj, "snapshots")]


# -- connections -------------------------------------------------------------


@dataclass(frozen=True)
class CreateConnectionRequest:
    name: str
    provider: str
    credentials: Mapping[str, str] = field(default_factory=dict, repr=False)
    priority: int = 0

    def to_json(self) -> Dict[str, JSONValue]:
        return _compact(
            {
                "name": self.name,
                "provider": self.provider,
                "credentials": dict(self.credentials),
                "priority": self.priority,
            }
        )


@dataclass(frozen=True)
class UpdateConnectionRequest:
    id: str
    #: None leaves the priority unchanged; 0 is a real value and is sent.
    priority: Optional[int] = None
    credentials: Mapping[str, str] = field(default_factory=dict, repr=False)

    def to_json(self) -> Dict[str, JSONValue]:
        out = _compact({"id": self.id, "credentials": dict(self.credentials)})
        if self.priority is not None:
            out["priority"] = self.priority
        return out


@dataclass(frozen=True)
class TestConnectionRequest:
    __test__ = False  # not a pytest class

    id: str
    image: str = ""

    def to_json(self) -> Dict[str, JSONValue]:
        return _compact({"id": self.id, "image": self.image})


def connection_from_response(obj: JSONObject) -> Connection:
    return connection_from_json(require_object(obj, "connection"))


def connections_from_response(obj: JSONObject) -> List[Connection]:
    return [connection_from_json(c) for c in get_objects(obj, "connections")]


def providers_from_response(obj: JSONObject) -> List[Provider]:
    return [provider_from_json(p) for p in get_objects(obj, "providers")]


# -- secrets -----------------------------------------------------------------


@dataclass(frozen=True)
class PutSecretRequest:
    name: str
    value: str = field(repr=False)
    hosts: Sequence[str] = ()
    env: str = ""
    description: str = ""
    header_name: str = ""
    header_format: str = ""
    reference: Optional[SecretReference] = None

    def to_json(self) -> Dict[str, JSONValue]:
        ref: JSONValue = None
        if self.reference is not None:
            ref = _compact(
                {
                    "store": self.reference.store,
                    "path": self.reference.path,
                    "key": self.reference.key,
                    "version": self.reference.version,
                }
            )
        return _compact(
            {
                "name": self.name,
                "value": self.value,
                "hosts": list(self.hosts),
                "env": self.env,
                "description": self.description,
                "headerName": self.header_name,
                "headerFormat": header_format_to_proto(self.header_format)
                if self.header_format
                else "",
                "reference": ref,
            }
        )


@dataclass(frozen=True)
class SecretVersionRequest:
    """RollbackSecret and DeleteSecretVersion requests."""

    name: str
    version: int

    def to_json(self) -> Dict[str, JSONValue]:
        return {"name": self.name, "version": self.version}


def secret_versions_from_response(obj: JSONObject) -> List[SecretVersion]:
    return [secret_version_from_json(v) for v in get_objects(obj, "versions")]


@dataclass(frozen=True)
class PutVaultStoreRequest:
    name: str
    address: str
    mount: str = ""
    namespace: str = ""
    ca_cert: str = ""
    auth_method: str = "token"
    approle_mount: str = ""
    token: str = field(default="", repr=False)
    role_id: str = ""
    secret_id: str = field(default="", repr=False)
    cache_ttl: Optional[Duration] = None

    def to_json(self) -> Dict[str, JSONValue]:
        out = _compact(
            {
                "name": self.name,
                "vault": _compact(
                    {
                        "address": self.address,
                        "mount": self.mount,
                        "namespace": self.namespace,
                        "caCert": self.ca_cert,
                        "authMethod": self.auth_method,
                        "approleMount": self.approle_mount,
                    }
                ),
                "cacheTtl": optional_duration_to_proto(self.cache_ttl),
            }
        )
        creds = _compact({"token": self.token, "roleId": self.role_id, "secretId": self.secret_id})
        if creds:
            out["vaultCredentials"] = creds
        return out


@dataclass(frozen=True)
class TestSecretStoreRequest:
    name: str
    path: str = ""
    key: str = ""

    def to_json(self) -> Dict[str, JSONValue]:
        return _compact({"name": self.name, "path": self.path, "key": self.key})


def secret_store_from_response(obj: JSONObject) -> SecretStore:
    return secret_store_from_json(require_object(obj, "store"))


def secret_stores_from_response(obj: JSONObject) -> List[SecretStore]:
    return [secret_store_from_json(s) for s in get_objects(obj, "stores")]


@dataclass(frozen=True)
class NameRequest:
    """DeleteSecret and DeletePool requests."""

    name: str

    def to_json(self) -> Dict[str, JSONValue]:
        return {"name": self.name}


def secret_from_response(obj: JSONObject) -> Secret:
    return secret_from_json(require_object(obj, "secret"))


def secrets_from_response(obj: JSONObject) -> List[Secret]:
    return [secret_from_json(s) for s in get_objects(obj, "secrets")]


# -- pools -------------------------------------------------------------------


@dataclass(frozen=True)
class PutPoolRequest:
    name: str
    connection: str = ""
    image: str = ""
    resources: Optional[Resources] = None
    region: str = ""
    size: int = 0
    max_age: Optional[Duration] = None

    def to_json(self) -> Dict[str, JSONValue]:
        return _compact(
            {
                "name": self.name,
                "connection": self.connection,
                "image": self.image,
                "resources": _resources(self.resources),
                "region": self.region,
                "size": self.size,
                "maxAge": optional_duration_to_proto(self.max_age),
            }
        )


def pool_from_response(obj: JSONObject) -> Pool:
    return pool_from_json(require_object(obj, "pool"))


def pools_from_response(obj: JSONObject) -> List[Pool]:
    return [pool_from_json(p) for p in get_objects(obj, "pools")]


# -- usage -------------------------------------------------------------------


@dataclass(frozen=True)
class GetUsageRequest:
    #: None leaves the bound to the server: 30 days before ``end``, and now.
    start: Optional[datetime] = None
    end: Optional[datetime] = None

    def to_json(self) -> Dict[str, JSONValue]:
        return _compact(
            {
                "start": optional_timestamp_to_proto(self.start),
                "end": optional_timestamp_to_proto(self.end),
            }
        )


def usage_from_response(obj: JSONObject) -> Usage:
    return usage_from_json(obj)


# -- public ports ------------------------------------------------------------


@dataclass(frozen=True)
class PublicPortRequest:
    """PublishPort and UnpublishPort requests."""

    sandbox_id: str
    port: int

    def to_json(self) -> Dict[str, JSONValue]:
        if isinstance(self.port, bool) or not isinstance(self.port, int):
            raise ValueError(f"port must be 1-65535, got {self.port!r}")
        if not 1 <= self.port <= 65535:
            raise ValueError(f"port must be 1-65535, got {self.port!r}")
        return {"sandboxId": self.sandbox_id, "port": self.port}


def public_port_from_response(obj: JSONObject) -> PublicPort:
    return public_port_from_json(require_object(obj, "publicPort"))


def public_ports_from_response(obj: JSONObject) -> List[PublicPort]:
    return [public_port_from_json(p) for p in get_objects(obj, "publicPorts")]
