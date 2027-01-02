"""Error codes and the label filter."""

import asyncio

import httpx
import pytest
import respx

from guino import Guino, GuinoError, NotFoundError

URL = "http://guino.test"
SANDBOX = {"id": "a", "image": "x", "status": "running", "labels": {"app": "web"}}


@respx.mock
def test_error_carries_status_code_and_output():
    respx.get(f"{URL}/api/v1/sandboxes/a").mock(
        return_value=httpx.Response(
            408,
            json={"error": "timed out", "code": "exec_timeout", "stdout": "half", "stderr": "warn"},
        )
    )
    respx.get(f"{URL}/api/v1/sandboxes/b").mock(
        return_value=httpx.Response(404, json={"error": "sandbox not found", "code": "not_found"})
    )
    client = Guino(URL)
    with pytest.raises(GuinoError) as timed_out:
        client.sandbox.get("a")
    e = timed_out.value
    assert (e.status_code, e.code, e.message) == (408, "exec_timeout", "timed out")
    assert (e.stdout, e.stderr, e.truncated) == ("half", "warn", False)
    with pytest.raises(NotFoundError) as missing:
        client.sandbox.get("b")
    assert missing.value.code == "not_found"


@respx.mock
def test_kill_on_timeout():
    respx.get(f"{URL}/api/v1/sandboxes/a").mock(return_value=httpx.Response(200, json=SANDBOX))
    version = respx.get(f"{URL}/api/v1/version").mock(
        return_value=httpx.Response(200, json={"features": ["exec_kill_on_timeout"]})
    )
    exec_route = respx.post(f"{URL}/api/v1/sandboxes/a/exec").mock(
        return_value=httpx.Response(
            408, json={"error": "timed out", "code": "exec_timeout", "killed": False}
        )
    )
    sandbox = Guino(URL).sandbox.get("a")
    with pytest.raises(GuinoError):
        sandbox.exec(["x"])
    assert version.call_count == 0 and b"kill" not in exec_route.calls.last.request.content
    with pytest.raises(GuinoError) as asked:
        sandbox.exec(["x"], kill_on_timeout=True)
    assert b'"kill_on_timeout":true' in exec_route.calls.last.request.content.replace(b" ", b"")
    assert asked.value.killed is False
    version.mock(return_value=httpx.Response(200, json={"features": []}))
    with pytest.raises(GuinoError, match="exec_kill_on_timeout"):
        asyncio.run(Guino(URL).sandbox.get("a").aexec(["x"], kill_on_timeout=True))


@respx.mock
def test_list_by_label():
    respx.get(f"{URL}/api/v1/version").mock(
        return_value=httpx.Response(200, json={"features": ["label_filter"]})
    )
    route = respx.get(url__startswith=f"{URL}/api/v1/sandboxes").mock(
        return_value=httpx.Response(200, json=[SANDBOX])
    )
    client = Guino(URL)
    assert client.sandbox.list(labels={"app": "web", "q": "a&b"})[0].info.labels == {"app": "web"}
    asyncio.run(client.sandbox.alist(labels={"app": "web"}))
    client.sandbox.list()
    assert [c.request.url.params.get_list("label") for c in route.calls] == [
        ["app=web", "q=a&b"],
        ["app=web"],
        [],
    ]


@respx.mock
def test_list_by_label_refuses_an_older_server():
    respx.get(f"{URL}/api/v1/version").mock(
        return_value=httpx.Response(200, json={"features": ["labels"]})
    )
    with pytest.raises(GuinoError, match="label_filter"):
        Guino(URL).sandbox.list(labels={"app": "web"})
