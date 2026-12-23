"""A suite that keeps one CPU busy for a few seconds, for "flakefleet bench".

pytest does not collect this file by itself, because its name does not start
with "test_".
"""


def test_busy():
    total = 0
    for i in range(50_000_000):
        total += i
    assert total == 1_249_999_975_000_000
