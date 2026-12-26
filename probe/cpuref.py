# cpuref.py: how fast this machine's cores are, in CPU seconds for a fixed piece of work, so runs on different machines compare.
import hashlib
import time


def loop():
    n = 0
    for i in range(12_000_000):
        n = (n * 31 + i) & 0xFFFFFFFF
    return n


def sha():
    b = bytes(1 << 20)
    h = hashlib.sha256()
    for _ in range(1500):
        h.update(b)
    return h.hexdigest()


for name, f in (('loop', loop), ('sha256 of 1.5 GiB', sha)):
    best = min((lambda a: (f(), time.process_time() - a)[1])(time.process_time()) for _ in range(3))
    print('reference %s: %.2f CPU s' % (name, best))
