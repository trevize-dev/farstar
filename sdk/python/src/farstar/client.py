"""The Farstar clients: ``Farstar`` (sync) and ``AsyncFarstar`` (async)."""

from __future__ import annotations

import os
from dataclasses import dataclass
from datetime import datetime
from types import TracebackType
from typing import List, Mapping, Optional, Sequence, Type

import httpx

from . import _messages as m
from ._transport import (
    DEFAULT_BASE_URL,
    DEFAULT_TIMEOUT,
    LONG_CALL_TIMEOUT,
    AsyncControlPlane,
    ControlPlane,
)
from ._wire import Duration, get_bool, get_str
from .errors import APIKeyRequiredError
from .sandbox import AsyncSandbox, Sandbox
from .sessions import AsyncEnvironments, AsyncSessions, Environments, Sessions
from .types import (
    Connection,
    ConnectionTestResult,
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
    connection_test_result_from_json,
)

__all__ = [
    "AsyncConnections",
    "AsyncFarstar",
    "AsyncPools",
    "AsyncPublicPorts",
    "AsyncSandboxes",
    "AsyncSecrets",
    "AsyncSnapshots",
    "AsyncUsageAPI",
    "Connections",
    "Farstar",
    "Pools",
    "PublicPorts",
    "Sandboxes",
    "Secrets",
    "Snapshots",
    "UsageAPI",
]

_EMPTY: Mapping[str, str] = {}


def _resolve(api_key: Optional[str], base_url: Optional[str]) -> tuple[str, str]:
    key = api_key or os.environ.get("FARSTAR_API_KEY", "")
    if not key:
        raise APIKeyRequiredError(
            "no API key: pass api_key= or set the FARSTAR_API_KEY environment variable"
        )
    url = base_url or os.environ.get("FARSTAR_API_URL") or DEFAULT_BASE_URL
    return key, url


def _create_request(
    *,
    image: str,
    snapshot: str,
    resources: Optional[Resources],
    env: Optional[Mapping[str, str]],
    labels: Optional[Mapping[str, str]],
    connections: Optional[Sequence[str]],
    region: str,
    lifetime: Optional[Duration],
    auto_stop_after: Optional[Duration],
    secrets: Optional[Sequence[str]],
    allowed_hosts: Optional[Sequence[str]],
    pool: Optional[str],
    idempotency_key: Optional[str],
    wait: bool,
) -> m.CreateSandboxRequest:
    return m.CreateSandboxRequest(
        image=image,
        snapshot_id=snapshot,
        resources=resources,
        env=env or _EMPTY,
        labels=labels or _EMPTY,
        connections=connections or (),
        region=region,
        idempotency_key=idempotency_key or "",
        lifetime=lifetime,
        auto_stop_after=auto_stop_after,
        secrets=secrets or (),
        pool=pool or "",
        no_wait=not wait,
        allowed_hosts=allowed_hosts or (),
    )


# ---------------------------------------------------------------------------
# Sync
# ---------------------------------------------------------------------------


class Sandboxes:
    def __init__(self, control: ControlPlane) -> None:
        self._control = control

    def _handle(
        self, info: SandboxInfo, response: Optional[m.CreateSandboxResponse] = None
    ) -> Sandbox:
        return Sandbox(
            id=info.id,
            relay_url=info.relay_url,
            preview_domain=info.preview_domain,
            preview_scheme=info.preview_scheme,
            http=self._control.http,
            control=self._control,
            info=info,
            token=(response.token or None) if response else None,
            token_expires_at=response.token_expires_at if response else None,
        )

    def create(
        self,
        *,
        image: str = "",
        snapshot: str = "",
        resources: Optional[Resources] = None,
        env: Optional[Mapping[str, str]] = None,
        labels: Optional[Mapping[str, str]] = None,
        connections: Optional[Sequence[str]] = None,
        region: str = "",
        lifetime: Optional[Duration] = None,
        auto_stop_after: Optional[Duration] = None,
        secrets: Optional[Sequence[str]] = None,
        allowed_hosts: Optional[Sequence[str]] = None,
        pool: Optional[str] = None,
        idempotency_key: Optional[str] = None,
        wait: bool = True,
    ) -> Sandbox:
        """Creates a sandbox on the first provider connection that accepts it.

        ``image`` is an OCI image (or a provider template name); ``snapshot``
        restores a snapshot ID instead. ``connections`` lists connection names
        or IDs to try, in order; empty uses all of them by priority.
        ``lifetime`` deletes the sandbox that long after creation, and
        ``auto_stop_after`` stops it after that much idle time. ``secrets``
        names secrets the sandbox may use through the egress proxy. A sandbox
        with secrets can reach only its secrets' hosts over HTTPS;
        ``allowed_hosts`` lists the other hosts it needs, such as
        "registry.npmjs.org" or "*.example.com". No secret is sent to them.
        ``pool`` takes a pre-warmed sandbox from a pool. ``idempotency_key`` makes the
        call safe to retry. With ``wait=False`` the call returns as soon as
        the sandbox is accepted; use ``wait_until_running()`` before using it.
        """
        request = _create_request(
            image=image,
            snapshot=snapshot,
            resources=resources,
            env=env,
            labels=labels,
            connections=connections,
            region=region,
            lifetime=lifetime,
            auto_stop_after=auto_stop_after,
            secrets=secrets,
            allowed_hosts=allowed_hosts,
            pool=pool,
            idempotency_key=idempotency_key,
            wait=wait,
        )
        response = m.CreateSandboxResponse.from_json(
            self._control.call(
                m.SANDBOX_SERVICE, "CreateSandbox", request.to_json(), timeout=LONG_CALL_TIMEOUT
            )
        )
        return self._handle(response.sandbox, response)

    def get(self, id: str) -> Sandbox:
        """Fetches a sandbox. Its sandbox token is minted on first use."""
        response = self._control.call(
            m.SANDBOX_SERVICE, "GetSandbox", m.SandboxIDRequest(id).to_json()
        )
        return self._handle(m.sandbox_from_response(response))

    def list(
        self,
        *,
        labels: Optional[Mapping[str, str]] = None,
        include_terminated: bool = False,
        page_size: int = 0,
    ) -> List[Sandbox]:
        """Lists sandboxes carrying all of ``labels``, following every page.

        ``include_terminated`` adds DELETED and FAILED sandboxes.
        """
        out: List[Sandbox] = []
        page_token = ""
        seen = {page_token}
        while True:
            request = m.ListSandboxesRequest(
                labels=labels or _EMPTY,
                include_terminated=include_terminated,
                page_size=page_size,
                page_token=page_token,
            )
            page = m.ListSandboxesResponse.from_json(
                self._control.call(m.SANDBOX_SERVICE, "ListSandboxes", request.to_json())
            )
            out.extend(self._handle(info) for info in page.sandboxes)
            # A token handed out before would loop forever: stop there.
            if not page.next_page_token or page.next_page_token in seen:
                return out
            seen.add(page.next_page_token)
            page_token = page.next_page_token


class Snapshots:
    """Snapshots are taken with ``sandbox.snapshot()``."""

    def __init__(self, control: ControlPlane) -> None:
        self._control = control

    def list(self) -> List[Snapshot]:
        return m.snapshots_from_response(self._control.call(m.SANDBOX_SERVICE, "ListSnapshots", {}))

    def delete(self, id: str) -> None:
        self._control.call(m.SANDBOX_SERVICE, "DeleteSnapshot", m.SandboxIDRequest(id).to_json())


class Connections:
    """Provider connections: one account at one sandbox provider each."""

    def __init__(self, control: ControlPlane) -> None:
        self._control = control

    def providers(self) -> List[Provider]:
        """The providers this Farstar supports and the credential keys they read."""
        return m.providers_from_response(
            self._control.call(m.CONNECTION_SERVICE, "ListProviders", {})
        )

    def create(
        self,
        *,
        name: str,
        provider: str,
        credentials: Optional[Mapping[str, str]] = None,
        priority: int = 0,
    ) -> Connection:
        """Adds a connection. Credentials are stored encrypted and never returned.

        Leave ``credentials`` out for a provider that reads none, such as "docker".
        """
        request = m.CreateConnectionRequest(
            name=name, provider=provider, credentials=credentials or _EMPTY, priority=priority
        )
        return m.connection_from_response(
            self._control.call(m.CONNECTION_SERVICE, "CreateConnection", request.to_json())
        )

    def list(self) -> List[Connection]:
        return m.connections_from_response(
            self._control.call(m.CONNECTION_SERVICE, "ListConnections", {})
        )

    def update(
        self,
        id: str,
        *,
        priority: Optional[int] = None,
        credentials: Optional[Mapping[str, str]] = None,
    ) -> Connection:
        """Changes the priority and/or replaces the credentials; None leaves a field as is."""
        request = m.UpdateConnectionRequest(
            id=id, priority=priority, credentials=credentials or _EMPTY
        )
        return m.connection_from_response(
            self._control.call(m.CONNECTION_SERVICE, "UpdateConnection", request.to_json())
        )

    def delete(self, id: str) -> None:
        self._control.call(
            m.CONNECTION_SERVICE, "DeleteConnection", m.SandboxIDRequest(id).to_json()
        )

    def test(self, id: str, *, image: str = "") -> ConnectionTestResult:
        """Runs the conformance probe: create, exec, file round trip, agent connect, delete."""
        request = m.TestConnectionRequest(id=id, image=image)
        return connection_test_result_from_json(
            self._control.call(
                m.CONNECTION_SERVICE,
                "TestConnection",
                request.to_json(),
                timeout=LONG_CALL_TIMEOUT,
            )
        )


class Secrets:
    """Secrets are injected by the egress proxy and never enter a sandbox."""

    def __init__(self, control: ControlPlane) -> None:
        self._control = control

    def put(
        self,
        name: str,
        value: str = "",
        *,
        hosts: Sequence[str],
        env: str = "",
        reference: Optional[SecretReference] = None,
        description: str = "",
        header_name: str = "",
        header_format: str = "",
    ) -> Secret:
        """Creates or replaces a secret.

        ``hosts`` are the hosts it may be sent to (at most 20), such as
        "api.github.com" or "*.example.com". ``env`` is the environment
        variable that holds the placeholder inside the sandbox.

        Give either ``value`` (stored encrypted; a new value becomes a new
        version and the placeholder stays the same) or ``reference`` (read
        from a secret store when needed, never stored by Farstar).
        ``header_format`` ("bearer", "basic" or "raw") adds a header rule:
        the placeholder is then only replaced in ``header_name`` (default
        Authorization) in that form.
        """
        request = m.PutSecretRequest(
            name=name,
            value=value,
            hosts=hosts,
            env=env,
            description=description,
            header_name=header_name,
            header_format=header_format,
            reference=reference,
        )
        return m.secret_from_response(
            self._control.call(m.SECRET_SERVICE, "PutSecret", request.to_json())
        )

    def list(self) -> List[Secret]:
        return m.secrets_from_response(self._control.call(m.SECRET_SERVICE, "ListSecrets", {}))

    def delete(self, name: str) -> None:
        self._control.call(m.SECRET_SERVICE, "DeleteSecret", m.NameRequest(name).to_json())

    def versions(self, name: str) -> List[SecretVersion]:
        """The retained versions of an inline secret, newest first. Never values."""
        return m.secret_versions_from_response(
            self._control.call(
                m.SECRET_SERVICE, "ListSecretVersions", m.NameRequest(name).to_json()
            )
        )

    def rollback(self, name: str, version: int) -> Secret:
        """Makes the value of an earlier version current again, as a new version."""
        request = m.SecretVersionRequest(name=name, version=version)
        return m.secret_from_response(
            self._control.call(m.SECRET_SERVICE, "RollbackSecret", request.to_json())
        )

    def delete_version(self, name: str, version: int) -> None:
        """Deletes one retained version; the current version cannot be deleted."""
        request = m.SecretVersionRequest(name=name, version=version)
        self._control.call(m.SECRET_SERVICE, "DeleteSecretVersion", request.to_json())


class SecretStores:
    """External secret stores (HashiCorp Vault) that secrets can refer to."""

    def __init__(self, control: ControlPlane) -> None:
        self._control = control

    def put_vault(
        self,
        name: str,
        *,
        address: str,
        token: str = "",
        role_id: str = "",
        secret_id: str = "",
        auth_method: str = "",
        mount: str = "",
        namespace: str = "",
        ca_cert: str = "",
        approle_mount: str = "",
        cache_ttl: Optional[Duration] = None,
    ) -> SecretStore:
        """Creates or replaces a Vault (KV v2) store.

        Authenticate with ``token``, or with ``role_id`` and ``secret_id``
        (AppRole). When replacing a store, leave the credentials out to keep
        the stored ones (and pass ``auth_method``). Credentials are stored
        encrypted and never returned.
        """
        request = _vault_request(
            name,
            address,
            token,
            role_id,
            secret_id,
            auth_method,
            mount,
            namespace,
            ca_cert,
            approle_mount,
            cache_ttl,
        )
        return m.secret_store_from_response(
            self._control.call(m.SECRET_STORE_SERVICE, "PutSecretStore", request.to_json())
        )

    def list(self) -> List[SecretStore]:
        return m.secret_stores_from_response(
            self._control.call(m.SECRET_STORE_SERVICE, "ListSecretStores", {})
        )

    def delete(self, name: str) -> None:
        """Fails while secrets still refer to the store."""
        self._control.call(
            m.SECRET_STORE_SERVICE, "DeleteSecretStore", m.NameRequest(name).to_json()
        )

    def test(self, name: str, *, path: str = "", key: str = "") -> StoreTestResult:
        """Checks reachability and credentials, and with ``path`` and ``key``
        that the value can be read. No value is ever returned."""
        request = m.TestSecretStoreRequest(name=name, path=path, key=key)
        res = self._control.call(m.SECRET_STORE_SERVICE, "TestSecretStore", request.to_json())
        return StoreTestResult(ok=get_bool(res, "ok"), error=get_str(res, "error"))


class Pools:
    """Warm pools keep sandboxes ready so ``sandboxes.create(pool=...)`` is immediate."""

    def __init__(self, control: ControlPlane) -> None:
        self._control = control

    def put(
        self,
        name: str,
        *,
        connection: str,
        image: str,
        size: int,
        resources: Optional[Resources] = None,
        region: str = "",
        max_age: Optional[Duration] = None,
    ) -> Pool:
        """Creates or replaces a pool of ``size`` ready sandboxes on a connection."""
        request = m.PutPoolRequest(
            name=name,
            connection=connection,
            image=image,
            resources=resources,
            region=region,
            size=size,
            max_age=max_age,
        )
        return m.pool_from_response(
            self._control.call(m.POOL_SERVICE, "PutPool", request.to_json())
        )

    def list(self) -> List[Pool]:
        return m.pools_from_response(self._control.call(m.POOL_SERVICE, "ListPools", {}))

    def delete(self, name: str) -> None:
        self._control.call(m.POOL_SERVICE, "DeletePool", m.NameRequest(name).to_json())


class PublicPorts:
    """Ports published on public hostnames, reachable without a Farstar token.

    Anyone with the URL reaches the port: only publish a port whose
    application authenticates its users itself. See docs/public-ports.md.
    """

    def __init__(self, control: ControlPlane) -> None:
        self._control = control

    def publish(self, sandbox_id: str, port: int) -> PublicPort:
        """Publishes a port. Publishing a port that is already public returns
        its existing hostname."""
        request = m.PublicPortRequest(sandbox_id=sandbox_id, port=port)
        return m.public_port_from_response(
            self._control.call(m.PUBLIC_PORT_SERVICE, "PublishPort", request.to_json())
        )

    def list(self, sandbox_id: str = "") -> List[PublicPort]:
        """The tenant's public ports, or only one sandbox's."""
        request = {"sandboxId": sandbox_id} if sandbox_id else {}
        return m.public_ports_from_response(
            self._control.call(m.PUBLIC_PORT_SERVICE, "ListPublicPorts", request)
        )

    def unpublish(self, sandbox_id: str, port: int) -> None:
        """Revokes the hostname and closes connections open through it."""
        request = m.PublicPortRequest(sandbox_id=sandbox_id, port=port)
        self._control.call(m.PUBLIC_PORT_SERVICE, "UnpublishPort", request.to_json())


class UsageAPI:
    """How much sandbox time was used."""

    def __init__(self, control: ControlPlane) -> None:
        self._control = control

    def get(self, *, start: Optional[datetime] = None, end: Optional[datetime] = None) -> Usage:
        """Sandbox time used within a period, in total and per connection.

        ``start`` is inclusive and defaults to 30 days before ``end``; ``end``
        is exclusive and defaults to now. A naive datetime is local time.
        """
        request = m.GetUsageRequest(start=start, end=end)
        return m.usage_from_response(
            self._control.call(m.USAGE_SERVICE, "GetUsage", request.to_json())
        )


class Farstar:
    """The Farstar client.

    ``api_key`` defaults to the ``FARSTAR_API_KEY`` environment variable and
    ``base_url`` to ``FARSTAR_API_URL``, then ``https://api.farstar.sh``.
    Pass ``http_client`` to control proxies, TLS or transports yourself; the
    client then stays yours to close.
    """

    def __init__(
        self,
        *,
        api_key: Optional[str] = None,
        base_url: Optional[str] = None,
        http_client: Optional[httpx.Client] = None,
    ) -> None:
        key, url = _resolve(api_key, base_url)
        self._owns_http = http_client is None
        self._http = http_client or httpx.Client(timeout=DEFAULT_TIMEOUT)
        control = ControlPlane(self._http, url, key)
        self.base_url = control.base_url
        self.sandboxes = Sandboxes(control)
        self.snapshots = Snapshots(control)
        self.connections = Connections(control)
        self.secrets = Secrets(control)
        self.secret_stores = SecretStores(control)
        self.pools = Pools(control)
        #: Ports published on public hostnames; see docs/public-ports.md.
        self.public_ports = PublicPorts(control)
        self.usage = UsageAPI(control)
        #: Named, long-lived units of work in sandboxes (docs/sessions.md).
        self.sessions = Sessions(control)
        #: Snapshots with a repository's dependencies (docs/environments.md).
        self.environments = Environments(control)

    def close(self) -> None:
        if self._owns_http:
            self._http.close()

    def __enter__(self) -> Farstar:
        return self

    def __exit__(
        self,
        exc_type: Optional[Type[BaseException]],
        exc: Optional[BaseException],
        tb: Optional[TracebackType],
    ) -> None:
        self.close()


# ---------------------------------------------------------------------------
# Async
# ---------------------------------------------------------------------------


class AsyncSandboxes:
    def __init__(self, control: AsyncControlPlane) -> None:
        self._control = control

    def _handle(
        self, info: SandboxInfo, response: Optional[m.CreateSandboxResponse] = None
    ) -> AsyncSandbox:
        return AsyncSandbox(
            id=info.id,
            relay_url=info.relay_url,
            preview_domain=info.preview_domain,
            preview_scheme=info.preview_scheme,
            http=self._control.http,
            control=self._control,
            info=info,
            token=(response.token or None) if response else None,
            token_expires_at=response.token_expires_at if response else None,
        )

    async def create(
        self,
        *,
        image: str = "",
        snapshot: str = "",
        resources: Optional[Resources] = None,
        env: Optional[Mapping[str, str]] = None,
        labels: Optional[Mapping[str, str]] = None,
        connections: Optional[Sequence[str]] = None,
        region: str = "",
        lifetime: Optional[Duration] = None,
        auto_stop_after: Optional[Duration] = None,
        secrets: Optional[Sequence[str]] = None,
        allowed_hosts: Optional[Sequence[str]] = None,
        pool: Optional[str] = None,
        idempotency_key: Optional[str] = None,
        wait: bool = True,
    ) -> AsyncSandbox:
        """Creates a sandbox on the first provider connection that accepts it.

        See ``Sandboxes.create`` for the parameters.
        """
        request = _create_request(
            image=image,
            snapshot=snapshot,
            resources=resources,
            env=env,
            labels=labels,
            connections=connections,
            region=region,
            lifetime=lifetime,
            auto_stop_after=auto_stop_after,
            secrets=secrets,
            allowed_hosts=allowed_hosts,
            pool=pool,
            idempotency_key=idempotency_key,
            wait=wait,
        )
        response = m.CreateSandboxResponse.from_json(
            await self._control.call(
                m.SANDBOX_SERVICE, "CreateSandbox", request.to_json(), timeout=LONG_CALL_TIMEOUT
            )
        )
        return self._handle(response.sandbox, response)

    async def get(self, id: str) -> AsyncSandbox:
        """Fetches a sandbox. Its sandbox token is minted on first use."""
        response = await self._control.call(
            m.SANDBOX_SERVICE, "GetSandbox", m.SandboxIDRequest(id).to_json()
        )
        return self._handle(m.sandbox_from_response(response))

    async def list(
        self,
        *,
        labels: Optional[Mapping[str, str]] = None,
        include_terminated: bool = False,
        page_size: int = 0,
    ) -> List[AsyncSandbox]:
        """Lists sandboxes carrying all of ``labels``, following every page.

        ``include_terminated`` adds DELETED and FAILED sandboxes.
        """
        out: List[AsyncSandbox] = []
        page_token = ""
        seen = {page_token}
        while True:
            request = m.ListSandboxesRequest(
                labels=labels or _EMPTY,
                include_terminated=include_terminated,
                page_size=page_size,
                page_token=page_token,
            )
            page = m.ListSandboxesResponse.from_json(
                await self._control.call(m.SANDBOX_SERVICE, "ListSandboxes", request.to_json())
            )
            out.extend(self._handle(info) for info in page.sandboxes)
            # A token handed out before would loop forever: stop there.
            if not page.next_page_token or page.next_page_token in seen:
                return out
            seen.add(page.next_page_token)
            page_token = page.next_page_token


class AsyncSnapshots:
    """Snapshots are taken with ``sandbox.snapshot()``."""

    def __init__(self, control: AsyncControlPlane) -> None:
        self._control = control

    async def list(self) -> List[Snapshot]:
        return m.snapshots_from_response(
            await self._control.call(m.SANDBOX_SERVICE, "ListSnapshots", {})
        )

    async def delete(self, id: str) -> None:
        await self._control.call(
            m.SANDBOX_SERVICE, "DeleteSnapshot", m.SandboxIDRequest(id).to_json()
        )


class AsyncConnections:
    """Provider connections: one account at one sandbox provider each."""

    def __init__(self, control: AsyncControlPlane) -> None:
        self._control = control

    async def providers(self) -> List[Provider]:
        """The providers this Farstar supports and the credential keys they read."""
        return m.providers_from_response(
            await self._control.call(m.CONNECTION_SERVICE, "ListProviders", {})
        )

    async def create(
        self,
        *,
        name: str,
        provider: str,
        credentials: Optional[Mapping[str, str]] = None,
        priority: int = 0,
    ) -> Connection:
        """Adds a connection. Credentials are stored encrypted and never returned.

        Leave ``credentials`` out for a provider that reads none, such as "docker".
        """
        request = m.CreateConnectionRequest(
            name=name, provider=provider, credentials=credentials or _EMPTY, priority=priority
        )
        return m.connection_from_response(
            await self._control.call(m.CONNECTION_SERVICE, "CreateConnection", request.to_json())
        )

    async def list(self) -> List[Connection]:
        return m.connections_from_response(
            await self._control.call(m.CONNECTION_SERVICE, "ListConnections", {})
        )

    async def update(
        self,
        id: str,
        *,
        priority: Optional[int] = None,
        credentials: Optional[Mapping[str, str]] = None,
    ) -> Connection:
        """Changes the priority and/or replaces the credentials; None leaves a field as is."""
        request = m.UpdateConnectionRequest(
            id=id, priority=priority, credentials=credentials or _EMPTY
        )
        return m.connection_from_response(
            await self._control.call(m.CONNECTION_SERVICE, "UpdateConnection", request.to_json())
        )

    async def delete(self, id: str) -> None:
        await self._control.call(
            m.CONNECTION_SERVICE, "DeleteConnection", m.SandboxIDRequest(id).to_json()
        )

    async def test(self, id: str, *, image: str = "") -> ConnectionTestResult:
        """Runs the conformance probe: create, exec, file round trip, agent connect, delete."""
        request = m.TestConnectionRequest(id=id, image=image)
        return connection_test_result_from_json(
            await self._control.call(
                m.CONNECTION_SERVICE,
                "TestConnection",
                request.to_json(),
                timeout=LONG_CALL_TIMEOUT,
            )
        )


class AsyncSecrets:
    """Secrets are injected by the egress proxy and never enter a sandbox."""

    def __init__(self, control: AsyncControlPlane) -> None:
        self._control = control

    async def put(
        self,
        name: str,
        value: str = "",
        *,
        hosts: Sequence[str],
        env: str = "",
        reference: Optional[SecretReference] = None,
        description: str = "",
        header_name: str = "",
        header_format: str = "",
    ) -> Secret:
        """Creates or replaces a secret. See ``Secrets.put``."""
        request = m.PutSecretRequest(
            name=name,
            value=value,
            hosts=hosts,
            env=env,
            description=description,
            header_name=header_name,
            header_format=header_format,
            reference=reference,
        )
        return m.secret_from_response(
            await self._control.call(m.SECRET_SERVICE, "PutSecret", request.to_json())
        )

    async def list(self) -> List[Secret]:
        return m.secrets_from_response(
            await self._control.call(m.SECRET_SERVICE, "ListSecrets", {})
        )

    async def delete(self, name: str) -> None:
        await self._control.call(m.SECRET_SERVICE, "DeleteSecret", m.NameRequest(name).to_json())

    async def versions(self, name: str) -> List[SecretVersion]:
        """See ``Secrets.versions``."""
        return m.secret_versions_from_response(
            await self._control.call(
                m.SECRET_SERVICE, "ListSecretVersions", m.NameRequest(name).to_json()
            )
        )

    async def rollback(self, name: str, version: int) -> Secret:
        """See ``Secrets.rollback``."""
        request = m.SecretVersionRequest(name=name, version=version)
        return m.secret_from_response(
            await self._control.call(m.SECRET_SERVICE, "RollbackSecret", request.to_json())
        )

    async def delete_version(self, name: str, version: int) -> None:
        """See ``Secrets.delete_version``."""
        request = m.SecretVersionRequest(name=name, version=version)
        await self._control.call(m.SECRET_SERVICE, "DeleteSecretVersion", request.to_json())


class AsyncSecretStores:
    """External secret stores (HashiCorp Vault). See ``SecretStores``."""

    def __init__(self, control: AsyncControlPlane) -> None:
        self._control = control

    async def put_vault(
        self,
        name: str,
        *,
        address: str,
        token: str = "",
        role_id: str = "",
        secret_id: str = "",
        auth_method: str = "",
        mount: str = "",
        namespace: str = "",
        ca_cert: str = "",
        approle_mount: str = "",
        cache_ttl: Optional[Duration] = None,
    ) -> SecretStore:
        """See ``SecretStores.put_vault``."""
        request = _vault_request(
            name,
            address,
            token,
            role_id,
            secret_id,
            auth_method,
            mount,
            namespace,
            ca_cert,
            approle_mount,
            cache_ttl,
        )
        return m.secret_store_from_response(
            await self._control.call(m.SECRET_STORE_SERVICE, "PutSecretStore", request.to_json())
        )

    async def list(self) -> List[SecretStore]:
        return m.secret_stores_from_response(
            await self._control.call(m.SECRET_STORE_SERVICE, "ListSecretStores", {})
        )

    async def delete(self, name: str) -> None:
        await self._control.call(
            m.SECRET_STORE_SERVICE, "DeleteSecretStore", m.NameRequest(name).to_json()
        )

    async def test(self, name: str, *, path: str = "", key: str = "") -> StoreTestResult:
        """See ``SecretStores.test``."""
        request = m.TestSecretStoreRequest(name=name, path=path, key=key)
        res = await self._control.call(m.SECRET_STORE_SERVICE, "TestSecretStore", request.to_json())
        return StoreTestResult(ok=get_bool(res, "ok"), error=get_str(res, "error"))


class AsyncPools:
    """Warm pools keep sandboxes ready so ``sandboxes.create(pool=...)`` is immediate."""

    def __init__(self, control: AsyncControlPlane) -> None:
        self._control = control

    async def put(
        self,
        name: str,
        *,
        connection: str,
        image: str,
        size: int,
        resources: Optional[Resources] = None,
        region: str = "",
        max_age: Optional[Duration] = None,
    ) -> Pool:
        """Creates or replaces a pool of ``size`` ready sandboxes on a connection."""
        request = m.PutPoolRequest(
            name=name,
            connection=connection,
            image=image,
            resources=resources,
            region=region,
            size=size,
            max_age=max_age,
        )
        return m.pool_from_response(
            await self._control.call(m.POOL_SERVICE, "PutPool", request.to_json())
        )

    async def list(self) -> List[Pool]:
        return m.pools_from_response(await self._control.call(m.POOL_SERVICE, "ListPools", {}))

    async def delete(self, name: str) -> None:
        await self._control.call(m.POOL_SERVICE, "DeletePool", m.NameRequest(name).to_json())


class AsyncPublicPorts:
    """Async twin of PublicPorts."""

    def __init__(self, control: AsyncControlPlane) -> None:
        self._control = control

    async def publish(self, sandbox_id: str, port: int) -> PublicPort:
        """Publishes a port. Publishing a port that is already public returns
        its existing hostname."""
        request = m.PublicPortRequest(sandbox_id=sandbox_id, port=port)
        return m.public_port_from_response(
            await self._control.call(m.PUBLIC_PORT_SERVICE, "PublishPort", request.to_json())
        )

    async def list(self, sandbox_id: str = "") -> List[PublicPort]:
        """The tenant's public ports, or only one sandbox's."""
        request = {"sandboxId": sandbox_id} if sandbox_id else {}
        return m.public_ports_from_response(
            await self._control.call(m.PUBLIC_PORT_SERVICE, "ListPublicPorts", request)
        )

    async def unpublish(self, sandbox_id: str, port: int) -> None:
        """Revokes the hostname and closes connections open through it."""
        request = m.PublicPortRequest(sandbox_id=sandbox_id, port=port)
        await self._control.call(m.PUBLIC_PORT_SERVICE, "UnpublishPort", request.to_json())


class AsyncUsageAPI:
    """How much sandbox time was used."""

    def __init__(self, control: AsyncControlPlane) -> None:
        self._control = control

    async def get(
        self, *, start: Optional[datetime] = None, end: Optional[datetime] = None
    ) -> Usage:
        """Sandbox time used within a period, in total and per connection.

        See ``UsageAPI.get`` for the parameters.
        """
        request = m.GetUsageRequest(start=start, end=end)
        return m.usage_from_response(
            await self._control.call(m.USAGE_SERVICE, "GetUsage", request.to_json())
        )


class AsyncFarstar:
    """Async twin of Farstar; every call is a coroutine."""

    def __init__(
        self,
        *,
        api_key: Optional[str] = None,
        base_url: Optional[str] = None,
        http_client: Optional[httpx.AsyncClient] = None,
    ) -> None:
        key, url = _resolve(api_key, base_url)
        self._owns_http = http_client is None
        self._http = http_client or httpx.AsyncClient(timeout=DEFAULT_TIMEOUT)
        control = AsyncControlPlane(self._http, url, key)
        self.base_url = control.base_url
        self.sandboxes = AsyncSandboxes(control)
        self.snapshots = AsyncSnapshots(control)
        self.connections = AsyncConnections(control)
        self.secrets = AsyncSecrets(control)
        self.secret_stores = AsyncSecretStores(control)
        self.pools = AsyncPools(control)
        self.public_ports = AsyncPublicPorts(control)
        self.usage = AsyncUsageAPI(control)
        self.sessions = AsyncSessions(control)
        self.environments = AsyncEnvironments(control)

    async def close(self) -> None:
        if self._owns_http:
            await self._http.aclose()

    async def __aenter__(self) -> AsyncFarstar:
        return self

    async def __aexit__(
        self,
        exc_type: Optional[Type[BaseException]],
        exc: Optional[BaseException],
        tb: Optional[TracebackType],
    ) -> None:
        await self.close()


@dataclass(frozen=True)
class StoreTestResult:
    """The outcome of ``SecretStores.test``. ``error`` never holds the store's answer."""

    ok: bool
    error: str = ""


def _vault_request(
    name: str,
    address: str,
    token: str,
    role_id: str,
    secret_id: str,
    auth_method: str,
    mount: str,
    namespace: str,
    ca_cert: str,
    approle_mount: str,
    cache_ttl: Optional[Duration],
) -> m.PutVaultStoreRequest:
    if token and (role_id or secret_id):
        raise ValueError("give a token or role_id and secret_id, not both")
    if bool(role_id) != bool(secret_id):
        raise ValueError("AppRole needs both role_id and secret_id")
    method = auth_method or ("approle" if role_id else "token")
    return m.PutVaultStoreRequest(
        name=name,
        address=address,
        mount=mount,
        namespace=namespace,
        ca_cert=ca_cert,
        auth_method=method,
        approle_mount=approle_mount,
        token=token,
        role_id=role_id,
        secret_id=secret_id,
        cache_ttl=cache_ttl,
    )
