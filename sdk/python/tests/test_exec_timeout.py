"""A client with the default timeout waits for the end of an exec."""

import asyncio

import httpx
import respx

from guino import Guino
from guino.sandbox import _exec_wait

URL = "http://guino.test"


def test_exec_wait():
    client = httpx.Timeout(120.0)
    assert _exec_wait(client, None).read == 390, "the server allows 300 seconds"
    assert _exec_wait(client, 10).read == 120
    assert _exec_wait(client, 200).read == 290
    assert _exec_wait(client, 900).read == 390
    assert _exec_wait(client, 200).connect == 120
    chosen = httpx.Timeout(10.0)
    assert _exec_wait(chosen, 200) is chosen


@respx.mock
def test_exec_passes_the_wait_on():
    sandbox_json = {
        "id": "a",
        "image": "x",
        "status": "running",
        "created_at": "2026-05-18T00:00:00Z",
    }
    respx.get(f"{URL}/api/v1/sandboxes/a").mock(return_value=httpx.Response(200, json=sandbox_json))
    route = respx.post(f"{URL}/api/v1/sandboxes/a/exec").mock(
        return_value=httpx.Response(
            200, json={"exit_code": 0, "stdout": "", "stderr": "", "truncated": True}
        )
    )
    client = Guino(URL)
    sandbox = client.sandbox.get("a")
    assert sandbox.exec(["x"], timeout=200).truncated
    asyncio.run(sandbox.aexec(["x"], timeout=200))
    assert [c.request.extensions["timeout"]["read"] for c in route.calls] == [290, 290]
