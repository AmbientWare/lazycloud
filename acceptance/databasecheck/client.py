"""Functions that reach a managed database with the standard library only,
so the managed Python image runs them without a build."""

import base64
import hashlib
import hmac
import os
import socket
import struct
import time
from urllib.parse import unquote, urlparse

_WRITER_PATIENCE = 2
_WRITER_RETRY = 0.05


def _connect(url_secret: str, patience: float = 10) -> tuple[socket.socket, str, str, str]:
    url = urlparse(os.environ[url_secret])
    sock = socket.create_connection((url.hostname, url.port), timeout=patience)
    return sock, unquote(url.username or ""), unquote(url.password or ""), url.hostname or ""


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


def _authenticate(sock: socket.socket, user: str, password: str) -> None:
    startup = struct.pack("!I", 196608) + b"user\0" + user.encode() + b"\0database\0postgres\0\0"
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
    sock, user, password, host = _connect(url_secret)
    with sock:
        _authenticate(sock, user, password)
        _query(sock, "create table if not exists notes (id bigserial primary key, body text)")
        if note:
            _query(sock, "insert into notes (body) values (" + _quoted(note) + ")")
        return {"host": host, "notes": _query(sock, "select body from notes order by id")}


def _quoted(text: str) -> str:
    return "'" + text.replace("'", "''") + "'"


def _writer_session(url_secret: str) -> socket.socket:
    sock, user, password, _ = _connect(url_secret, _WRITER_PATIENCE)
    try:
        _authenticate(sock, user, password)
        _query(sock, "create table if not exists writes (run text, n bigint, primary key (run, n))")
        _query(sock, "create table if not exists stopped_runs (run text primary key)")
    except BaseException:
        sock.close()
        raise
    return sock


def write(url_secret: str, run: str) -> dict:
    confirmed: list[dict] = []
    number = 0
    unbroken = False
    sock = None
    while True:
        try:
            if sock is None:
                sock = _writer_session(url_secret)
            if _query(sock, "select 1 from stopped_runs where run = " + _quoted(run)):
                sock.close()
                return {"confirmed": confirmed}
            number += 1
            _query(sock, f"insert into writes (run, n) values ({_quoted(run)}, {number})")
        except (OSError, RuntimeError):
            if sock is not None:
                sock.close()
                sock = None
            unbroken = False
            time.sleep(_WRITER_RETRY)
            continue
        at = time.time()
        if unbroken:
            confirmed[-1].update(last=number, ended=at)
        else:
            confirmed.append({"first": number, "last": number, "began": at, "ended": at})
            unbroken = True


def written(url_secret: str, run: str, stop: bool = False) -> dict:
    sock, user, password, host = _connect(url_secret)
    name = _quoted(run)
    with sock:
        _authenticate(sock, user, password)
        if stop:
            _query(sock, f"insert into stopped_runs (run) values ({name}) on conflict do nothing")
        spans = _query(
            sock,
            "select min(n) || ' ' || max(n)"
            " from (select n, n - row_number() over (order by n) as island from writes"
            f" where run = {name}) numbered group by island order by min(n)",
        )
        return {"host": host, "written": [[int(end) for end in span.split()] for span in spans]}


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
    sock, user, password, host = _connect(url_secret)
    with sock:
        _command(sock, "AUTH", *([user] if user else []), password)
        if note:
            _command(sock, "APPEND", "notes", note + "\n")
        return {"host": host, "notes": _command(sock, "GET", "notes").split("\n")[:-1]}


def _succeeds(attempt) -> bool:
    try:
        attempt()
    except RuntimeError:
        return False
    return True


def access(url: str, engine: str) -> dict:
    parsed = urlparse(url)
    user, password = unquote(parsed.username or ""), unquote(parsed.password or "")
    with socket.create_connection((parsed.hostname, parsed.port), timeout=10) as sock:
        if engine == "postgres":
            if not _succeeds(lambda: _authenticate(sock, user, password)):
                return {"signed_in": False, "read": False, "wrote": False}
            notes = "create table if not exists notes (id bigserial primary key, body text)"
            _succeeds(lambda: _query(sock, notes))
            read = _succeeds(lambda: _query(sock, "select count(*) from notes"))
            wrote = _succeeds(lambda: _query(sock, "insert into notes (body) values ('access')"))
            return {"signed_in": True, "read": read, "wrote": wrote}
        if not _succeeds(lambda: _command(sock, "AUTH", *([user] if user else []), password)):
            return {"signed_in": False, "read": False, "wrote": False}
        read = _succeeds(lambda: _command(sock, "GET", "notes"))
        wrote = _succeeds(lambda: _command(sock, "APPEND", "notes", "access\n"))
        return {"signed_in": True, "read": read, "wrote": wrote}
