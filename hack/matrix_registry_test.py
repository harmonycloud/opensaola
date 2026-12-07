"""Regression cases for missing private access versus erroneous package image tags."""
import unittest
from matrix_registry import classify, public_message


class RegistryCauseTest(unittest.TestCase):
    def test_diagnostic_keeps_endpoint_without_credentials(self):
        self.assertEqual(public_message('Get "https://user:password@registry.test/token?token=secret": EOF'),
                         'Get "https://registry.test/token?[redacted]": EOF')

    def test_pull_evidence(self):
        for msg, expected in [
            ("Failed to authorize: 401 Unauthorized", "registry-authentication"),
            ("failed to fetch oauth token: 403 Forbidden", "registry-authentication"),
            ("dial tcp: lookup registry.internal: no such host", "registry-network"),
            ("dial tcp: i/o timeout", "registry-network"),
            ('failed to do request: Head "https://registry.example/v2/db/manifests/1": EOF', "registry-network"),
            ("failed to unpack layer: unexpected EOF", None),
            ("manifest unknown", None),
            ("manifest not found", None),
            ("404 Not Found", None),
            ("ErrImagePull", None),
            ("ImagePullBackOff", None),
            ("no matching manifest for linux/arm64", None),
        ]:
            with self.subTest(message=msg):
                self.assertEqual(classify(msg), expected)


if __name__ == "__main__":
    unittest.main()
