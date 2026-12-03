from __future__ import annotations

import json

import pytest

from tests.api_server import ApiRequest, FakeApi, Reply, error_reply, json_reply
from tests.cli import invoke_cli
from tests.records import NOW

ACCOUNT = "123456789012"
ROLE = "arn:aws:iam::123456789012:role/platform-management"
EXTERNAL_ID = "customer-test-external-id-0123456789abcdef"
CREATE_STACK_URL = (
    "https://us-east-2.console.aws.amazon.com/cloudformation/home?region=us-east-2"
    "#/stacks/quickcreate?stackName=lazycloud-connection"
)


pytestmark = pytest.mark.usefixtures("wide_console")


@pytest.fixture(autouse=True)
def opened(monkeypatch: pytest.MonkeyPatch) -> list[str]:
    links: list[str] = []

    def open_link(url: str) -> bool:
        links.append(url)
        return True

    monkeypatch.setattr("lazycloud.cli.resources.webbrowser.open", open_link)
    return links


def _authorization(**extra: object) -> dict[str, object]:
    return {
        "generation": 1,
        "authorization_mode": "managed_stack",
        "phase": "ready",
        "created_at": NOW,
        "updated_at": NOW,
        **extra,
    }


def _connection(phase: str, **extra: object) -> dict[str, object]:
    return {
        "id": "0192f0a0-0000-7000-8000-0000000000c1",
        "account_id": ACCOUNT,
        "phase": phase,
        "revision": 2,
        "hosts_workloads": phase == "ready",
        "can_manage_existing_capacity": phase == "ready",
        "available_actions": [],
        "detail": "",
        "created_at": NOW,
        "updated_at": NOW,
        **extra,
    }


class _Connection:
    def __init__(self, api: FakeApi, current: dict[str, object] | None) -> None:
        self.current = current
        self.upcoming: list[dict[str, object] | None] = []
        api.route("GET", "/v1/aws-connection")(self.get)
        api.route("DELETE", "/v1/aws-connection")(self.delete)

    def get(self, _: ApiRequest) -> Reply:
        if self.upcoming:
            self.current = self.upcoming.pop(0)
        return json_reply({"connection": self.current})

    def delete(self, _: ApiRequest) -> Reply:
        if self.current is None:
            return error_reply("not_found", "no AWS connection", 404)
        self.current = _connection("disconnect_draining", detail="Removing AWS compute.")
        return json_reply({"connection": self.current}, 202)


def test_cloud_connect_opens_the_stack_in_the_aws_console(
    fake_api: FakeApi, opened: list[str]
) -> None:
    @fake_api.route("POST", "/v1/aws-connection")
    def connect(request: ApiRequest) -> Reply:
        body = request.json()
        authorization = (
            {"external_id": EXTERNAL_ID}
            if "role_arn" in body
            else {"console_url": CREATE_STACK_URL}
        )
        return json_reply(
            {
                "connection": _connection("awaiting_authorization"),
                "authorization": authorization,
            },
            201,
        )

    bare = invoke_cli("cloud", "connect")
    assert bare.exit_code != 0
    assert invoke_cli("cloud", "connect", "aws").exit_code != 0
    assert not fake_api.requests

    managed = invoke_cli("cloud", "connect", "aws", "--account-id", ACCOUNT)
    assert managed.exit_code == 0, managed.output
    assert "AWS authorization required" in managed.stdout
    assert CREATE_STACK_URL in managed.stdout
    assert opened == [CREATE_STACK_URL]
    assert fake_api.calls("POST", "/v1/aws-connection")[-1].json() == {"account_id": ACCOUNT}

    as_json = invoke_cli("--json", "cloud", "connect", "aws", "--account-id", ACCOUNT)
    assert json.loads(as_json.stdout)["authorization"]["console_url"] == CREATE_STACK_URL
    assert opened == [CREATE_STACK_URL]

    existing = invoke_cli(
        "--json",
        "cloud",
        "connect",
        "aws",
        "--account-id",
        ACCOUNT,
        "--role-arn",
        ROLE,
    )
    assert existing.exit_code == 0, existing.output
    assert json.loads(existing.stdout)["authorization"]["external_id"] == EXTERNAL_ID
    assert fake_api.calls("POST", "/v1/aws-connection")[-1].json() == {
        "account_id": ACCOUNT,
        "role_arn": ROLE,
    }
    shown = invoke_cli("cloud", "connect", "aws", "--account-id", ACCOUNT, "--role-arn", ROLE)
    assert EXTERNAL_ID in shown.stdout
    assert opened == [CREATE_STACK_URL]


def test_cloud_authorize_opens_the_pending_stack(fake_api: FakeApi, opened: list[str]) -> None:
    connection = _Connection(
        fake_api,
        _connection(
            "awaiting_authorization",
            available_actions=["authorize", "validate", "remove"],
            customer_action={"label": "Create the connection stack", "url": CREATE_STACK_URL},
        ),
    )

    shown = invoke_cli("cloud", "authorize")

    assert shown.exit_code == 0, shown.output
    assert CREATE_STACK_URL in shown.stdout
    assert opened == [CREATE_STACK_URL]

    connection.current = _connection("ready", available_actions=["reconnect", "remove"])
    assert invoke_cli("cloud", "authorize").exit_code != 0
    assert opened == [CREATE_STACK_URL]


def test_cloud_reconnect_cancel_and_retry(fake_api: FakeApi, opened: list[str]) -> None:
    @fake_api.route("POST", "/v1/aws-connection/reconnect")
    def reconnect(request: ApiRequest) -> Reply:
        return json_reply(
            {
                "connection": _connection("reconnect_pending"),
                "authorization": {"console_url": CREATE_STACK_URL},
            }
        )

    fake_api.route("DELETE", "/v1/aws-connection/reconnect")(
        lambda _: json_reply(_connection("ready", detail="Serving workloads."))
    )
    fake_api.route("POST", "/v1/aws-connection/retry")(
        lambda _: json_reply(
            _connection(
                "action_required",
                detail="Automatic AWS cleanup needs attention.",
                customer_action={"url": "https://console.aws.amazon.com/x", "label": "Open AWS"},
            )
        )
    )

    started = invoke_cli("cloud", "reconnect", "--role-arn", ROLE)
    assert started.exit_code == 0, started.output
    assert "Replacement authorization required" in started.stdout
    assert "reconnect pending" in started.stdout
    assert opened == [CREATE_STACK_URL]
    assert fake_api.calls("POST", "/v1/aws-connection/reconnect")[-1].json() == {"role_arn": ROLE}
    invoke_cli("cloud", "reconnect")
    assert fake_api.calls("POST", "/v1/aws-connection/reconnect")[-1].json() == {}

    cancelled = invoke_cli("cloud", "cancel-reconnect")
    assert cancelled.exit_code == 0, cancelled.output
    assert "Reconnect cancelled" in cancelled.stdout
    assert "Serving workloads." in cancelled.stdout

    retried = invoke_cli("cloud", "retry")
    assert retried.exit_code == 0, retried.output
    assert "Cloud action retried" in retried.stdout
    assert "Open AWS" in retried.stdout
    assert "https://console.aws.amazon.com/x" in retried.stdout
    payload = json.loads(invoke_cli("--json", "cloud", "retry").stdout)
    assert payload["phase"] == "action_required"


def test_cloud_validate_reports_failure_after_printing(fake_api: FakeApi) -> None:
    result: list[dict[str, object]] = [
        _connection(
            "degraded",
            detail="Checking AWS authorization.",
            pending_authorization=_authorization(
                phase="degraded",
                error_code="assume_role_denied",
                error_message="The role does not trust the platform.",
            ),
        )
    ]
    fake_api.route("POST", "/v1/aws-connection/validate")(lambda _: json_reply(result[0]))

    failed = invoke_cli("cloud", "validate")
    assert failed.exit_code == 1
    assert "AWS validation failed" in failed.stdout
    assert "assume_role_denied: The role does not trust the platform." in failed.stdout

    as_json = invoke_cli("--json", "cloud", "validate")
    assert as_json.exit_code == 1
    payload = json.loads(as_json.stdout)
    assert payload["pending_authorization"]["error_code"] == "assume_role_denied"

    result[0] = _connection(
        "ready", detail="Serving workloads.", active_authorization=_authorization()
    )
    passed = invoke_cli("cloud", "validate")
    assert passed.exit_code == 0, passed.output
    assert "AWS authorization validated" in passed.stdout
    assert "Serving workloads." in passed.stdout


@pytest.mark.usefixtures("no_sleep")
def test_cloud_status_shows_and_waits_for_a_phase(
    fake_api: FakeApi, monkeypatch: pytest.MonkeyPatch
) -> None:
    connection = _Connection(fake_api, None)

    none = invoke_cli("cloud", "status")
    assert none.exit_code == 0, none.output
    assert "No cloud account is connected." in none.stdout
    assert json.loads(invoke_cli("--json", "cloud", "status").stdout) == {"connection": None}

    connection.current = _connection("validating", detail="Checking AWS authorization.")
    connection.upcoming = [
        _connection("validating", detail="Checking AWS authorization."),
        _connection("validating", detail="Checking AWS authorization."),
        _connection("ready", detail="Serving workloads."),
    ]
    watched = invoke_cli("cloud", "status", "--watch", "--until", "ready", "--interval", "0.2")
    assert watched.exit_code == 0, watched.output
    assert watched.stdout.count("Checking AWS authorization.") == 2
    assert "Serving workloads." in watched.stdout

    assert invoke_cli("cloud", "status", "--until", "ready").exit_code == 2
    assert invoke_cli("cloud", "status", "--watch").exit_code == 2


@pytest.mark.usefixtures("no_sleep")
def test_cloud_disconnect_waits_for_removal(
    fake_api: FakeApi, monkeypatch: pytest.MonkeyPatch, opened: list[str]
) -> None:
    connection = _Connection(fake_api, _connection("ready"))

    started = invoke_cli("--json", "cloud", "disconnect")
    assert started.exit_code == 0, started.output
    assert json.loads(started.stdout)["connection"]["phase"] == "disconnect_draining"

    connection.upcoming = [_connection("ready"), None]
    waited = invoke_cli("cloud", "disconnect", "--wait", "--open")
    assert waited.exit_code == 0, waited.output
    assert "disconnect draining" in waited.stdout
    assert "AWS account removed" in waited.stdout
    assert opened == []

    missing = invoke_cli("cloud", "disconnect")
    assert "does not have an AWS account connection" in str(missing.exception)


@pytest.mark.usefixtures("no_sleep")
def test_cloud_disconnect_that_needs_the_customer_fails_and_opens_the_action(
    fake_api: FakeApi, monkeypatch: pytest.MonkeyPatch, opened: list[str]
) -> None:
    recovery = _connection(
        "action_required",
        detail="The connection stack could not be deleted.",
        available_actions=["retry", "forget"],
        customer_action={
            "url": "https://console.aws.amazon.com/cloudformation/final",
            "label": "Review the stack in AWS",
        },
    )
    connection = _Connection(fake_api, _connection("ready"))
    connection.upcoming = [_connection("ready"), recovery]

    result = invoke_cli("cloud", "disconnect", "--wait", "--open")

    assert result.exit_code == 1, result.output
    assert opened == ["https://console.aws.amazon.com/cloudformation/final"]


def test_cloud_forget_lists_what_stays_in_aws(fake_api: FakeApi) -> None:
    left: list[dict[str, object]] = [
        {
            "kind": "stack",
            "id": "lazycloud-connection",
            "region": "us-east-2",
            "console_url": "https://console.aws.amazon.com/cloudformation/stack",
        },
        {
            "kind": "instance",
            "id": "i-0123456789abcdef0",
            "region": "us-west-2",
            "console_url": "https://console.aws.amazon.com/ec2/instance",
        },
    ]
    fake_api.route("POST", "/v1/aws-connection/forget")(lambda _: json_reply({"left_in_aws": left}))

    unconfirmed = invoke_cli("cloud", "forget")
    assert unconfirmed.exit_code != 0
    assert not fake_api.requests

    forgotten = invoke_cli("cloud", "forget", "--yes")
    assert forgotten.exit_code == 0, forgotten.output
    for value in (
        "lazycloud-connection",
        "us-east-2",
        "https://console.aws.amazon.com/cloudformation/stack",
        "i-0123456789abcdef0",
        "https://console.aws.amazon.com/ec2/instance",
    ):
        assert value in forgotten.stdout
