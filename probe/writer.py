"""writer.py CITY SECONDS LOG [busy|calm]: what people, workers and the controller itself do to the items of a working city meanwhile.

It runs outside the measured scope. A change goes into the store with one SQL statement, and the city's event log gets the line that gc's own cache would
write for it: the same fields, the cache's names as actor, under gc's own two file locks. So the controller does not go round early for it, as it does not
for its own changes. Only "hand" is done with gc bd, as a person or a script would, and does make it go round.

  job      a record of a scheduled job is seen closed. The record is a real one of the city's own jobs; its row does not change again.
  session  the item of a session gets a new mark
  work     a piece of work gets a new mark
  note     a message gets a new mark
  hand     a piece of work is closed with gc bd
  quiet    something in the store changes that no event tells of

The times are made up and the same in every run. GC_ACCEPTANCE_GC_BIN names gc, BEADS_DOLT_SERVER_HOST and _PORT the test's own database server.
"""
import datetime
import fcntl
import json
import os
import random
import socket
import struct
import subprocess
import sys
import time

city, seconds, log = sys.argv[1], int(sys.argv[2]), open(sys.argv[3], "w", buffering=1)
rhythm = sys.argv[4] if len(sys.argv) > 4 else "busy"
gc = os.environ["GC_ACCEPTANCE_GC_BIN"]
EVENTS = os.path.join(city, ".gc", "events.jsonl")
DATABASES = {"ci": "hq", "al": "al", "be": "be"}
# events a minute, in so many separate moments a minute. gc's cache tells some changes once more at its next look, so there are fewer of them here than are wanted
RHYTHMS = {
    "busy": {"job ci": (3.2, 1.0), "job al": (1.2, 0.6), "job be": (1.0, 0.5), "session ci": (2.4, 1.6), "work ci": (0.5, 0.3), "work al": (0.6, 0.4),
             "note ci": (0.4, 0.3), "hand al": (0.3, 0.3), "quiet ci": (16.5, 16.5), "quiet al": (2.3, 2.3), "quiet be": (1.8, 1.8)},
    "calm": {"job ci": (2.6, 0.7), "job al": (0.65, 0.35), "job be": (0.9, 0.5), "session ci": (1.3, 1.2), "work ci": (0.2, 0.1), "work al": (0.1, 0.1),
             "hand al": (0.2, 0.2), "quiet ci": (12.0, 12.0), "quiet al": (2.3, 2.3), "quiet be": (1.6, 1.6)},
}


def say(text):
    log.write(f"{time.strftime('%H:%M:%S', time.gmtime())} {text}\n")


class Store:
    """One connection to a database of the test's own server (root, no password): just enough of MySQL's protocol for plain statements."""

    def __init__(self, database):
        self.s = socket.create_connection((os.environ["BEADS_DOLT_SERVER_HOST"], int(os.environ["BEADS_DOLT_SERVER_PORT"])), 30)
        self.s.settimeout(120)
        self.n = 0
        hello = self.packet()
        if hello[0] != 10:
            raise OSError(f"no greeting: {hello[:80]!r}")
        # long password, with database, protocol 4.1, transactions, secure connection, sign-in by plugin
        self.send(struct.pack("<IIB23x", 0x1 | 0x8 | 0x200 | 0x2000 | 0x8000 | 0x80000, 1 << 24, 45) + b"root\0" + b"\0" + database.encode() + b"\0mysql_native_password\0")
        while True:
            p = self.packet()
            if p[0] == 0:
                return
            if p[0] == 0xFE:
                self.send(b"")  # another way to sign in: the empty password again
            elif p[0] != 1:
                raise OSError(f"no sign-in: {p[:200]!r}")

    def bytes(self, n):
        got = b""
        while len(got) < n:
            part = self.s.recv(n - len(got))
            if not part:
                raise OSError("the server closed the connection")
            got += part
        return got

    def packet(self):
        head = self.bytes(4)
        self.n = head[3]
        return self.bytes(int.from_bytes(head[:3], "little"))

    def send(self, body):
        self.n = (self.n + 1) % 256
        self.s.sendall(len(body).to_bytes(3, "little") + bytes([self.n]) + body)

    def ask(self, sql):
        self.n = 255
        self.send(b"\x03" + sql.encode())
        p = self.packet()
        if p[0] == 0xFF:
            raise RuntimeError(f"{p[9:].decode(errors='replace')}: {sql[:200]}")
        if p[0] == 0:
            return []
        for _ in range(p[0] + 1):  # the columns, and the mark after them
            self.packet()
        rows = []
        while True:
            p = self.packet()
            if p[0] == 0xFF:
                raise RuntimeError(f"{p[9:].decode(errors='replace')}: {sql[:200]}")
            if p[0] == 0xFE and len(p) < 9:
                return rows
            row, i = [], 0
            while i < len(p):
                n, i = p[i], i + 1
                if n == 0xFB:
                    row.append(None)
                    continue
                wide = {0xFC: 2, 0xFD: 3, 0xFE: 8}.get(n, 0)
                if wide:
                    n, i = int.from_bytes(p[i:i + wide], "little"), i + wide
                row.append(p[i:i + n].decode(errors="replace"))
                i += n
            rows.append(row)


def tell(events):
    """Appends events (type, actor, payload) to the city's log as gc does: both of its locks, the next numbers, whole lines."""
    with open(EVENTS + ".lock", "a+b") as side, open(EVENTS, "a+b") as f:
        fcntl.flock(side, fcntl.LOCK_EX)
        fcntl.flock(f, fcntl.LOCK_EX)
        size = f.seek(0, os.SEEK_END)
        f.seek(max(0, size - 262144))
        number = json.loads(f.read().rstrip(b"\n").rsplit(b"\n", 1)[-1])["seq"]
        now = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")
        lines = []
        for i, (kind, actor, item) in enumerate(events, 1):
            lines.append(json.dumps({"seq": number + i, "type": kind, "ts": now, "actor": actor, "subject": item["id"], "run_id": item["id"], "payload": item}, separators=(",", ":")) + "\n")
        f.write("".join(lines).encode())
        f.flush()


def run(*args):
    p = subprocess.run([gc, *args], cwd=city, capture_output=True, text=True, timeout=180)
    if p.returncode:
        say(f"FAILED {args[:5]}: {(p.stderr or p.stdout).strip()[-300:]}")
    return p.stdout


def made(store, title):
    out = run("bd", *(["--rig", "alpha"] if store == "al" else []), "create", title, "--type", "task", "--json")
    try:
        row = json.JSONDecoder().raw_decode(out[out.index("{"):])[0]
        return row.get("id") or row["data"]["id"]
    except (ValueError, KeyError) as e:
        sys.exit(say(f"no id from {title}: {e}: {out[-300:]}") or 1)


def as_told(item):
    """The item as gc itself puts it into an event."""
    run("event", "emit", "bead.updated", "--subject", item, "--bead-payload", item)
    for line in reversed(open(EVENTS, encoding="utf-8").read().splitlines()[-400:]):
        e = json.loads(line)
        if e.get("subject") == item and e["type"] == "bead.updated" and e.get("payload"):
            return e["payload"].get("bead", e["payload"])
    sys.exit(say(f"no event for {item}") or 1)


def moments(rng, rate, times):
    """So many events a minute in so many moments a minute, at made-up times: [(second, how many)]."""
    events, places = round(rate * seconds / 60), round(times * seconds / 60)
    places = max(1, min(places, events)) if events else 0
    size = [1] * places
    for _ in range(events - places):
        size[rng.randrange(places)] += 1
    return [(rng.uniform(0, seconds), n) for n in size]


rng = random.Random(51)
plan = sorted((at, what, n) for what, (rate, times) in RHYTHMS[rhythm].items() for at, n in moments(rng, rate, times))
stores = {name: Store(database) for name, database in DATABASES.items()}
session = as_told(json.loads(run("session", "list", "--json"))["sessions"][0]["id"])
note = as_told(stores["ci"].ask("SELECT id FROM wisps WHERE issue_type = 'message' AND status = 'open' ORDER BY id LIMIT 1")[0][0])
# without is_blocked: gc holds an event against a plain read of the row, which does not have that field, and would tell the change a second time
work = {store: [{"id": made(store, f"probe work {i}"), "title": f"probe work {i}", "status": "open", "issue_type": "task"} for i in range(6)] for store in ("ci", "al")}
for store, items in work.items():
    for item in items:
        item["created_at"] = stores[store].ask(f"SELECT DATE_FORMAT(created_at, '%Y-%m-%dT%H:%i:%sZ') FROM issues WHERE id = '{item['id']}'")[0][0]
by_hand = [made("al", f"probe item {i}") for i in range(sum(n for _, what, n in plan if what == "hand al"))]
records = {}
for name, store in stores.items():
    rows = store.ask("SELECT w.id, w.title, DATE_FORMAT(w.created_at, '%Y-%m-%dT%H:%i:%sZ') FROM wisps w JOIN wisp_labels l ON l.issue_id = w.id"
                     " WHERE l.label = 'order-tracking' AND w.status = 'closed' ORDER BY w.created_at DESC, w.id LIMIT 40")
    records[name] = [{"id": i, "title": title, "status": "closed", "issue_type": "task", "created_at": made_at, "labels": ["exec", "order-run:" + title.removeprefix("order:"), "order-tracking"],
                      "metadata": {"close_reason": "order dispatch completed"}, "no_history": True, "close_reason": "order dispatch completed: tracking bead lifecycle finished"} for i, title, made_at in rows]
    store.ask("REPLACE INTO config (`key`, value) VALUES ('probe.beat', '0')")
say(f"ready: {rhythm}, {sum(n for _, _, n in plan)} events in {len(plan)} moments in {seconds} s, session {session['id']}, note {note['id']}, work like {work['al'][0]['id']}, records {', '.join(f'{k} {len(v)}' for k, v in records.items())}")
if not all(records.values()):
    sys.exit(say("a store has no record of a finished job yet") or 1)
with open(sys.argv[3] + ".ready", "w") as f:
    f.write("ready\n")
while not os.path.exists(sys.argv[3] + ".go"):
    time.sleep(0.2)


def mark(store, item, beat):
    """A new mark on an item: in its row, and in the item as the event will tell it."""
    item.setdefault("metadata", {})["probe.beat"] = str(beat)
    table = "wisps" if item.get("no_history") or item.get("ephemeral") or "-wisp-" in item["id"] else "issues"
    stores[store].ask(f"UPDATE {table} SET metadata = JSON_SET(COALESCE(metadata, '{{}}'), '$.\"probe.beat\"', '{beat}'), updated_at = UTC_TIMESTAMP() WHERE id = '{item['id']}'")


start, beat, turn, running, late, busy, count = time.time(), 0, dict.fromkeys(("job ci", "job al", "job be", "work ci", "work al"), 0), [], 0.0, 0.0, {}
say("start")
for at, what, n in plan:
    wait = start + at - time.time()
    if wait > 0:
        time.sleep(wait)
    begun = time.time()
    late = max(late, begun - start - at)
    kind, store = what.split()
    events = []
    try:
        for i in range(n):
            beat += 1
            if kind == "hand":
                running.append(subprocess.Popen([gc, "bd", "--rig", "alpha", "close", by_hand.pop(), "--reason", "probe item done"], cwd=city, stdout=subprocess.DEVNULL, stderr=log))
            elif kind == "quiet":
                stores[store].ask(f"UPDATE config SET value = '{beat}' WHERE `key` = 'probe.beat'")
            elif kind == "job":
                events.append(("bead.closed", "cache-reconcile", records[store][turn[what] % len(records[store])]))
                turn[what] += 1
            else:
                item = session if kind == "session" else note if kind == "note" else work[store][turn[what] % len(work[store])]
                if kind == "work":
                    turn[what] += 1
                if kind == "work" or i == 0:  # several events of one moment about the same item all tell its last state
                    mark(store, item, beat)
                events.append(("bead.updated", "cache-local" if kind == "session" else "cache-reconcile", json.loads(json.dumps(item))))
        if events:
            tell(events)
        count[what] = count.get(what, 0) + n
    except (OSError, RuntimeError, ValueError, KeyError, IndexError) as e:
        say(f"FAILED {what}: {type(e).__name__}: {e}")
    busy += time.time() - begun
for p in running:
    p.wait()
say(f"done: {', '.join(f'{k} {v}' for k, v in sorted(count.items()))}; {time.time() - start:.0f} s, at most {late:.2f} s late, {busy:.1f} s at work")
