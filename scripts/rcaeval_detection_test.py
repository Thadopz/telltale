import unittest

from rcaeval_detection import grade


class GradingTest(unittest.TestCase):
    def test_first_trigger_across_all_services(self):
        row = dict(
            case="case", repetition="1", root_cause_service="checkout",
            fault="delay", inject_time="300", n_metrics="4",
        )
        result = dict(
            Start=0, Metrics=4, Persistence=3, Error="", incomplete=True, skipped=1,
            floor_fallback=False, first_trigger="1970-01-01T00:05:00Z",
            candidates=[dict(service="checkout", triggered_at="1970-01-01T00:06:00Z")],
        )
        early = grade(result, row, True, "")
        self.assertTrue(early["early"])
        self.assertFalse(early["detected"] or early["top1"] or early["top3"])
        control = grade(result, row, False, "")
        self.assertTrue(control["fp"])
        self.assertFalse(control["early"] or control["detected"])
        result["first_trigger"] = "1970-01-01T00:06:00Z"
        hit = grade(result, row, True, "")
        self.assertTrue(hit["detected"] and hit["top1"] and hit["top3"] and hit["gap"])


if __name__ == "__main__":
    unittest.main()
