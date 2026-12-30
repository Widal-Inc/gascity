# scopetop.py SECONDS: CPU per program inside this process's own scope (cgroup), short-lived programs included as far as a
# 30 ms look sees them, with the chain of parents that started them. Used by cpu_proof_test.go in its sampled idle phase.
import collections
import os
import sys
import time

secs = float(sys.argv[1])
cg = sys.argv[2] if len(sys.argv) > 2 else '/sys/fs/cgroup' + open('/proc/self/cgroup').read().strip().split('::', 1)[1]
me = os.getpid()


def total():
    return int(open(cg + '/cpu.stat').readline().split()[1]) / 1e6


def label(p):
    try:
        a = [x.decode(errors='replace') for x in open(f'/proc/{p}/cmdline', 'rb').read().split(b'\0') if x]
    except OSError:
        return None
    if not a:
        return None
    n = os.path.basename(a[0])
    if n in ('sh', 'bash', 'dash', 'python3', 'node'):
        s = next((x for x in a[1:4] if '/' in x and ' ' not in x), None)
        return n + ' ' + (os.path.basename(s) if s else (a[2][:60].replace('\n', ' ') if len(a) > 2 else ''))
    if n in ('bd', 'gc'):
        w = []
        for x in a[1:]:
            if x.startswith('--'):
                if x.startswith(('--status', '--type', '--label', '--assignee', '--all', '--parent', '--metadata')):
                    w.append(x[:34])
            elif len(w) < 3 or '=' in x:
                w.append(x[:40])
        return n + ' ' + ' '.join(w[:6])
    return n


def stat(p):
    f = open(f'/proc/{p}/stat').read().rsplit(')', 1)[1].split()
    return f[1], (int(f[11]) + int(f[12])) / 100, f[19]


seen, names, parent = {}, {}, {}
t0, c0 = time.time(), total()
base = {}
curve, mark = [], (time.time(), total())
while time.time() - t0 < secs:
    if time.time() - mark[0] >= 30:
        now = (time.time(), total())
        curve.append((now[1] - mark[1]) / (now[0] - mark[0]))
        mark = now
    try:
        pids = open(cg + '/cgroup.procs').read().split()
    except OSError:
        break
    for p in pids:
        try:
            pp, cpu, born = stat(p)
        except (OSError, IndexError):
            continue
        k = (p, born)
        if k not in seen:
            base[k] = cpu if time.time() - t0 < 0.2 else 0.0
            parent[k] = pp
        seen[k] = cpu
        if k not in names or names[k] is None or names[k].startswith(('sh ', 'gc-spawn')):
            l = label(p)
            if l:
                names[k] = l
    time.sleep(0.03)
dt, c1 = time.time() - t0, total()
bypid = {k[0]: names.get(k) for k in seen}
par = {k[0]: parent[k] for k in seen}


def chain(k):
    out, p = [], parent[k]
    for _ in range(6):
        n = bypid.get(p)
        if not n:
            break
        out.append(n.split(' --')[0][:34])
        p = par.get(p, '')
    return ' < '.join(out[:3])


cpu, count, frm = collections.Counter(), collections.Counter(), collections.defaultdict(collections.Counter)
for k, v in seen.items():
    n = names.get(k) or '?'
    if k[0] == str(me):
        n = 'this sampler'
    cpu[n] += v - base[k]
    count[n] += 1
    frm[n][chain(k)] += 1
print('scope: %.2f cores over %.0f s; seen per program: %.2f cores' % ((c1 - c0) / dt, dt, sum(cpu.values()) / dt))
fam = collections.Counter()
for n, v in cpu.items():
    fam[' '.join(n.split()[:2]) if n.split()[0] in ('bd', 'gc') else n.split()[0]] += v
print('by family:', ', '.join('%s %.2f' % (n, v / dt) for n, v in fam.most_common(14)))
for n, v in cpu.most_common(34):
    print('%6.3f cores  %4d x  %-90s | %s' % (v / dt, count[n], n[:90], ' ; '.join('%s x%d' % x for x in frm[n].most_common(2))[:150]))


def job(k):
    # The scheduled job (or command) a process belongs to: its ancestor right under the controller.
    p, n, last = k[0], names.get(k), names.get(k)
    q = parent[k]
    for _ in range(40):
        up = bypid.get(q)
        if not up:
            return last or '?'
        if up.startswith('gc supervisor'):
            return last or '?'
        last, q = up, par.get(q, '')
    return last or '?'


jobs, starts = collections.Counter(), collections.Counter()
for k, v in seen.items():
    j = 'this sampler' if k[0] == str(me) else job(k)
    jobs[j] += v - base[k]
    starts[j] += 1
print('\nby job (everything a job started, Dolt server apart):')
for j, v in jobs.most_common(26):
    print('%6.3f cores  %7.1f CPU s  %5d programs  %s' % (v / dt, v, starts[j], j[:110]))

print('\ncores per 30 s:', ' '.join('%.1f' % x for x in curve))
