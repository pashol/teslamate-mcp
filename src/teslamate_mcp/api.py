import asyncio
import json
import re

import httpx
import ijson
from ijson.common import ObjectBuilder

from .config import Settings


class APIError(Exception):
    """Safe error message suitable for MCP clients."""


_READ_ROUTES = re.compile(
    r"/api/?|/api/(?:healthz|readyz|ping)|/api/v1/?|/api/v1/globalsettings"
    r"|/api/v1/cars(?:/[1-9][0-9]*(?:/(?:status|battery-health|updates"
    r"|charges(?:/(?:current|[1-9][0-9]*))?|drives(?:/[1-9][0-9]*)?))?)?"
)


async def _drive(response: httpx.Response, limit: int, page: int | None, page_size: int | None):
    ceiling = 64 << 20
    if response.headers.get("content-length", "").isdigit() and int(response.headers["content-length"]) > ceiling:
        raise APIError("TeslaMateAPI drive exceeds 64 MiB; use list_drives for summaries")
    explicit = page is not None or page_size is not None
    page, size = page or 1, page_size or 500
    builder = ObjectBuilder()
    details = "data.drive.drive_details"
    total = received = 0
    found = False

    @ijson.coroutine
    def select():
        nonlocal total, found
        keep = True
        remaining = limit
        keys = {"": set(), "data": set(), "data.drive": set()}
        while True:
            prefix, event, value = yield
            if event == "map_key" and prefix in keys:
                if value in keys[prefix] or (not prefix and value == "pagination"):
                    raise ValueError
                keys[prefix].add(value)
            if prefix == details:
                found = True
                if event == "null":
                    builder.event("start_array", None)
                    builder.event("end_array", None)
                    continue
                if event not in ("start_array", "end_array"):
                    raise ValueError
                keep = True
            elif prefix == details + ".item":
                if event == "start_map":
                    keep = total // size == page - 1
                    total += 1
                elif event not in ("map_key", "end_map"):
                    raise ValueError
            if keep:
                # Lower bound on retained JSON; check exact encoded size at the end.
                remaining -= len(value.encode()) + 2 if isinstance(value, str) else 1
                if remaining < 0:
                    raise APIError("TeslaMateAPI drive page too large; reduce page_size")
                builder.event(event, value)

    parser = None
    prefix = bytearray()
    async for chunk in response.aiter_bytes(65536):
        received += len(chunk)
        if received > ceiling:
            raise APIError("TeslaMateAPI drive exceeds 64 MiB; use list_drives for summaries")
        if not explicit and received <= limit:
            prefix.extend(chunk)
            continue
        if parser is None:
            parser = ijson.parse_coro(select(), use_float=True)
            if prefix:
                parser.send(bytes(prefix))
                prefix.clear()
        parser.send(chunk)
    if parser is None:
        return json.loads(prefix)
    parser.close()
    result = builder.value
    if not isinstance(result, dict) or not found and "error" not in result:
        raise ValueError
    result["pagination"] = dict(page=page, page_size=size, total_points=total, has_more=total > page * size)
    if len(json.dumps(result, ensure_ascii=False).encode()) > limit:
        raise APIError("TeslaMateAPI drive page too large; reduce page_size")
    return result


class TeslaMateAPI:
    def __init__(self, settings: Settings, *, transport: httpx.AsyncBaseTransport | None = None):
        self.settings = settings
        self.transport = transport

    async def get(self, path: str, params: dict | None = None, *, page=None, page_size=None) -> dict | list:
        if not _READ_ROUTES.fullmatch(path):
            raise ValueError("Only documented read-only API paths are allowed")
        # Bound memory before HTTPX can expand a compressed response chunk.
        headers = {"Accept-Encoding": "identity"}
        if self.settings.api_token:
            value = self.settings.api_token
            if self.settings.api_token_header.lower() == "authorization":
                value = f"Bearer {value}"
            headers[self.settings.api_token_header] = value
        drive = "/drives/" in path
        timeout = self.settings.timeout_seconds
        if drive:
            timeout = 30 if timeout == 20 else min(timeout, 30)
        try:
            async with asyncio.timeout(timeout):
                async with httpx.AsyncClient(
                    base_url=self.settings.api_url, headers=headers, transport=self.transport,
                    timeout=timeout, follow_redirects=False, trust_env=False,
                ) as client:
                    async with client.stream("GET", path, params=params) as response:
                        if response.status_code != 200:
                            raise APIError(f"TeslaMateAPI returned HTTP {response.status_code}")
                        if response.headers.get("content-encoding", "identity").lower().strip() != "identity":
                            raise APIError("TeslaMateAPI returned a compressed response; uncompressed data is required")
                        try:
                            if drive:
                                result = await _drive(response, self.settings.max_response_bytes, page, page_size)
                            else:
                                body = bytearray()
                                async for chunk in response.aiter_bytes():
                                    if len(body) + len(chunk) > self.settings.max_response_bytes:
                                        raise APIError("TeslaMateAPI response too large; use a narrower date range")
                                    body.extend(chunk)
                                result = json.loads(body)
                        except (ValueError, UnicodeError, ijson.JSONError, OverflowError):
                            raise APIError("TeslaMateAPI returned invalid JSON") from None
                        if not isinstance(result, (dict, list)):
                            raise APIError("TeslaMateAPI returned an unexpected JSON value")
                        if isinstance(result, dict) and "error" in result:
                            if (not path.endswith("/charges/current")
                                    or result.get("error") not in (
                                        "No active charging in progress.", "No current charge found.")):
                                raise APIError("TeslaMateAPI reported an application error")
                        return result
        except (httpx.HTTPError, TimeoutError):
            raise APIError("TeslaMateAPI unavailable or timed out") from None
