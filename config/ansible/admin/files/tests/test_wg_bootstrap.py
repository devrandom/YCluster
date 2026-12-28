"""Tests for the Linux wg-bootstrap template helpers."""

import os
import subprocess
import tempfile
import unittest

import jinja2

_HERE = os.path.dirname(os.path.abspath(__file__))
_TEMPLATES = os.path.join(os.path.dirname(_HERE), "templates")


def _render(name):
    env = jinja2.Environment(loader=jinja2.FileSystemLoader(_TEMPLATES))
    return env.get_template(name).render(
        api_server="http://10.0.0.53",
        ssh_key_content="ssh-ed25519 AAAA test")


def _extract_function(rendered, name):
    lines = rendered.splitlines()
    start = next(i for i, l in enumerate(lines)
                 if l.strip() == "%s() {" % name)
    end = next(i for i in range(start + 1, len(lines)) if lines[i] == "}")
    return "\n".join(lines[start:end + 1]) + "\n"


class WgConfKeyExtractionTest(unittest.TestCase):
    def _extract(self, conf_text):
        func = _extract_function(_render("wg-bootstrap.sh.j2"),
                                 "wg_conf_private_key")
        with tempfile.NamedTemporaryFile("w", suffix=".conf",
                                         delete=False) as f:
            f.write(conf_text)
            path = f.name
        try:
            script = "set -euo pipefail\n%s\nwg_conf_private_key %s\n" % (
                func, path)
            p = subprocess.run(["bash", "-c", script], capture_output=True,
                               text=True)
            self.assertEqual(p.returncode, 0, p.stderr)
            return p.stdout.rstrip("\n")
        finally:
            os.unlink(path)

    def test_preserves_base64_padding(self):
        # wg private keys are base64 and end in "="; splitting on every "="
        # truncates the key and `wg pubkey` then rejects it.
        key = "uK6Q/Kq3h0Zl1aQv0i2b9cX3cD4eF5gH6iJ7kL8mN9o="
        conf = (
            "[Interface]\n"
            "PrivateKey = %s\n"
            "Address = 10.0.1.50/32\n"
            "\n"
            "[Peer]\n"
            "PublicKey = whatever=\n"
            "AllowedIPs = 10.0.0.0/24, 10.0.1.0/24\n" % key)
        self.assertEqual(self._extract(conf), key)

    def test_only_privatekey_line(self):
        key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
        self.assertEqual(
            self._extract("[Interface]\nPrivateKey = %s\n" % key), key)


class WgBootstrapSyntaxTest(unittest.TestCase):
    def test_rendered_script_parses(self):
        rendered = _render("wg-bootstrap.sh.j2")
        with tempfile.NamedTemporaryFile("w", suffix=".sh",
                                         delete=False) as f:
            f.write(rendered)
            path = f.name
        try:
            p = subprocess.run(["bash", "-n", path], capture_output=True,
                               text=True)
        finally:
            os.unlink(path)
        self.assertEqual(p.returncode, 0, p.stderr)


if __name__ == "__main__":
    unittest.main()
