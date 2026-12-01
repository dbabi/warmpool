#!/usr/bin/env python3
"""A stand-in for agent-gateway's admin socket, in agent-gateway#15's wire
format (one JSON object per line each way), that lists only the "admin"
feature: warmpoold must add no session to it. Each request's op goes to the
calls file, one per line; nothing else of a request is written.
Usage: standin-admin.py <socket> <calls file>"""
import json
import os
import socket
import sys
import threading

path, calls = sys.argv[1], sys.argv[2]
if os.path.exists(path):
    os.unlink(path)
os.umask(0o177)
srv = socket.socket(socket.AF_UNIX)
srv.bind(path)
srv.listen(8)
lock = threading.Lock()


def serve(c):
    with c, c.makefile("rwb") as f:
        for line in f:
            op = json.loads(line).get("op", "?")
            with lock, open(calls, "a") as out:
                out.write(op + "\n")
            rep = {"ok": True}
            if op == "hello":
                rep.update(proto=1, version="standin", features=["admin"], test_hosts=0)
            elif op == "session.list":
                rep["sessions"] = []
            f.write((json.dumps(rep) + "\n").encode())
            f.flush()


while True:
    conn, _ = srv.accept()
    threading.Thread(target=serve, args=(conn,), daemon=True).start()
