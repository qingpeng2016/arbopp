#!/usr/bin/env python3
"""Strategy hot-path latency from the host (Poly CLOB/WS + FB quote). Stdlib + optional websocket-client."""
from __future__ import annotations

import json
import os
import re
import socket
import ssl
import statistics
import subprocess
import sys
import time
import urllib.error
import urllib.request
from typing import Any

POLY_TOKEN_ID = os.environ.get(
    "POLY_TOKEN_ID",
    "32338220190071351435772801779725302244575775216413325951443816017994629993401",
)
CLOB = "https://clob.polymarket.com"
POLY_WS = "wss://ws-subscriptions-clob.polymarket.com/ws/market"
FB_TOKEN_URL = "https://sptvapi.gaip.chk01.net/splive/app/getProdFbToken"
N_COLD = int(os.environ.get("N_COLD", "20"))
N_HOT = int(os.environ.get("N_HOT", "50"))
N_WS_MSG = int(os.environ.get("N_WS_MSG", "15"))
WS_WAIT_SEC = int(os.environ.get("WS_WAIT_SEC", "45"))


def pct(xs: list[float], q: float) -> float:
    if not xs:
        return float("nan")
    xs = sorted(xs)
    i = max(0, min(len(xs) - 1, int((q / 100) * len(xs) + 0.999) - 1))
    return xs[i]


def fmt_pair(xs: list[float]) -> str:
    if not xs:
        return "—"
    return f"{pct(xs, 50):.0f} / {pct(xs, 95):.0f}"


def curl_appconnect(url: str) -> float | None:
    try:
        out = subprocess.check_output(
            [
                "curl",
                "-sS",
                "-o",
                "/dev/null",
                "-w",
                "%{time_appconnect}",
                "--max-time",
                "12",
                url,
            ],
            stderr=subprocess.DEVNULL,
            text=True,
        ).strip()
        v = float(out) * 1000
        return v if v > 0 else None
    except (subprocess.CalledProcessError, ValueError):
        return None


def fb_session() -> tuple[str, str, str]:
    raw = urllib.request.urlopen(FB_TOKEN_URL, timeout=15).read()
    d = json.loads(raw)
    dd = d.get("data") if isinstance(d.get("data"), dict) else d
    t = (dd.get("token") or "").strip()
    u = dd.get("fbLaunchUrl") or ""
    m = re.search(r"[?&]token=([^&]+)", u)
    if not t and m:
        t = m.group(1)
    api = ((dd.get("serverInfo") or {}).get("apiServerAddress") or "https://a.8iz3.com").rstrip("/")
    body = json.dumps(
        {
            "languageType": "ENG",
            "oddsType": 1,
            "sportId": 1,
            "type": 3,
            "current": 1,
            "size": 5,
        }
    ).encode()
    req = urllib.request.Request(
        api + "/v1/match/getList",
        data=body,
        headers={"Authorization": t, "Content-Type": "application/json"},
        method="POST",
    )
    resp = json.loads(urllib.request.urlopen(req, timeout=20).read())
    recs = (resp.get("data") or {}).get("records") or []
    mid = str(recs[0]["id"]) if recs else ""
    return api, t, mid


def fb_post_ms(api: str, token: str, path: str, payload: dict, conn: Any | None) -> tuple[float | None, Any]:
    body = json.dumps(payload).encode()
    t0 = time.perf_counter()
    try:
        if conn is None:
            req = urllib.request.Request(
                api + path,
                data=body,
                headers={"Authorization": token, "Content-Type": "application/json"},
                method="POST",
            )
            with urllib.request.urlopen(req, timeout=25) as r:
                r.read()
        else:
            conn.request(
                "POST",
                path,
                body=body,
                headers={
                    "Authorization": token,
                    "Content-Type": "application/json",
                    "Connection": "keep-alive",
                },
            )
            resp = conn.getresponse()
            resp.read()
    except (urllib.error.URLError, OSError, TimeoutError):
        return None, conn
    return (time.perf_counter() - t0) * 1000, conn


def poly_book_hot(times: int) -> list[float]:
    import http.client

    host = "clob.polymarket.com"
    path = f"/book?token_id={POLY_TOKEN_ID}"
    ctx = ssl.create_default_context()
    out: list[float] = []
    conn = http.client.HTTPSConnection(host, context=ctx, timeout=15)
    try:
        conn.connect()
        for _ in range(times):
            t0 = time.perf_counter()
            conn.request("GET", path, headers={"Connection": "keep-alive"})
            resp = conn.getresponse()
            resp.read()
            out.append((time.perf_counter() - t0) * 1000)
    finally:
        conn.close()
    return out


def _ws_connect(host: str, path: str) -> ssl.SSLSocket:
    import base64
    import struct

    ctx = ssl.create_default_context()
    raw = socket.create_connection((host, 443), timeout=15)
    ss = ctx.wrap_socket(raw, server_hostname=host)
    key = base64.b64encode(os.urandom(16)).decode()
    req = (
        f"GET {path} HTTP/1.1\r\nHost: {host}\r\nUpgrade: websocket\r\n"
        f"Connection: Upgrade\r\nSec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n\r\n"
    )
    ss.send(req.encode())
    buf = b""
    while b"\r\n\r\n" not in buf:
        chunk = ss.recv(4096)
        if not chunk:
            raise OSError("ws handshake eof")
        buf += chunk
    status = buf.split(b"\r\n", 1)[0]
    if b"101" not in status:
        raise OSError(f"ws handshake {status!r}")
    return ss


def _ws_send_text(ss: ssl.SSLSocket, text: str) -> None:
    import struct

    data = text.encode()
    frame = bytearray([0x81])
    ln = len(data)
    if ln < 126:
        frame.append(ln)
    elif ln < 65536:
        frame.append(126)
        frame.extend(struct.pack(">H", ln))
    else:
        frame.append(127)
        frame.extend(struct.pack(">Q", ln))
    frame.extend(data)
    ss.send(frame)


def _ws_recv_frame(ss: ssl.SSLSocket) -> bytes | None:
    import struct

    hdr = ss.recv(2)
    if len(hdr) < 2:
        return None
    length = hdr[1] & 0x7F
    if length == 126:
        length = struct.unpack(">H", ss.recv(2))[0]
    elif length == 127:
        length = struct.unpack(">Q", ss.recv(8))[0]
    if hdr[1] & 0x80:
        ss.recv(4)
    payload = b""
    while len(payload) < length:
        chunk = ss.recv(length - len(payload))
        if not chunk:
            break
        payload += chunk
    return payload


def ws_message_gaps() -> dict[str, Any]:
    host = "ws-subscriptions-clob.polymarket.com"
    path = "/ws/market"
    gaps: list[float] = []
    first_msg_ms: float | None = None
    t_connect0 = time.perf_counter()
    ss = _ws_connect(host, path)
    handshake_ms = (time.perf_counter() - t_connect0) * 1000
    sub = json.dumps(
        {
            "assets_ids": [POLY_TOKEN_ID],
            "type": "market",
            "custom_feature_enabled": True,
        }
    )
    _ws_send_text(ss, sub)
    ss.settimeout(2.0)
    deadline = time.perf_counter() + WS_WAIT_SEC
    last = time.perf_counter()
    while time.perf_counter() < deadline and len(gaps) < N_WS_MSG:
        try:
            payload = _ws_recv_frame(ss)
        except (TimeoutError, socket.timeout, OSError):
            continue
        if not payload:
            break
        if payload in (b"PONG", b"PING") or payload.decode("utf-8", "ignore").upper() == "PONG":
            continue
        now = time.perf_counter()
        if first_msg_ms is None:
            first_msg_ms = (now - t_connect0) * 1000
        gaps.append((now - last) * 1000)
        last = now
    ss.close()
    return {
        "handshake_ms": handshake_ms,
        "first_msg_ms": first_msg_ms,
        "gap_ms": gaps[1:] if len(gaps) > 1 else gaps,
        "n_msgs": len(gaps),
    }


def main() -> None:
    egress = "?"
    try:
        egress = urllib.request.urlopen("https://api.ipify.org", timeout=5).read().decode().strip()
    except Exception:
        pass
    print(f"host_egress={egress}")
    print(f"poly_token_id={POLY_TOKEN_ID[:20]}...")

    # --- Poly TLS cold ---
    clob_tls = [curl_appconnect(CLOB + "/time") for _ in range(N_COLD)]
    clob_tls = [x for x in clob_tls if x is not None]
    print(f"poly_clob_tls_cold_ms|{len(clob_tls)}/{N_COLD}|{fmt_pair(clob_tls)}")

    # --- Poly CLOB /book keep-alive ---
    book = poly_book_hot(N_HOT)
    print(f"poly_clob_book_hot_ms|{len(book)}/{N_HOT}|{fmt_pair(book)}")

    # --- Poly WS ---
    try:
        ws = ws_message_gaps()
        print(f"poly_ws_handshake_ms|1/1|{ws['handshake_ms']:.0f}")
        fm = ws["first_msg_ms"]
        print(f"poly_ws_first_msg_ms|1/1|{fm:.0f}" if fm else "poly_ws_first_msg_ms|0/1|—")
        print(f"poly_ws_inter_msg_ms|{ws['n_msgs']}/{N_WS_MSG}|{fmt_pair(ws['gap_ms'])}")
    except Exception as e:
        print(f"poly_ws_error|{e}")

    # --- FB session ---
    api, token, mid = fb_session()
    print(f"fb_api={api} fb_match_id={mid or 'na'}")
    fb_tls = [curl_appconnect(api + "/") for _ in range(N_COLD)]
    fb_tls = [x for x in fb_tls if x is not None]
    print(f"fb_tls_cold_ms|{len(fb_tls)}/{N_COLD}|{fmt_pair(fb_tls)}")

    if not mid:
        print("fb_detail_skip|no match id")
        return
    det = {"matchId": int(mid), "languageType": "ENG", "oddsType": 1}

    detail_cold: list[float] = []
    for _ in range(min(20, N_COLD)):
        ms, _ = fb_post_ms(api, token, "/v1/match/getMatchDetail", det, None)
        if ms is not None:
            detail_cold.append(ms)
    print(f"fb_getMatchDetail_cold_ms|{len(detail_cold)}/20|{fmt_pair(detail_cold)}")

    import http.client

    detail_hot: list[float] = []
    ctx = ssl.create_default_context()
    host = api.replace("https://", "").split("/")[0]
    conn = http.client.HTTPSConnection(host, context=ctx, timeout=25)
    try:
        conn.connect()
        for _ in range(N_HOT):
            ms, _ = fb_post_ms(api, token, "/v1/match/getMatchDetail", det, conn)
            if ms is not None:
                detail_hot.append(ms)
    finally:
        conn.close()
    print(f"fb_getMatchDetail_hot_ms|{len(detail_hot)}/{N_HOT}|{fmt_pair(detail_hot)}")


if __name__ == "__main__":
    main()