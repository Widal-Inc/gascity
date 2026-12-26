"""writer.py CITY SECONDS LOG: about nine changes a minute in the test city, made from outside the measured scope.

The kinds and their share are those of a working city: records of scheduled runs 64 %, session records 24 %, work items 12 %. The times
are made up, in short bursts, and the same in every run. Records of runs and sessions are events about a record that exists
(gc event emit --bead-payload); work items are really created, changed and closed with gc bd. GC_ACCEPTANCE_GC_BIN names gc.
"""
import json, os, random, subprocess, sys, time

city, seconds, log = sys.argv[1], int(sys.argv[2]), open(sys.argv[3], "w", buffering=1)
gc = os.environ["GC_ACCEPTANCE_GC_BIN"]
RATES = {"order": 5.85, "session": 2.22, "work": 1.08}  # events a minute
SIZES = {"order": 8, "session": 1.5, "work": 2}  # events in a burst, on average


def say(text):
    log.write(f"{time.strftime('%H:%M:%S', time.gmtime())} {text}\n")


def run(*args):
    p = subprocess.run([gc, *args], cwd=city, capture_output=True, text=True, timeout=180)
    if p.returncode:
        say(f"FAILED {args[:4]}: {(p.stderr or p.stdout).strip()[-300:]}")
    return p.stdout


def made(*args):
    out = run("bd", "create", *args, "--json")
    try:
        row = json.JSONDecoder().raw_decode(out[out.index("{"):])[0]
        return row.get("id") or row["data"]["id"]
    except (ValueError, KeyError) as e:
        sys.exit(say(f"no id from {args}: {e}: {out[-300:]}") or 1)


def stream(rng, rate, size, stop):
    # the same as in fit.py
    out, n = [], rate * stop / 60 / size
    for _ in range(max(1, round(n))):
        t = rng.uniform(0, stop)
        for _ in range(max(1, round(rng.expovariate(1 / size)))):
            out.append(t)
            t += rng.uniform(0, 0.2)
    want = round(rate * stop / 60)
    rng.shuffle(out)
    while len(out) < want:
        out.append(rng.choice(out) + rng.uniform(0, 0.2))
    return sorted(out[:want])


rng = random.Random(51)
plan = [(t, kind) for kind in ("order", "session", "work") for t in stream(rng, RATES[kind], SIZES[kind], seconds)]
plan.sort()
order = made("order:probe-job", "--type", "task", "--labels", "order-run:probe-job,order-tracking", "--no-history")
sessions = json.loads(run("session", "list", "--json"))["sessions"]
session = sessions[0]["id"]
items = [made(f"probe item {i}", "--type", "task") for i in range(12)]
say(f"ready: {len(plan)} events in {seconds} s, order record {order}, session {session}, {len(items)} items")
with open(sys.argv[3] + ".ready", "w") as f:
    f.write("ready\n")
while not os.path.exists(sys.argv[3] + ".go"):
    time.sleep(0.2)
start, i, step, running = time.time(), 0, 0, []
say("start")
while i < len(plan):
    now = time.time() - start
    if plan[i][0] > now:
        time.sleep(min(0.05, plan[i][0] - now))
        continue
    kind, i = plan[i][1], i + 1
    if kind == "order":
        # of ten events about runs seven are "closed", two and a half "created", the rest "updated"
        what = "bead.closed" if i % 10 < 7 else "bead.created" if i % 10 < 9 else "bead.updated"
        args = ["event", "emit", what, "--subject", order, "--bead-payload", order]
    elif kind == "session":
        args = ["event", "emit", "bead.updated", "--subject", session, "--bead-payload", session]
    else:
        step += 1
        if step % 7 == 0 or not items:
            args = ["bd", "create", f"probe new item {step}", "--type", "task"]
        elif step % 7 in (1, 3, 5):
            args = ["bd", "update", items[0], "--append-notes", f"probe note {step}"]
        else:
            args = ["bd", "close", items.pop(0), "--reason", "probe item done"]
    running.append(subprocess.Popen([gc, *args], cwd=city, stdout=subprocess.DEVNULL, stderr=log))
    running = [p for p in running if p.poll() is None]
for p in running:
    p.wait()
say(f"done: {i} events, {step} of them work items, {time.time() - start:.0f} s")
