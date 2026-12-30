# qlog.py DOLT_LOG OUT: which queries a Dolt server ran while its log level was 'debug', by total time and by count.
# Usage: qlog.py DOLT_LOG OUT [FROM TO] (local times HH:MM:SS). Values are blanked. A connection used for more than 60 s is the controller's; the others belong to short-lived programs.
import collections
import re
import sys
import time

fin = re.compile(r'msg="Query finished in (\d+) ms"')
qry = re.compile(r'query="((?:[^"\\]|\\.)*)"')
con = re.compile(r'connectionID=(\d+)')
cdb = re.compile(r'connectionDb=(\S*)')
stamp = re.compile(r'^time="([^"]+)"')


def norm(q):
    q = q.replace('\\"', '"').replace('\\n', ' ').replace('\\t', ' ')
    q = re.sub(r"'(?:[^'\\]|\\.|'')*'", '?', q)
    q = re.sub(r'"(?:[^"\\]|\\.)*"', '?', q)
    q = re.sub(r'\b\d+(\.\d+)?\b', 'N', q)
    q = re.sub(r'(\bi\.)?\bid, (i\.)?content_hash, .*?\b(i\.)?(storage_class|row_lock)\b', '<ALL COLUMNS>', q)
    q = re.sub(r'\((\s*(\?|N)\s*,?)+\)', '(?..)', q)
    return re.sub(r'\s+', ' ', q).strip()


def main(log, target, begin='', end='~'):
    rows, when, first, last, t0, t1 = [], [], {}, {}, None, None
    for line in open(log, errors='replace'):
        if 'level=debug' not in line:
            continue
        s, c, m = stamp.search(line), con.search(line), fin.search(line)
        if not s or not c or not begin <= s.group(1)[11:19] <= end:
            continue
        t = time.mktime(time.strptime(s.group(1)[:19], '%Y-%m-%dT%H:%M:%S'))
        t0, t1 = t0 or t, t
        first.setdefault(c.group(1), t)
        last[c.group(1)] = t
        if m:
            q, d = qry.search(line), cdb.search(line)
            rows.append((int(m.group(1)), c.group(1), d.group(1) if d else '', norm(q.group(1)) if q else '(no text: prepare, ping)'))
            f = re.match(r'\.\d+', s.group(1)[19:])
            when.append(t + (float(f.group(0)) if f else 0))
    probe = {r[1] for r in rows if 'SELECT SLEEP' in r[3]}  # the measurement's own look at the tables' fingerprints
    when = [w for w, r in zip(when, rows) if r[1] not in probe]
    rows = [r for r in rows if r[1] not in probe]
    span = max((t1 or 1) - (t0 or 0), 1)
    long_lived = {c for c in first if last[c] - first[c] > 60} - probe
    tot = sum(r[0] for r in rows) or 1
    with open(target, 'w') as out:
        def p(*a):
            print(*a, file=out)
        p('%d queries in %.0f s (%.0f a minute), %.1f s of query time, %d connections (%d of them longer than 60 s)' % (
            len(rows), span, len(rows) * 60 / span, tot / 1000, len(first), len(long_lived)))
        for who, want in (('controller (long connections)', True), ('short-lived programs', False)):
            r = [x for x in rows if (x[1] in long_lived) == want]
            p('  %-32s %6d queries, %7.1f s of query time' % (who, len(r), sum(x[0] for x in r) / 1000))
        per = collections.Counter()
        for ms, c, d, q in rows:
            per[d] += ms
        p('by database: ' + ', '.join('%s %.1f s' % (d or '-', v / 1000) for d, v in per.most_common()))
        # how often each store changes: half seconds in which a statement that writes ended there
        moments = collections.defaultdict(set)
        for (ms, c, d, q), t in zip(rows, when):
            if re.match(r'(INSERT|UPDATE|DELETE|REPLACE|CALL DOLT_COMMIT)', q, re.I):
                moments[d].add(round(t * 2))
        p('half seconds with a write, a minute: ' + ', '.join('%s %.1f' % (d or '-', len(v) * 60 / span) for d, v in sorted(moments.items())))
        agg = collections.defaultdict(lambda: [0, 0, 0, collections.Counter(), 0])
        for ms, c, d, q in rows:
            a = agg[q]
            a[0] += 1
            a[1] += ms
            a[2] = max(a[2], ms)
            a[3][d] += 1
            a[4] += c in long_lived
        for title, col in (('BY TIME', 1), ('BY COUNT', 0)):
            p('\n' + title)
            for q, a in sorted(agg.items(), key=lambda kv: -kv[1][col])[:32]:
                p('%5.1f%% %8.1f s %6d x  max %6d ms  controller %3d%%  %s  %s' % (
                    100 * a[1] / tot, a[1] / 1000, a[0], a[2], 100 * a[4] / a[0],
                    ','.join('%s:%d' % x for x in a[3].most_common(3)), q[:900]))


main(*sys.argv[1:5])
