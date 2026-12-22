"""Tests with known failure rates, used to check what FlakeFleet reports."""

import random


def test_stable():
    assert 1 + 1 == 2


def test_flaky_5_percent():
    assert random.random() >= 0.05


def test_flaky_20_percent():
    assert random.random() >= 0.20


def test_broken():
    assert 1 + 1 == 3
