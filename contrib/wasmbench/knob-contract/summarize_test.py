from summarize import paired_delta, threshold


def test_threshold_does_not_extrapolate():
    points = [(0, 0), (20, 0.1), (40, 0.15)]
    assert threshold(points, 0.05) == 10
    assert threshold(points, 0.2) is None


def test_delta_uses_sample_pairs():
    a = {"samples": [5, 8, 10]}
    b = {"samples": [2, 7, 3]}
    assert paired_delta(a, b) == 3
