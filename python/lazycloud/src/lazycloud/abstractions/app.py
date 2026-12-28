from __future__ import annotations

from collections.abc import Callable, Iterable, Mapping
from pathlib import Path
from typing import TYPE_CHECKING, Any, Concatenate, ParamSpec, TypeVar, overload

from lazycloud._shared.app_name import validate_app_name
from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.disks import parse_devbox_disk_size_bytes
from lazycloud._shared.gpu import GpuInput
from lazycloud.abstractions.metadata import HookInput, SchemaInput
from lazycloud.abstractions.options import Autoscaler, RetryPolicy
from lazycloud.agents import Agent
from lazycloud.control import DEPLOY_TIMEOUT_SECONDS, api_session
from lazycloud.exceptions import ProgramError
from lazycloud.programs import PREVIEWED_KINDS, AppFunctions, WorkloadDefinition, deployed_apps

if TYPE_CHECKING:
    from lazycloud.abstractions.database import DatabaseUse
    from lazycloud.abstractions.disk import Disk
    from lazycloud.abstractions.endpoint import Endpoint
    from lazycloud.abstractions.function import Function
    from lazycloud.abstractions.image import Image
    from lazycloud.abstractions.pod import Checkpoint, HealthCheck, Pod
    from lazycloud.abstractions.sandbox import Sandbox
    from lazycloud.abstractions.volume import CloudBucket, Volume
    from lazycloud.abstractions.web import Realtime, Web
    from lazycloud.results import Deployment, DeploymentPlan


RegisteredT = TypeVar(
    "RegisteredT", bound="Function[..., Any] | Endpoint[..., Any] | Web | Realtime | Pod | Sandbox"
)
P = ParamSpec("P")
R = TypeVar("R")

if TYPE_CHECKING:
    OptionsP = ParamSpec("OptionsP")
    SelfT = TypeVar("SelfT")
    FuncT = TypeVar("FuncT")
    T = TypeVar("T")

    def _decorating(
        options: Callable[Concatenate[SelfT, Any, OptionsP], object],
    ) -> Callable[
        [Callable[[SelfT, FuncT], T]], Callable[Concatenate[SelfT, FuncT, OptionsP], T]
    ]: ...

    def _configuring(
        options: Callable[Concatenate[SelfT, Any, OptionsP], object],
    ) -> Callable[[Callable[[SelfT], T]], Callable[Concatenate[SelfT, OptionsP], T]]: ...


class App:
    """What is deployed together under one name: functions, web apps, pods and sandboxes."""

    def __init__(self, name: str, *, workspace: str | None = None) -> None:
        """Name an app with lowercase letters, digits and underscores, such as "billing".

        Everything registered on it acts in `workspace`, by default the one you logged
        in to.

        ```python
        from lazycloud import App

        app = App("shop")


        @app.function(cpu=1, memory="256Mi")
        def total(prices: list[float], tax_rate: float = 0.2) -> float:
            return sum(prices) * (1 + tax_rate)


        if __name__ == "__main__":
            print(total.remote([2.5, 4], tax_rate=0.1))
        ```
        """
        self.name = validate_app_name(name)
        self._workspace = workspace
        self._workloads: dict[tuple[DeploymentKind, str], WorkloadDefinition] = {}

    def function(  # pyright: ignore[reportRedeclaration]
        self,
        func: Callable[P, R] | None = None,
        *,
        name: str | None = None,
        image: Image | None = None,
        env: Mapping[str, str] | None = None,
        secrets: Iterable[str] | None = None,
        volumes: Iterable[Volume | CloudBucket] | None = None,
        databases: Iterable[DatabaseUse] | None = None,
        docker: bool = False,
        metadata: Mapping[str, Any] | None = None,
        cpu: float | None = None,
        cpu_limit: float | None = None,
        memory: str | None = None,
        memory_limit: str | None = None,
        disk: str | None = None,
        gpu: GpuInput = None,
        gpu_count: int = 0,
        timeout: int | None = None,
        concurrency: int | None = None,
        keep_warm: int | None = None,
        max_pending_tasks: int | None = None,
        autoscaler: Autoscaler | None = None,
        callback_url: str | None = None,
        authorized: bool = True,
        in_process: bool = False,
        cron: str | None = None,
        retries: int | None = None,
        retry_delay: float | None = None,
        retry_policy: RetryPolicy | None = None,
        on_start: HookInput | None = None,
        on_stop: HookInput | None = None,
        on_running: HookInput | None = None,
        on_success: HookInput | None = None,
        on_error: HookInput | None = None,
        on_retry: HookInput | None = None,
        on_failure: HookInput | None = None,
        on_finish: HookInput | None = None,
        inputs: SchemaInput = None,
        outputs: SchemaInput = None,
        preemptible: bool = True,
        region: str | None = None,
        availability_zone: str | None = None,
        machine: str | None = None,
    ) -> Function[P, R] | Callable[[Callable[P, R]], Function[P, R]]:
        """Register a Python function to run remotely.

        ```python
        from lazycloud import App

        app = App("reports")


        @app.function(cpu=2, memory="1Gi", retries=2)
        def count_words(text: str) -> int:
            return len(text.split())


        if __name__ == "__main__":
            print(count_words.local("in this process"), count_words.remote("in the cloud"))
            for words in count_words.map(["many at once", "each in its own task"]):
                print(words)
        ```

        Args:
            func: The function, which `@app.function` passes.
            name: What it is deployed as, by default the function's own name.
            image: What the containers run; a small Python image unless set.
            env, secrets: Environment variables, and the names of the workspace secrets
                to add to them.
            volumes: The volumes and buckets to mount.
            databases: The databases, or credentials of them, whose secrets it reads.
            docker: Give each container a Docker daemon of its own.
            metadata: Your own values, kept with the release.
            cpu, memory: What each container is given, such as 2 and "4Gi";
                0.125 and "128Mi" unless set. A CPU is one physical core.
            cpu_limit, memory_limit: What a container may use beyond that when its
                host has it to spare.
            disk: The most a container may write outside its volumes and disks.
            gpu, gpu_count: The GPU models that will do, best first, and how many.
            timeout: The most seconds one call may take; an hour unless set.
            concurrency: How many calls one container serves at once.
            keep_warm: The seconds an idle container waits for another call; 0 stops it at once.
            max_pending_tasks: How many may wait before more are refused.
            autoscaler: How many containers run and when more start.
            callback_url: Where to send what became of each call.
            authorized: Whether a call needs a token of the workspace.
            in_process: Serve those calls in one interpreter rather than one process each,
                so what `on_start` loaded is loaded once. Sharing a GPU needs it; it
                gives up isolation and running Python code in parallel.
            cron: When to run it by itself, as a cron expression.
            retries, retry_delay: How many times a failed call runs again, 3 unless set,
                and the seconds before each.
            retry_policy: The same with a backoff and the kinds of failure to retry.
            on_start: Runs once in each container, before its first call.
            on_stop: Runs once when a container is told to stop, after its running work
                ended and within 2 seconds. A killed container runs none.
            on_running, on_success, on_error, on_retry, on_failure, on_finish: Run around each
                attempt.
            inputs, outputs: Schemas to check and convert by, when the function's own types
                do not say it.
            preemptible: Allow hosts that can be taken away while they run.
            region, availability_zone: Where to run.
            machine: The machine of your own, by its name, to run on.
        """
        options = _options(locals())
        from lazycloud.abstractions.function import Function

        def decorate(target: Callable[P, R]) -> Function[P, R]:
            named: dict[str, Any] = {"name": target.__name__, **options}
            return self._register(Function(_func=target, **self._owner, **named))

        return decorate if func is None else decorate(func)

    def endpoint(  # pyright: ignore[reportRedeclaration]
        self,
        func: Callable[P, R] | None = None,
        *,
        name: str | None = None,
        route: str | None = None,
        methods: Iterable[str] | None = None,
        domain: str | None = None,
        workers: int | None = None,
        checkpoint: bool = False,
        image: Image | None = None,
        env: Mapping[str, str] | None = None,
        secrets: Iterable[str] | None = None,
        volumes: Iterable[Volume | CloudBucket] | None = None,
        databases: Iterable[DatabaseUse] | None = None,
        docker: bool = False,
        metadata: Mapping[str, Any] | None = None,
        cpu: float | None = None,
        cpu_limit: float | None = None,
        memory: str | None = None,
        memory_limit: str | None = None,
        disk: str | None = None,
        gpu: GpuInput = None,
        gpu_count: int = 0,
        timeout: int | None = None,
        concurrency: int | None = None,
        keep_warm: int | None = None,
        max_pending_tasks: int | None = None,
        autoscaler: Autoscaler | None = None,
        callback_url: str | None = None,
        authorized: bool = True,
        retries: int | None = None,
        retry_delay: float | None = None,
        retry_policy: RetryPolicy | None = None,
        on_start: HookInput | None = None,
        on_stop: HookInput | None = None,
        inputs: SchemaInput = None,
        outputs: SchemaInput = None,
        preemptible: bool = True,
        region: str | None = None,
        availability_zone: str | None = None,
        machine: str | None = None,
    ) -> Endpoint[P, R] | Callable[[Callable[P, R]], Endpoint[P, R]]:
        """Register a Python function to answer HTTP requests.

        ```python
        from lazycloud import App

        app = App("orders")


        @app.endpoint(route="/orders", methods=["POST"])
        def create_order(item: str, quantity: int) -> dict[str, str | int]:
            return {"item": item, "quantity": quantity}


        if __name__ == "__main__":
            response = create_order.request("tea", quantity=2)
            print(response.status_code, response.json())
        ```

        Args:
            func: The function, which `@app.endpoint` passes.
            name: What it is deployed as, by default the function's own name.
            route: The path it answers; `/` unless set.
            methods: The HTTP methods it answers; GET and POST unless set.
            domain: A domain of your own to answer on.
            workers: The processes in each container.
            checkpoint: Start containers from the memory of one that is ready. A deploy
                that also sets `docker` is refused.
            image: What the containers run; a small Python image unless set.
            env, secrets: Environment variables, and the names of the workspace secrets
                to add to them.
            volumes: The volumes and buckets to mount.
            databases: The databases, or credentials of them, whose secrets it reads.
            docker: Give each container a Docker daemon of its own.
            metadata: Your own values, kept with the release.
            cpu, memory: What each container is given, such as 2 and "4Gi";
                0.125 and "128Mi" unless set. A CPU is one physical core.
            cpu_limit, memory_limit: What a container may use beyond that when its
                host has it to spare.
            disk: The most a container may write outside its volumes and disks.
            gpu, gpu_count: The GPU models that will do, best first, and how many.
            timeout: The most seconds one request may take; 120 unless set, and at most 120.
            concurrency: How many requests each worker serves at once.
            keep_warm: The seconds an idle container waits for another request; 180 unless set.
            max_pending_tasks: How many may wait before more are refused.
            autoscaler: How many containers run and when more start.
            callback_url: Where to send what became of each request.
            authorized: Whether a request needs a token of the workspace.
            retries, retry_delay: How many times a failed request runs again, and the
                seconds before each.
            retry_policy: The same with a backoff and the kinds of failure to retry.
            on_start: Runs once in each container, before its first call.
            on_stop: Runs once when a container is told to stop, after its running work
                ended and within 2 seconds. A killed container runs none.
            inputs, outputs: Schemas to check and convert by, when the function's own types
                do not say it.
            preemptible: Allow hosts that can be taken away while they run.
            region, availability_zone: Where to run.
            machine: The machine of your own, by its name, to run on.
        """
        options = _options(locals())
        from lazycloud.abstractions.endpoint import Endpoint

        def decorate(target: Callable[P, R]) -> Endpoint[P, R]:
            named: dict[str, Any] = {"name": target.__name__, **options}
            return self._register(Endpoint(_func=target, **self._owner, **named))

        return decorate if func is None else decorate(func)

    if TYPE_CHECKING:
        _function = function
        _endpoint = endpoint

        @overload
        @_decorating(_function)
        def function(self, func: Callable[P, R], /) -> Function[P, R]: ...
        @overload
        @_configuring(_function)
        def function(self) -> Callable[[Callable[P, R]], Function[P, R]]: ...
        def function(self, *args: Any, **kwargs: Any) -> Any: ...

        @overload
        @_decorating(_endpoint)
        def endpoint(self, func: Callable[P, R], /) -> Endpoint[P, R]: ...
        @overload
        @_configuring(_endpoint)
        def endpoint(self) -> Callable[[Callable[P, R]], Endpoint[P, R]]: ...
        def endpoint(self, *args: Any, **kwargs: Any) -> Any: ...

    def web(
        self,
        name: str,
        *,
        domain: str | None = None,
        workers: int | None = None,
        checkpoint: bool = False,
        image: Image | None = None,
        env: Mapping[str, str] | None = None,
        secrets: Iterable[str] | None = None,
        volumes: Iterable[Volume | CloudBucket] | None = None,
        databases: Iterable[DatabaseUse] | None = None,
        docker: bool = False,
        metadata: Mapping[str, Any] | None = None,
        cpu: float | None = None,
        cpu_limit: float | None = None,
        memory: str | None = None,
        memory_limit: str | None = None,
        disk: str | None = None,
        gpu: GpuInput = None,
        gpu_count: int = 0,
        timeout: int | None = None,
        concurrency: int | None = None,
        keep_warm: int | None = None,
        max_pending_tasks: int | None = None,
        autoscaler: Autoscaler | None = None,
        callback_url: str | None = None,
        authorized: bool = True,
        on_start: HookInput | None = None,
        on_stop: HookInput | None = None,
        preemptible: bool = True,
        region: str | None = None,
        availability_zone: str | None = None,
        machine: str | None = None,
    ) -> Callable[[Callable[..., Any]], Web]:
        """Register a web app: an ASGI application such as FastAPI, or a function returning one.

        A function that takes one argument gets a `RealtimeContext`.

        ```python
        from fastapi import FastAPI
        from lazycloud import App, Image

        app = App("site")
        api = FastAPI()


        @api.get("/health", status_code=204)
        def health() -> None: ...


        site = app.web(
            "site", image=Image(python_packages=["fastapi"]), concurrency=16, authorized=False
        )(api)

        if __name__ == "__main__":
            print(site.request(method="GET", path="/health").status_code)
        ```

        Args:
            name: What it is deployed as.
            domain: A domain of your own to answer on.
            workers: The processes in each container.
            checkpoint: Start containers from the memory of one that is ready. A deploy
                that also sets `docker` is refused.
            image: What the containers run; a small Python image unless set.
            env, secrets: Environment variables, and the names of the workspace secrets
                to add to them.
            volumes: The volumes and buckets to mount.
            databases: The databases, or credentials of them, whose secrets it reads.
            docker: Give each container a Docker daemon of its own.
            metadata: Your own values, kept with the release.
            cpu, memory: What each container is given, such as 2 and "4Gi";
                0.125 and "128Mi" unless set. A CPU is one physical core.
            cpu_limit, memory_limit: What a container may use beyond that when its
                host has it to spare.
            disk: The most a container may write outside its volumes and disks.
            gpu, gpu_count: The GPU models that will do, best first, and how many.
            timeout: The most seconds one request may take; 120 unless set, and at most 120.
            concurrency: How many requests each worker serves at once.
            keep_warm: The seconds an idle container waits for another request; 180 unless set.
            max_pending_tasks: How many may wait before more are refused.
            autoscaler: How many containers run and when more start.
            callback_url: Where to send what became of each request.
            authorized: Whether a request needs a token of the workspace.
            on_start: Runs once in each container, before its first call.
            on_stop: Runs once when a container is told to stop, after its running work
                ended and within 2 seconds. A killed container runs none.
            preemptible: Allow hosts that can be taken away while they run.
            region, availability_zone: Where to run.
            machine: The machine of your own, by its name, to run on.
        """
        options = _options(locals())
        from lazycloud.abstractions.web import Web

        def decorate(target: Callable[..., Any]) -> Web:
            return self._register(Web(_func=target, **self._owner, **options))

        return decorate

    def realtime(
        self,
        name: str,
        *,
        domain: str | None = None,
        workers: int | None = None,
        checkpoint: bool = False,
        image: Image | None = None,
        env: Mapping[str, str] | None = None,
        secrets: Iterable[str] | None = None,
        volumes: Iterable[Volume | CloudBucket] | None = None,
        databases: Iterable[DatabaseUse] | None = None,
        docker: bool = False,
        metadata: Mapping[str, Any] | None = None,
        cpu: float | None = None,
        cpu_limit: float | None = None,
        memory: str | None = None,
        memory_limit: str | None = None,
        disk: str | None = None,
        gpu: GpuInput = None,
        gpu_count: int = 0,
        timeout: int | None = None,
        concurrency: int | None = None,
        keep_warm: int | None = None,
        max_pending_tasks: int | None = None,
        autoscaler: Autoscaler | None = None,
        callback_url: str | None = None,
        authorized: bool = True,
        on_start: HookInput | None = None,
        on_stop: HookInput | None = None,
        preemptible: bool = True,
        region: str | None = None,
        availability_zone: str | None = None,
        machine: str | None = None,
    ) -> Callable[[Callable[..., Any]], Realtime]:
        """Register a function to answer the messages of WebSocket connections.

        ```python
        from collections.abc import Iterator

        from lazycloud import App

        app = App("chat")


        @app.realtime("talk")
        def talk(message: str) -> Iterator[str]:
            yield from message.split()  # each word is sent as its own message
        ```

        Args:
            name: What it is deployed as.
            domain: A domain of your own to answer on.
            workers: The processes in each container.
            checkpoint: Start containers from the memory of one that is ready. A deploy
                that also sets `docker` is refused.
            image: What the containers run; a small Python image unless set.
            env, secrets: Environment variables, and the names of the workspace secrets
                to add to them.
            volumes: The volumes and buckets to mount.
            databases: The databases, or credentials of them, whose secrets it reads.
            docker: Give each container a Docker daemon of its own.
            metadata: Your own values, kept with the release.
            cpu, memory: What each container is given, such as 2 and "4Gi";
                0.125 and "128Mi" unless set. A CPU is one physical core.
            cpu_limit, memory_limit: What a container may use beyond that when its
                host has it to spare.
            disk: The most a container may write outside its volumes and disks.
            gpu, gpu_count: The GPU models that will do, best first, and how many.
            timeout: The most seconds one request may take; 120 unless set, and at most 120.
            concurrency: How many connections each worker holds open at once.
            keep_warm: The seconds an idle container waits for another request; 180 unless set.
            max_pending_tasks: How many may wait before more are refused.
            autoscaler: How many containers run and when more start.
            callback_url: Where to send what became of each request.
            authorized: Whether a request needs a token of the workspace.
            on_start: Runs once in each container, before its first call.
            on_stop: Runs once when a container is told to stop, after its running work
                ended and within 2 seconds. A killed container runs none.
            preemptible: Allow hosts that can be taken away while they run.
            region, availability_zone: Where to run.
            machine: The machine of your own, by its name, to run on.
        """
        options = _options(locals())
        from lazycloud.abstractions.web import Realtime

        def decorate(target: Callable[..., Any]) -> Realtime:
            return self._register(Realtime(_func=target, **self._owner, **options))

        return decorate

    def pod(
        self,
        name: str,
        *,
        command: str | Iterable[str] | None = None,
        ports: Mapping[str, int] | None = None,
        keep_warm: int | None = None,
        disks: Iterable[Disk] | None = None,
        authorized: bool = False,
        checkpoint: Checkpoint | None = None,
        health_check: HealthCheck | None = None,
        tcp: bool = False,
        ssh: bool = False,
        image: Image | None = None,
        env: Mapping[str, str] | None = None,
        secrets: Iterable[str] | None = None,
        volumes: Iterable[Volume | CloudBucket] | None = None,
        databases: Iterable[DatabaseUse] | None = None,
        docker: bool = False,
        metadata: Mapping[str, Any] | None = None,
        cpu: float | None = None,
        cpu_limit: float | None = None,
        memory: str | None = None,
        memory_limit: str | None = None,
        disk: str | None = None,
        gpu: GpuInput = None,
        gpu_count: int = 0,
        block_network: bool = False,
        allow_list: Iterable[str] | None = None,
        preemptible: bool = True,
        region: str | None = None,
        availability_zone: str | None = None,
        machine: str | None = None,
    ) -> Pod:
        """Register a container that runs your own command.

        ```python
        from lazycloud import App, Image

        app = App("tools")

        server = app.pod(
            "files",
            image=Image(python_version="3.12"),
            command=["python", "-m", "http.server", "8080"],
            ports={"http": 8080},
        )

        if __name__ == "__main__":
            instance = server.create()
            print(instance.url)
            instance.stop()
        ```

        Args:
            name: What it is deployed as.
            command: The command and its arguments, by default the image's own. One text is
                split into words as a shell would.
            ports: The ports to reach it on, by a name of your own.
            keep_warm: The seconds it stays up without traffic; 600 unless set, and -1 for
                always.
            disks: The disks it keeps across restarts, each at ``/disks/<name>``
                unless it says otherwise. A pod with a disk runs in one container.
            authorized: Whether a request needs a token of the workspace.
            checkpoint: Start containers from the memory of one that is ready. A deploy
                that also sets `docker` is refused.
            health_check: What a container answers before traffic reaches it. Without it a
                port that accepts connections is enough.
            tcp: Reach its ports over TCP rather than HTTP.
            ssh: Serve SSH through ``lazycloud ssh``; an open connection keeps it running.
            image: What the containers run; a small Python image unless set.
            env, secrets: Environment variables, and the names of the workspace secrets
                to add to them.
            volumes: The volumes and buckets to mount.
            databases: The databases, or credentials of them, whose secrets it reads.
            docker: Give each container a Docker daemon of its own.
            metadata: Your own values, kept with the release.
            cpu, memory: What each container is given, such as 2 and "4Gi";
                1 and "128Mi" unless set. A CPU is one physical core.
            cpu_limit, memory_limit: What a container may use beyond that when its
                host has it to spare.
            disk: The most a container may write outside its volumes and disks.
            gpu, gpu_count: The GPU models that will do, best first, and how many.
            block_network, allow_list: Refuse outgoing connections, all of them or all but
                those to these CIDR ranges.
            preemptible: Allow hosts that can be taken away while they run.
            region, availability_zone: Where to run.
            machine: The machine of your own, by its name, to run on.
        """
        options = _options(locals())
        from lazycloud.abstractions.pod import Pod

        return self._register(Pod(**self._owner, **options))

    def devbox(
        self,
        name: str,
        *,
        root_disk: str,
        memory: str,
        memory_limit: str | None = None,
        cpu: float | None = None,
        cpu_limit: float | None = None,
        gpu: GpuInput = None,
        gpu_count: int = 0,
        agents: Iterable[Agent | str] = tuple(Agent),
        command: str | Iterable[str] | None = None,
        ports: Mapping[str, int] | None = None,
        keep_warm: int | None = None,
        disks: Iterable[Disk] | None = None,
        image: Image | None = None,
        env: Mapping[str, str] | None = None,
        secrets: Iterable[str] | None = None,
        volumes: Iterable[Volume | CloudBucket] | None = None,
        databases: Iterable[DatabaseUse] | None = None,
        docker: bool = False,
        metadata: Mapping[str, Any] | None = None,
        preemptible: bool = False,
        region: str | None = None,
        availability_zone: str | None = None,
        machine: str | None = None,
    ) -> Pod:
        """Register a devbox: a pod you reach over SSH whose root is a disk.

        What is written to it outlasts a stop, a redeploy and a move to another host.
        ``lazycloud ssh <name>`` connects, and an open connection keeps it running.

        ```python
        from lazycloud import App

        app = App("dev")

        # Once deployed, `lazycloud ssh box` opens a shell in it.
        box = app.devbox("box", root_disk="100Gi", cpu=4, memory="16Gi", keep_warm=3600)
        ```

        Args:
            name: What it is deployed as, and the name of its root disk.
            root_disk: The size of that disk, such as "100Gi": at least "10Gi", and room
                for the unpacked image. You pay for what is stored, not for the size.
            cpu, memory: What the container is given, such as 2 and "4Gi"; 1 CPU unless
                set. A CPU is one physical core.
            cpu_limit, memory_limit: What the container may use beyond that when its host
                has it to spare.
            gpu, gpu_count: The GPU models that will do, best first, and how many.
            agents: The coding agents to install, by default all of them. They need a
                Debian or Ubuntu image. Each build installs their latest releases.
            command: The command to run, by default one that only keeps it running. One text
                is split into words as a shell would.
            ports: The ports to reach it on, by a name of your own.
            keep_warm: The seconds it stays up without a connection; 1800 unless set.
            disks: More disks, each at ``/disks/<name>`` unless it says otherwise.
            image: What the containers run; a small Debian without Python unless set.
            env, secrets: Environment variables, and the names of the workspace secrets
                to add to them.
            volumes: The volumes and buckets to mount.
            databases: The databases, or credentials of them, whose secrets it reads.
            docker: Give each container a Docker daemon of its own.
            metadata: Your own values, kept with the release.
            preemptible: Allow hosts that can be taken away while they run.
            region, availability_zone: Where to run.
            machine: The machine of your own, by its name, to run on.
        """
        options = _options(locals())
        from lazycloud.abstractions.image import Image
        from lazycloud.abstractions.pod import Pod

        del options["root_disk"], options["agents"]
        chosen = tuple(dict.fromkeys(Agent(agent) for agent in agents))
        base = Image._without_python() if image is None else image
        options["image"] = base._with_agents(chosen)
        return self._register(
            Pod(
                **self._owner,
                **options,
                _devbox=True,
                _root_disk_bytes=parse_devbox_disk_size_bytes(root_disk),
            )
        )

    def sandbox(
        self,
        name: str,
        *,
        command: str | Iterable[str] | None = None,
        ports: Iterable[int] | None = None,
        keep_warm: int | None = None,
        authorized: bool = False,
        sync_local_dir: bool = False,
        ready_timeout: float | None = None,
        image: Image | None = None,
        env: Mapping[str, str] | None = None,
        secrets: Iterable[str] | None = None,
        volumes: Iterable[Volume | CloudBucket] | None = None,
        databases: Iterable[DatabaseUse] | None = None,
        docker: bool = False,
        metadata: Mapping[str, Any] | None = None,
        cpu: float | None = None,
        cpu_limit: float | None = None,
        memory: str | None = None,
        memory_limit: str | None = None,
        disk: str | None = None,
        gpu: GpuInput = None,
        gpu_count: int = 0,
        block_network: bool = False,
        allow_list: Iterable[str] | None = None,
        preemptible: bool = True,
        region: str | None = None,
        availability_zone: str | None = None,
        machine: str | None = None,
    ) -> Sandbox:
        """Register a sandbox: containers you start, and run commands in, one by one.

        ```python
        from lazycloud import App, Image

        app = App("agents")

        sandbox = app.sandbox("worker", image=Image(python_version="3.12"))

        if __name__ == "__main__":
            instance = sandbox.create()
            try:
                instance.files.write("/workspace/hello.py", b"print('hello')")
                result = instance.run(["python", "hello.py"])
                print(result.exit_code, result.stdout)
            finally:
                instance.stop()
        ```

        Args:
            name: What its containers are listed as.
            command: The command each runs, by default one that only keeps it running. One
                text is split into words as a shell would.
            ports: The ports each exposes.
            keep_warm: The seconds each stays up without use; 600 unless set, and -1 for
                always.
            authorized: Whether a request to its ports needs a token of the workspace.
            sync_local_dir: Copy the current folder into /workspace, which is empty without it.
            ready_timeout: The seconds `create` waits for one to be ready; 120 unless set.
            image: What the containers run; a small Python image unless set.
            env, secrets: Environment variables, and the names of the workspace secrets
                to add to them.
            volumes: The volumes and buckets to mount.
            databases: The databases, or credentials of them, whose secrets it reads.
            docker: Give each container a Docker daemon of its own.
            metadata: Your own values, kept with the release.
            cpu, memory: What each container is given, such as 2 and "4Gi";
                0.125 and "128Mi" unless set. A CPU is one physical core.
            cpu_limit, memory_limit: What a container may use beyond that when its
                host has it to spare.
            disk: The most a container may write outside its volumes and disks.
            gpu, gpu_count: The GPU models that will do, best first, and how many.
            block_network, allow_list: Refuse outgoing connections, all of them or all but
                those to these CIDR ranges.
            preemptible: Allow hosts that can be taken away while they run.
            region, availability_zone: Where to run.
            machine: The machine of your own, by its name, to run on.
        """
        options = _options(locals())
        from lazycloud.abstractions.sandbox import Sandbox

        return self._register(Sandbox(**self._owner, **options))

    def deploy(self, *, source_root: str | Path | None = None, prune: bool = False) -> Deployment:
        """Build and deploy everything registered on the app, sandboxes excepted.

        `source_root` is the folder the code is in, by default the current one. `prune`
        deletes the app's deployed workloads that are no longer registered.
        """
        from lazycloud.session.deployment import deploy_functions
        from lazycloud.terminal import sdk_terminal

        client, workspace = api_session(self._workspace, timeout_seconds=DEPLOY_TIMEOUT_SECONDS)
        return deploy_functions(
            [self._deployed(prune=prune)],
            client=client,
            workspace=workspace,
            source_root=source_root,
            terminal=sdk_terminal(),
        )[0]

    def plan(self, *, source_root: str | Path | None = None, prune: bool = False) -> DeploymentPlan:
        """What `deploy` would add, redeploy, keep or delete, without changing anything."""
        from lazycloud.session.deployment import plan_app

        client, workspace = api_session(self._workspace)
        return plan_app(
            self._deployed(prune=prune),
            client=client,
            workspace=workspace,
            source_root=source_root,
        )

    def serve(self, *, timeout: int = 0, sync_dir: str | None = None) -> None:
        """Run a preview of the app's only function, endpoint or web app until Ctrl+C.

        With several, call `serve` on one of them. It stops after `timeout` seconds,
        unless that is 0. `sync_dir` is the folder it follows, by default the current one.
        """
        from lazycloud.abstractions.serve import serve_workload
        from lazycloud.terminal import sdk_terminal

        served = [item for item in self._workloads.values() if item.kind in PREVIEWED_KINDS]
        if len(served) != 1:
            names = ", ".join(item.resource_name for item in served) or "none"
            raise ProgramError(
                f"app {self.name} has {len(served)} workloads to preview, not one: {names}",
                hint="Call serve on one of its functions, endpoints or web apps.",
            )
        serve_workload(
            served[0],
            timeout=timeout,
            sync_dir=sync_dir,
            workspace=self._workspace,
            terminal=sdk_terminal(),
        )

    @property
    def _owner(self) -> dict[str, Any]:
        return {"_app": self.name, "_workspace": self._workspace}

    def _functions(self) -> AppFunctions:
        return AppFunctions(self.name, tuple(self._workloads.values()), workspace=self._workspace)

    def _deployed(self, *, prune: bool) -> AppFunctions:
        return deployed_apps([self._functions()], prune=prune)[0]

    def _register(self, workload: RegisteredT) -> RegisteredT:
        definition = workload._definition
        key = (definition.kind, definition.resource_name)
        if key in self._workloads:
            raise ProgramError(f"app {self.name} defines {key[0].value} {key[1]} twice")
        self._workloads[key] = definition
        return workload


def _options(values: Mapping[str, Any]) -> dict[str, Any]:
    return {
        name: value
        for name, value in values.items()
        if value is not None and name not in {"self", "func"}
    }


__all__ = ["App"]
