#!/usr/bin/env python3
"""Tests for scripts/leaptls.py. Run: python3 scripts/test_leaptls.py

The SPKI pin is checked against internal/api/testdata, whose pin was
computed by openssl alone — the same pair the Go side tests against, so
Go, Python and curl agree on what a pin is.
"""

import os
import ssl
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import leaptls  # noqa: E402

HERE = os.path.dirname(os.path.abspath(__file__))
FIXTURE_CERT = os.path.join(HERE, "..", "internal", "api", "testdata", "pin-fixture-cert.pem")
FIXTURE_PIN = os.path.join(HERE, "..", "internal", "api", "testdata", "pin-fixture-cert.pin")


def fixture_pin():
    with open(FIXTURE_PIN) as f:
        return f.read().strip()


class SPKIPin(unittest.TestCase):
    def test_matches_openssl(self):
        self.assertEqual(leaptls.pin_from_cert_file(FIXTURE_CERT), fixture_pin())

    def test_garbage_is_an_error_not_a_pin(self):
        for bad in (b"", b"\x02\x01\x00", b"\x30\x05\x30\x03\x02\x01"):
            with self.assertRaises((leaptls.PinError, IndexError)):
                leaptls.spki_pin(bad)


class ResolvePin(unittest.TestCase):
    def setUp(self):
        self._env = os.environ.pop("LEAP_TLS_PIN", None)

    def tearDown(self):
        os.environ.pop("LEAP_TLS_PIN", None)
        if self._env is not None:
            os.environ["LEAP_TLS_PIN"] = self._env

    def test_order_explicit_env_file(self):
        os.environ["LEAP_TLS_PIN"] = "sha256//ENV"
        self.assertEqual(leaptls.resolve_pin("sha256//ARG", FIXTURE_CERT), "sha256//ARG")
        self.assertEqual(leaptls.resolve_pin(None, FIXTURE_CERT), "sha256//ENV")
        del os.environ["LEAP_TLS_PIN"]
        self.assertEqual(leaptls.resolve_pin(None, FIXTURE_CERT), fixture_pin())

    def test_no_pin_anywhere_fails_closed(self):
        with self.assertRaises(leaptls.PinError):
            leaptls.resolve_pin(None, os.path.join(tempfile.gettempdir(), "absent-leap-cert.pem"))

    def test_rejects_malformed_pin(self):
        with self.assertRaises(leaptls.PinError):
            leaptls.resolve_pin("4exKYb9EQwM0", None)


class SplitAPI(unittest.TestCase):
    def test_forms(self):
        self.assertEqual(leaptls.split_api("192.0.2.10:18080"), ("192.0.2.10", 18080, ""))
        self.assertEqual(leaptls.split_api("https://127.0.0.1:18080/"), ("127.0.0.1", 18080, ""))

    def test_refuses_plain_http(self):
        with self.assertRaises(leaptls.PinError):
            leaptls.split_api("http://127.0.0.1:18080")


if __name__ == "__main__":
    unittest.main(verbosity=1)
