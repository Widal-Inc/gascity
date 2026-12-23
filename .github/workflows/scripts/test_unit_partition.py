"""Coverage and failure cases for the fork-local Bazel unit lanes."""

import json
import unittest

from unit_partition import verify


def events(patterns, labels, execute=False):
    yield {"id": {"pattern": {"pattern": patterns}}, "expanded": {},
           "children": [{"targetConfigured": {"label": label}} for label in labels]}
    for label in labels:
        for aspect in ("", "ValidateTarget"):
            target = {"label": label, "aspect": aspect}
            completed = dict(target, configuration={"id": "cfg"})
            test = not aspect and label.endswith("_test")
            yield {"id": {"targetConfigured": target},
                   "children": [{"targetCompleted": completed}],
                   "configured": {"testSize": "MEDIUM"} if test else {}}
            if execute:
                yield {"id": {"targetCompleted": completed}, "completed": {"success": True}}
                if test:
                    yield {"id": {"testSummary": completed}, "testSummary": {"overallStatus": "PASSED"}}
    yield {"id": {"buildFinished": {}}, "finished": {"exitCode": {"name": "SUCCESS"}}}


def lines(records):
    return map(json.dumps, records)


class PartitionTest(unittest.TestCase):
    def setUp(self):
        self.cmd = ["//cmd:a_test", "//cmd/sub:lib"]
        self.rest = ["//:format_test", "//cmdkit:lib"]
        self.full = list(events(["//..."], self.cmd + self.rest))
        self.actual = list(events(["//cmd/..."], self.cmd, True))

    def check(self, actual, full=None):
        return verify("unit", lines(self.full if full is None else full), lines(actual))

    def test_complementary_partitions(self):
        rest = events(["//...", "-//cmd/..."], self.rest, True)
        self.assertEqual(self.check(self.actual), verify("unit-rest", lines(self.full), lines(rest)))

    def test_each_record_required_exactly_once(self):
        for rows in (self.full, self.actual):
            for i, row in enumerate(rows):
                for mutation in (rows[:i] + rows[i+1:], rows + [row]):
                    with self.subTest(event=row), self.assertRaises(ValueError):
                        if rows is self.full:
                            self.check(self.actual, mutation)
                        else:
                            self.check(mutation)

    def test_reject_wrong_membership(self):
        for labels in ([], self.cmd[:1], self.cmd + self.rest, self.rest, self.cmd * 2):
            with self.subTest(labels=labels), self.assertRaises(ValueError):
                self.check(events(["//cmd/..."], labels, True))

    def test_reject_bad_evidence(self):
        for before, after in (("SUCCESS", "BUILD_FAILURE"), ("PASSED", "TIMEOUT"),
                              ("cfg", "other"), ("//cmd/...", "//..."), ("true", "false")):
            with self.subTest(before=before), self.assertRaises(ValueError):
                verify("unit", lines(self.full), (s.replace(before, after) for s in lines(self.actual)))


if __name__ == "__main__":
    unittest.main()
