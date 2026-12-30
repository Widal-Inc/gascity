# right_pair.py FILE: for a measurement only. FILE is test/acceptance/helpers/bd_schema_parity.go. The test program refuses a bd whose database
# layout is not the one of the beads library in the test program itself. Here the gc under test comes from outside and brings a library of its own,
# so the check compares bd with that one: GC_PROOF_SCHEMA is the layout number of the library inside the gc under test. The check itself stays.
import sys

path = sys.argv[1]
s = open(path).read()
old = "\tlibVersion := schema.LatestVersion()\n"
new = old + '''	if v, err := strconv.Atoi(os.Getenv("GC_PROOF_SCHEMA")); err == nil {
		libVersion = v // the library inside the gc under test, which this test program did not build
	}
'''
assert s.count(old) == 1, s.count(old)
open(path, "w").write(s.replace(old, new))
print("the pair check reads GC_PROOF_SCHEMA now")
