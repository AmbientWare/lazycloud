"""Functions that reach a managed database with the standard library only,
so the managed Python image runs them without a build."""

import base64
import hashlib
import hmac
import os
import socket
import struct
from urllib.parse import unquote, urlparse


def _connect(url_secret: str) -> tuple[socket.socket, str, str]:
    url = urlparse(os.environ[url_secret])
    sock = socket.create_connection((url.hostname, url.port), timeout=10)
    return sock, unquote(url.password or ""), url.hostname or ""


def _read(sock: socket.socket, size: int) -> bytes:
    data = b""
    while len(data) < size:
        chunk = sock.recv(size - len(data))
        if not chunk:
            raise ConnectionError("the database closed the connection")
        data += chunk
    return data


def _message(sock: socket.socket) -> tuple[bytes, bytes]:
    kind = _read(sock, 1)
    (length,) = struct.unpack("!I", _read(sock, 4))
    return kind, _read(sock, length - 4)


def _send(sock: socket.socket, kind: bytes, body: bytes) -> None:
    sock.sendall(kind + struct.pack("!I", len(body) + 4) + body)


def _error(body: bytes) -> str:
    fields = dict((part[:1], part[1:].decode()) for part in body.split(b"\0") if part)
    return fields.get(b"M", "the database refused the statement")


def _authenticate(sock: socket.socket, password: str) -> None:
    startup = struct.pack("!I", 196608) + b"user\0postgres\0database\0postgres\0\0"
    sock.sendall(struct.pack("!I", len(startup) + 4) + startup)
    nonce = base64.b64encode(os.urandom(18)).decode()
    first = "n=,r=" + nonce
    server_first = ""
    while True:
        kind, body = _message(sock)
        if kind == b"E":
            raise RuntimeError(_error(body))
        if kind == b"Z":
            return
        if kind != b"R":
            continue
        (code,) = struct.unpack("!I", body[:4])
        if code == 10:
            initial = ("n,," + first).encode()
            _send(sock, b"p", b"SCRAM-SHA-256\0" + struct.pack("!I", len(initial)) + initial)
        elif code == 11:
            server_first = body[4:].decode()
            parts = dict(item.split("=", 1) for item in server_first.split(","))
            salt = base64.b64decode(parts["s"])
            salted = hashlib.pbkdf2_hmac("sha256", password.encode(), salt, int(parts["i"]))
            client_key = hmac.digest(salted, b"Client Key", "sha256")
            final = "c=biws,r=" + parts["r"]
            signed = ",".join([first, server_first, final]).encode()
            signature = hmac.digest(hashlib.sha256(client_key).digest(), signed, "sha256")
            mask = zip(client_key, signature, strict=True)
            proof = base64.b64encode(bytes(a ^ b for a, b in mask)).decode()
            _send(sock, b"p", (final + ",p=" + proof).encode())


def _query(sock: socket.socket, sql: str) -> list[str]:
    _send(sock, b"Q", sql.encode() + b"\0")
    rows = []
    failure = ""
    while True:
        kind, body = _message(sock)
        if kind == b"D":
            (length,) = struct.unpack("!i", body[2:6])
            rows.append(body[6 : 6 + length].decode())
        elif kind == b"E":
            failure = _error(body)
        elif kind == b"Z":
            if failure:
                raise RuntimeError(failure)
            return rows


def postgres(url_secret: str, note: str = "") -> dict:
    sock, password, host = _connect(url_secret)
    with sock:
        _authenticate(sock, password)
        _query(sock, "create table if not exists notes (id bigserial primary key, body text)")
        if note:
            _query(sock, "insert into notes (body) values ('" + note.replace("'", "''") + "')")
        return {"host": host, "notes": _query(sock, "select body from notes order by id")}


def _command(sock: socket.socket, *words: str) -> str:
    request = f"*{len(words)}\r\n"
    for word in words:
        request += f"${len(word.encode())}\r\n{word}\r\n"
    sock.sendall(request.encode())
    line = b""
    while not line.endswith(b"\r\n"):
        line += _read(sock, 1)
    reply = line[:-2].decode()
    if reply.startswith("-"):
        raise RuntimeError(reply[1:])
    if reply.startswith("$"):
        return "" if reply == "$-1" else _read(sock, int(reply[1:]) + 2)[:-2].decode()
    return reply[1:]


def valkey(url_secret: str, note: str = "") -> dict:
    sock, password, host = _connect(url_secret)
    with sock:
        _command(sock, "AUTH", password)
        if note:
            _command(sock, "APPEND", "notes", note + "\n")
        return {"host": host, "notes": _command(sock, "GET", "notes").split("\n")[:-1]}
