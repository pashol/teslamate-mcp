"""Run with MCP_TEST_IMAGE=<local tag> pytest tests/test_contract.py."""
import json
import os
from pathlib import Path
import subprocess
import time
from urllib.parse import parse_qs, urlsplit

import httpx
import pytest

IMAGE = os.getenv("MCP_TEST_IMAGE")
TOKEN = "test-only-" * 5
MOCK = """
from http.server import HTTPServer, BaseHTTPRequestHandler
import json
from urllib.parse import parse_qs, urlsplit
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        if self.path == '/api/v1/cars/1/drives/901':
            points = [{'speed': 1, 'pad': 'x' * 5000}] * 1000 + [{'speed': 2}]
            self.wfile.write(json.dumps({'data': {'drive': {'drive_details': points}}}).encode())
        elif self.path.endswith('/999'):
            self.wfile.write(b'[' + b' ' * 4194304 + b']')
        elif parse_qs(urlsplit(self.path).query).get('show') == ['500']:
            # Aggregate collectors request show=500 and require a realistic
            # data envelope; raw tools (show=100) use the generic shape below.
            key = 'drives' if urlsplit(self.path).path.endswith('/drives') else 'charges'
            body = {'data': {key: [], 'units': {'unit_of_length': 'km', 'unit_of_temperature': 'C'}}}
            self.wfile.write(json.dumps(body).encode())
        else:
            self.wfile.write(json.dumps(dict(path=self.path, auth=self.headers.get('Authorization'))).encode())
HTTPServer(('127.0.0.1',8080), Handler).serve_forever()
"""


def docker(*args):
    return subprocess.check_output(["docker", *args], text=True).strip()


@pytest.fixture(params=["bearer","google","infomaniak","oidc"],scope="module")
def service(request):
    if not IMAGE:
        pytest.skip("set MCP_TEST_IMAGE for Docker integration")
    options = []
    if request.param != "bearer":
        options.extend(["--tmpfs", "/var/lib/teslamate-mcp:uid=10001,mode=0700"])
        env = {
            "MCP_GOOGLE_CLIENT_ID": "dummy", "MCP_GOOGLE_CLIENT_SECRET": "dummy",
            "MCP_GOOGLE_ALLOWED_EMAILS": "test@example.org",
            "MCP_OAUTH_BASE_URL": "https://test.example.org",
            "MCP_ALLOWED_ORIGINS": "https://test.example.org",
            "MCP_OAUTH_SIGNING_KEY": "s"*40, "MCP_OAUTH_STORAGE_KEY": "A"*43+"=",
            "MCP_OAUTH_STORAGE_DIR": "/var/lib/teslamate-mcp",
        }
        if request.param != "google":
            env["MCP_OAUTH_PROVIDER"] = request.param
            for k in ("CLIENT_ID", "CLIENT_SECRET", "ALLOWED_EMAILS"):
                env["MCP_OIDC_"+k] = env.pop("MCP_GOOGLE_"+k)
            if request.param == "oidc":
                env["MCP_OIDC_ISSUER"] = "https://id.example.org"
        for key, value in env.items():
            options.extend(["-e", f"{key}={value}"])
    mock = docker("run", "-d", "-p", "127.0.0.1::8000", "python:3.13-slim","python","-c",MOCK)
    cid = None
    try:
        cid = docker("run", "-d", "--read-only", *options, "--network", "container:"+mock,
                     "-e", f"MCP_BEARER_TOKEN={TOKEN}", "-e", "TESLAMATE_API_TOKEN=upstream",
                     "-e", "TESLAMATE_API_URL=http://127.0.0.1:8080", IMAGE)
        docker("exec", mock, "python", "-c", """
import socket, time
for _ in range(100):
    try:
        socket.create_connection(("127.0.0.1", 8080), timeout=1).close()
        break
    except OSError:
        time.sleep(.05)
else:
    raise RuntimeError("mock upstream did not start")
""")
        addr = docker("port", mock, "8000/tcp")
        with httpx.Client(base_url="http://" + addr, trust_env=False, headers={
            "Accept": "application/json, text/event-stream", "Authorization": "Bearer " + TOKEN
        }) as client:
            for _ in range(600):
                try:
                    if client.get("/healthz").status_code == 200:
                        break
                except httpx.HTTPError:
                    pass
                time.sleep(.1)
            else:
                pytest.fail(docker("logs", cid))
            yield client, cid
    finally:
        if cid:
            docker("rm", "-f", cid)
        docker("rm","-f",mock)


def rpc(client, method, **params):
    response = client.post("/mcp", json=dict(jsonrpc="2.0", id=1, method=method, params=params))
    response.raise_for_status()
    return response.json()["result"]


def test_runtime(service, request):
    c, cid = service
    assert docker("exec", cid, "id", "-u") == "10001"
    assert docker("exec", cid, "cat", "/proc/1/comm") == "teslamate-mcp"
    docker("exec", cid, "teslamate-mcp", "healthcheck")
    if request.node.callspec.params["service"] != "bearer":
        discovery=c.get("/.well-known/oauth-authorization-server",headers={"Host":"test.example.org","Authorization":""})
        assert discovery.json()["issuer"]=="https://test.example.org"
        assert "resource_metadata" in c.post("/mcp",headers={"Authorization":""}).headers["www-authenticate"]


def test_contract(service):
    c, _ = service
    assert c.post("/mcp", headers={"Origin": "https://bad.invalid"}).status_code == 403
    assert c.post("/mcp", headers={"Authorization": "Bearer invalid"}).status_code == 401
    assert c.post("/mcp", content=b"x" * 65537).status_code == 413
    tools = rpc(c, "tools/list")["tools"]
    expected = json.loads(Path("tools.json").read_text())
    assert len(tools) == len(expected)
    assert {t["name"]: t for t in tools} == {t["name"]: t for t in expected}
    for tool, path in zip(expected[:12], [
        "cars", "cars/1", "cars/1/status", "cars/1/battery-health", "cars/1/charges",
        "cars/1/charges/current", "cars/1/charges/1", "cars/1/drives", "cars/1/drives/1",
        "cars/1/updates", "globalsettings", "",
    ], strict=True):
        args = dict.fromkeys(tool["inputSchema"].get("required", []), 1)
        result = rpc(c, "tools/call", name=tool["name"], arguments=args)
        data = result["structuredContent"]
        assert json.loads(result["content"][0]["text"]) == data
        assert data["auth"] == "Bearer upstream"
        url = urlsplit(data["path"])
        assert url.path == "/api/v1/" + path
        assert parse_qs(url.query) == ({"page": ["1"], "show": ["100"]}
                                        if path.endswith(("charges", "drives")) else {})
    drive = rpc(c, "tools/call", name="get_drive", arguments={
        "car_id": 1, "drive_id": 901, "page": 3, "page_size": 500,
    })
    assert drive["structuredContent"] == json.loads(drive["content"][0]["text"]) == {
        "data": {"drive": {"drive_details": [{"speed": 2}]}},
        "pagination": {"total_points": 1001, "page": 3, "page_size": 500, "has_more": False},
    }
    filtered = rpc(c, "tools/call", name="list_drives", arguments={
        "car_id": 1, "min_distance": 2, "max_distance": 10, "location": "Home",
        "start_date": "2026-01-01T01:00:00+01:00", "page": 2,
    })
    assert parse_qs(urlsplit(filtered["structuredContent"]["path"]).query) == {
        "minDistance": ["2.0"], "maxDistance": ["10.0"], "location": ["Home"],
        "startDate": ["2026-01-01T00:00:00Z"], "page": ["2"], "show": ["100"],
    }
    for args in ({"page_size": 501}, {"page": None}, {"start_date": "2026"}, {"car_id": True}):
        assert rpc(c, "tools/call", name="list_drives", arguments={"car_id": 1, **args})["isError"]
    assert rpc(c, "tools/call", name="get_car", arguments={"car_id": 999})["isError"]
    # Aggregate tools dispatch server-side; the mock upstream carries no
    # data.drives/data.charges, so statistics are empty (not errors) and
    # cost-per-distance errors on zero distance rather than fabricating a value.
    driving = rpc(c, "tools/call", name="get_driving_statistics", arguments={"car_id": 1})
    assert not driving.get("isError") and driving["structuredContent"]["totals"]["drives"] == 0
    charging = rpc(c, "tools/call", name="get_charging_statistics", arguments={"car_id": 1})
    assert not charging.get("isError") and charging["structuredContent"]["totals"]["charges"] == 0
    assert rpc(c, "tools/call", name="get_driving_statistics", arguments={"car_id": 1, "group_by": "quarter"})["isError"]
    assert rpc(c, "tools/call", name="get_cost_per_distance", arguments={"car_id": 1})["isError"]
