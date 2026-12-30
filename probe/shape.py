"""shape.py CITY: gives the test city the rhythm of a busy one.

A patrol of one minute that may start 32 jobs; gc's own jobs at slower intervals, three of them off; nine more jobs of the city and four of each rig.
Those jobs only wait for a moment, as long as real ones run: what a job does costs nothing here, what counts is gc's record of each run.
"""
import pathlib
import re
import sys

city = pathlib.Path(sys.argv[1])
path = city / "city.toml"
t = path.read_text()
assert "patrol_interval" not in t and "[orders]" not in t and "[[orders" not in t, t

if re.search(r"(?m)^\[daemon\]$", t):
    t = re.sub(r"(?m)^\[daemon\]$", '[daemon]\npatrol_interval = "60s"', t, count=1)
else:
    t = t.rstrip("\n") + '\n\n[daemon]\npatrol_interval = "60s"\n'

# each rig imports the pack with the rigs' jobs
parts = re.split(r"(?m)^(?=\[\[rigs\]\])", t)
assert len(parts) == 3, "two rigs expected in city.toml:\n" + t
out = [parts[0]]
for x in parts[1:]:
    m = re.search(r"(?m)^\[(?!\[rigs\]|rigs\.)", x[8:])  # the first table after this rig that is not the rig's own
    cut = 8 + m.start() if m else len(x)
    out.append(x[:cut].rstrip("\n") + '\n\n[rigs.imports.ticks]\nsource = "./packs/ticks"\n\n' + x[cut:])
t = "".join(out).rstrip("\n") + "\n\n[orders]\nmax_dispatches_per_tick = 32\n"
for name, how in (("cross-rig-deps", "enabled = false"), ("mol-dog-stale-db", "enabled = false"), ("order-tracking-sweep", "enabled = false"),
                  ("dolt-health", 'interval = "2m"'), ("beads-health", 'interval = "2m"'), ("gate-sweep", 'interval = "2m"')):
    t += f'\n[[orders.overrides]]\nname = "{name}"\n{how}\n'
path.write_text(t)


def job(folder, name, scope, seconds, interval):
    folder.mkdir(parents=True, exist_ok=True)
    (folder / f"{name}.toml").write_text(
        f'[order]\ndescription = "A scheduled job that only waits a moment."\nscope = "{scope}"\ntrigger = "cooldown"\ninterval = "{interval}"\n'
        f'exec = "sleep {seconds}"\ntimeout = "1m"\n')


for i, seconds in enumerate((0.6, 1.1, 1.5, 1.9, 2.4, 3.0, 4.0, 7.1, 11.1), 1):
    job(city / "orders", f"probe-job-{i}", "city", seconds, "40s")
(city / "packs/ticks").mkdir(parents=True, exist_ok=True)
(city / "packs/ticks/pack.toml").write_text('[pack]\nname = "ticks"\nschema = 2\n')
for i, (seconds, interval) in enumerate(((1.1, "40s"), (1.6, "40s"), (2.4, "40s"), (4.5, "100s")), 1):
    job(city / "packs/ticks/orders", f"tick-{i}", "rig", seconds, interval)
print("shaped", path)
