"""Interrupts a process at an exact message, without any help from the process.

Small proxies stand between the process and its servers. They give every message a name,
such as "to the forge: POST git-receive-pack", and act at the chosen one: they kill the
process, or freeze it until somebody else has done its work. A message on its way to a
server then never arrives, or arrives much too late. One on its way back leaves the server
with an effect that nobody was told.

every_step() first watches a complete run and then interrupts one run at each message that
it has seen. A message that came by chance, for example because the forge was not ready at
that moment, may never come again. Those are listed in Cut.chance, so nothing is left out in
silence, and there may only be a few of them.
"""
import os
import re
import signal
import socket
import ssl
import struct
import threading
import time

from lib import until


class Cut:
    def __init__(self, **servers):
        """servers maps a name to (host, port), or to (host, port, TLS context) if only the server's side is encrypted."""
        self.lock, self.servers = threading.Lock(), servers
        self.life, self.away, self.pushes, self.most_pushes, self.chance, self.doors = 0, set(), 0, 0, [], {}
        self.watch(None)
        self.ports = {name: self.listen(name) for name in servers}

    def address(self, name):
        return f"127.0.0.1:{self.ports[name]}"

    def watch(self, place, act="kill"):
        self.place, self.act, self.times, self.seen, self.crossed = place, act, {}, [], False
        self.acted, self.released = threading.Event(), threading.Event()

    def start(self, process, place=None, act="kill", **options):
        """Starts a process. place is (name of the message, how often it has to come), as in seen."""
        with self.lock:                             # nothing passes before the process is known
            self.life += 1
            self.watch(place, act)
            self.victim = process.start(**options)
        return self.victim

    def release(self):
        """Lets a frozen process go on, and delivers its message."""
        os.killpg(self.victim.process.pid, signal.SIGCONT)
        self.released.set()

    def listen(self, name, port=0):
        door = self.doors[name] = socket.create_server(("127.0.0.1", port), backlog=64)

        def accept():
            while True:
                try:
                    inner, _ = door.accept()
                except OSError:
                    return                          # shut() has closed the door
                host, port, *secure = self.servers[name]
                try:
                    if name in self.away:
                        raise OSError("the server is away")
                    outer = socket.create_connection((host, port), timeout=10)
                    if secure:
                        outer = secure[0].wrap_socket(outer, server_hostname=host)
                    outer.settimeout(None)
                except OSError:
                    inner.close()
                    continue
                words = {"database": Postgres, "store": Git}.get(name, Http)()
                for source, sink, way in ((inner, outer, "to"), (outer, inner, "from")):
                    threading.Thread(target=self.pump, args=(name, way, source, sink, self.life, words), daemon=True).start()
        threading.Thread(target=accept, daemon=True).start()
        return door.getsockname()[1]

    def shut(self, name):
        """The server is gone: nobody gets a connection, and the open ones end. A name in away still gets one, which ends at once."""
        self.doors[name].shutdown(socket.SHUT_RDWR)
        self.doors[name].close()
        with self.lock:
            self.life += 1

    def reopen(self, name):
        self.listen(name, self.ports[name])

    def disarm(self):
        """From now on every message passes. Returns whether the chosen one has come before."""
        with self.lock:
            self.place = None
            return self.acted.is_set()

    def pump(self, name, way, source, sink, life, words):
        pushing = False
        try:
            while data := source.recv(1 << 18):
                said = words.request(data) if way == "to" else words.answer()
                if way == "from" and name == "cluster" and data.startswith(b"HTTP/1.1 409"):
                    self.crossed = True
                if way == "to" and said == "POST git-receive-pack" and not pushing:
                    pushing = self.count_pushes(1)
                if not self.passes(said and f"{way} the {name}: {said}", life):
                    break
                sink.sendall(data)
        except (OSError, ValueError):
            pass                                    # one side has closed the connection
        if pushing:
            self.count_pushes(-1)
        for side in (source, sink):
            try:
                side.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass

    def count_pushes(self, change):
        with self.lock:
            self.pushes += change
            self.most_pushes = max(self.most_pushes, self.pushes)
        return True

    def passes(self, message, life):
        with self.lock:
            if life != self.life:
                return False                        # it belongs to a process that is gone
            if not message:
                return True                         # another piece of the message before
            self.times[message] = self.times.get(message, 0) + 1
            place = (message, self.times[message])
            self.seen.append(place)
            if place != self.place:
                return True
            if self.act == "kill":
                self.life += 1
                self.victim.stop(kill=True)
                self.acted.set()
                return False
            os.killpg(self.victim.process.pid, signal.SIGSTOP)
            self.acted.set()
        self.released.wait()
        return True


class Words:
    """Names the messages of one connection. A long one arrives in several pieces, and their
    number differs from run to run. Only the first piece gets a name."""
    last, waiting = "?", False

    def request(self, data):
        said = self.read(data)
        if said:
            self.last, self.waiting = said, True
        return said

    def answer(self):
        first, self.waiting = self.waiting, False
        return first and f"the answer to {self.last}"


class Http(Words):
    """The name of a request: its method, the end of its path, and what Git wants there."""

    def read(self, data):
        line = re.match(rb"([A-Z]+) (\S+) HTTP/1", data)
        if not line:
            return None
        path, _, query = line[2].decode().partition("?")
        service = re.search(r"service=([\w-]+)", query)
        # The name of a repository is another one in every run.
        kept = re.sub(r"^.*\.git/", "", path) if ".git/" in path else re.sub(r"^/api/v1/repos/[^/]+/[^/]+", "", re.sub(r"^/api/v1/orgs/[^/]+", "/orgs/OWNER", path))
        kept = re.sub(r"[0-9]+", "N", re.sub(r"[0-9a-f]{40}", "COMMIT", kept))
        return f"{line[1].decode()} {kept}{' for ' + service[1] if service else ''}"


class Git(Words):
    """The name of a message in Git's own protocol: a request for a repository, and what is asked there."""

    def __init__(self):
        self.pushing = self.told = False

    def read(self, data):
        line = re.match(rb"[0-9a-f]{4}git-(upload|receive)-pack ([^\0]+)\0", data)
        if line:
            self.pushing = line[1] == b"receive"
            return f"{'push to' if self.pushing else 'read'} {line[2].decode()}"
        if self.pushing:
            if self.told or data[:4] == b"0000":
                return None                         # the rest of a push, or a push without any news
            self.told = True
            return "the new commits"
        found = re.search(rb"command=([\w-]+)", data)
        return found and found[1].decode()


class Postgres(Words):
    """The name of the platform's function or table that a message is about."""

    def __init__(self):
        self.statements, self.begun = {}, False

    def read(self, data):
        if not self.begun and data[:1] not in b"PQB":
            return "sign-in"                        # the first messages of a connection
        self.begun, at, said = True, 0, []
        while at + 5 <= len(data):
            kind, size = data[at:at + 1], struct.unpack(">I", data[at + 1:at + 5])[0]
            body, at = data[at + 5:at + 1 + size], at + 1 + size
            if kind == b"P":                        # prepare: a name, then the statement. It changes nothing, so it is no step.
                name, sql = body.split(b"\0")[:2]
                self.statements[name] = self.about(sql.decode())
            elif kind == b"B":                      # run a prepared statement
                said.append("run " + self.statements.get(body.split(b"\0")[1], "?"))
            elif kind == b"Q":
                said.append("run " + self.about(body.decode(errors="replace")))
        return ", ".join(said)

    @staticmethod
    def about(sql):
        found = re.search(r"platform\.(\w+)", sql)
        return found[1] if found else " ".join(sql.split())[:30]


def once_is_enough(place):
    """A sign-in, a sign of life and a look for work are repeated without end, and every time is
    the same. The merge service looks for work by reading the tenants, and since M4 also the
    images that an administrator wants to revoke. The setup asks for a new repository, and then
    again and again until the forge has noticed the first push."""
    message, times = place
    if message.endswith("GET "):
        return times <= 3
    return times == 1 or not re.search(r"sign-in|ping|claim_outbox|platform_state|run tenants|run revoked_images", message)


def every_step(cut, process, begin, finished, right, helper, act="kill", tries=4):
    """Interrupts a run at every message. begin() starts a piece of work, finished(work) says
    that it is done, and right(work) fails unless its result is right. helper is a context
    manager in which somebody else finishes interrupted work. Returns the places in order."""
    # Other tests write to the same lists in the cluster. When two writers meet, one of them has
    # to begin again, and no later run can be made to repeat that. So nothing is learned from it.
    known, todo, hit = set(), [None], []
    while todo:
        place = todo.pop(0)
        for _ in range(tries):
            work = begin()
            cut.start(process, place, act)
            until(lambda: cut.acted.is_set() or finished(work), f"the work or {place}", 90, 0.02)
            time.sleep(0.1)                         # the last answer can still be on its way
            for new in cut.seen:                    # a run can take a turn that no run took before
                if not cut.crossed and new not in known and once_is_enough(new):
                    known.add(new)
                    todo.append(new)
            if not cut.disarm():                    # without this, a late cut could still freeze the process that has to stop
                process.stop()
                right(work)
                if place is None and not cut.crossed:
                    break
                continue
            try:
                with helper(work):
                    until(lambda: finished(work), "somebody else to finish the work", 90, 0.05)
                    if act == "freeze":
                        cut.release()               # it goes on, far too late
                        time.sleep(2)
                process.stop(kill=True)
                right(work)
            except Exception as exc:
                raise AssertionError(f"{act} at {place[0]} ({place[1]}): {exc}") from exc
            hit.append(place)
            break
        else:
            cut.chance.append(place)
            assert len(cut.chance) <= 10, f"no run came to these steps again: {cut.chance}"
    return hit
