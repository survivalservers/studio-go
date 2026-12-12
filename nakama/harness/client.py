"""Two players through Nakama's matchmaker to a game server, the way a game client would: device sign-in over
Nakama's REST API, a matchmaker ticket each over its realtime socket, then the "game_server_ready" notification
with the address, then the plain sample's UDP protocol at that address (join, ping, leave). Prints one JSON line per
step; exits 1 if a step fails.

    python3 client.py http://127.0.0.1:7350 defaultkey
"""
import asyncio
import base64
import json
import socket
import sys
import time
import urllib.request

import websockets

BASE, SERVER_KEY = sys.argv[1], sys.argv[2]
T0 = time.monotonic()


def say(step, **kw):
    print(json.dumps({"t": round(time.monotonic() - T0, 3), "step": step, **kw}), flush=True)


def sign_in(device):
    req = urllib.request.Request(
        f"{BASE}/v2/account/authenticate/device?create=true&username={device}",
        data=json.dumps({"id": device}).encode(),
        headers={"Authorization": "Basic " + base64.b64encode(f"{SERVER_KEY}:".encode()).decode(),
                 "Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=10) as r:
        return json.load(r)["token"]


async def player(device, results):
    token = sign_in(device)
    ws_url = BASE.replace("http", "ws", 1) + f"/ws?lang=en&status=true&format=json&token={token}"
    async with websockets.connect(ws_url) as ws:
        await ws.send(json.dumps({"cid": "1", "matchmaker_add": {"min_count": 2, "max_count": 2, "query": "*"}}))
        while True:
            msg = json.loads(await asyncio.wait_for(ws.recv(), timeout=180))
            if "matchmaker_ticket" in msg:
                say("ticket", player=device, ticket=msg["matchmaker_ticket"]["ticket"])
            elif "matchmaker_matched" in msg:
                say("matched", player=device, users=len(msg["matchmaker_matched"].get("users", [])))
            elif "notifications" in msg:
                for n in msg["notifications"].get("notifications", []):
                    content = json.loads(n["content"]) if isinstance(n.get("content"), str) else n.get("content")
                    say("notification", player=device, subject=n.get("subject"), code=n.get("code"), content=content)
                    if n.get("subject") in ("game_server_ready", "game_server_failed"):
                        results[device] = {"subject": n["subject"], **content}
                        return
            elif "error" in msg:
                raise RuntimeError(f"{device}: {msg['error']}")


def udp(addr, line):
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
        s.settimeout(5)
        s.sendto(line.encode(), addr)
        return s.recvfrom(2048)[0].decode().strip()


async def main():
    results = {}
    devices = [f"nakama-proof-{int(time.time())}-{i}" for i in (1, 2)]
    await asyncio.gather(*(player(d, results) for d in devices))
    ready = [r for r in results.values() if r["subject"] == "game_server_ready"]
    if len(ready) != 2 or len({(r["ip"], r["port"], r["game_server_id"]) for r in ready}) != 1:
        say("failed", reason="the two players did not get one running game server", results=results)
        return 1
    addr = (ready[0]["ip"], int(ready[0]["port"]))
    say("address", game_server_id=ready[0]["game_server_id"], ip=addr[0], port=addr[1], match_id=ready[0]["match_id"])
    for d in devices:
        say("udp", line=f"join {d}", reply=udp(addr, f"join {d}"))
    say("udp", line="ping", reply=udp(addr, "ping"))
    time.sleep(3)
    for d in devices:
        say("udp", line=f"leave {d}", reply=udp(addr, f"leave {d}"))
    say("done", game_server_id=ready[0]["game_server_id"])
    return 0


sys.exit(asyncio.run(main()))
