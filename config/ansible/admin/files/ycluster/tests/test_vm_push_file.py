"""Unit tests for the staged (atomic) guest file push.

`incus file push` truncates the destination before writing, so a push that
fails part-way (a full guest filesystem, a dying agent) leaves a truncated
file behind and still reports success. `_push_file` therefore stages the
content beside the target under a unique name and only renames it into place
once the guest reports the full length. The staged name must not be shared:
a launch and a concurrent key sync push the same target at once, and a common
`.new` path let the first `mv` win before the second could stat it.
"""

import unittest
from unittest import mock

from ycluster.utils import vm_manager as vm

PATH = "/home/ubuntu/.ssh/authorized_keys"
CONTENT = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIexample dev@desk\n"


class FakeIncus:
    def __init__(self, staged_size):
        self.staged_size = staged_size
        self.calls = []
        self.stat_path = None

    def __call__(self, *args, check=True, stdin=None, timeout=None):
        self.calls.append(args)
        if args[:4] == ("exec", "vm1", "--", "stat"):
            self.stat_path = args[6]
            return mock.Mock(returncode=0, stdout=f"{self.staged_size}\n")
        return mock.Mock(returncode=0, stdout="")

    def ran(self, *args):
        return any(call == args for call in self.calls)


def pushed_path(run):
    """The guest path `_push_file` handed to `incus file push`."""
    return run.call_args[0][0][4][len("vm1"):]


class PushFileTests(unittest.TestCase):
    def _run(self, staged_size, content=CONTENT):
        incus = FakeIncus(staged_size)
        with mock.patch.object(vm, "_incus", incus), \
             mock.patch.object(vm.subprocess, "run") as run:
            run.return_value = mock.Mock(returncode=0, stderr="")
            vm._push_file("vm1", PATH, content, "ubuntu")
            return incus, run

    def test_pushes_to_staged_path_then_renames(self):
        incus, run = self._run(len(CONTENT.encode()))
        staged = pushed_path(run)
        self.assertEqual(run.call_args[0][0][4], f"vm1{staged}")
        self.assertEqual(incus.stat_path, staged)
        self.assertTrue(incus.ran("exec", "vm1", "--", "mv", "-f", staged, PATH))

    def test_stages_under_a_unique_path_per_push(self):
        _, first = self._run(len(CONTENT.encode()))
        _, second = self._run(len(CONTENT.encode()))
        self.assertTrue(pushed_path(first).startswith(PATH + ".new."))
        self.assertNotEqual(pushed_path(first), pushed_path(second))

    def test_never_pushes_straight_to_target(self):
        _, run = self._run(len(CONTENT.encode()))
        self.assertNotEqual(run.call_args[0][0][4], f"vm1{PATH}")
        self.assertNotEqual(pushed_path(run), PATH)

    def test_short_write_leaves_target_untouched(self):
        with self.assertRaises(RuntimeError) as ctx:
            self._run(0)
        self.assertIn("left " + PATH + " untouched", str(ctx.exception))

    def test_short_write_discards_staged_file(self):
        incus = FakeIncus(0)
        with mock.patch.object(vm, "_incus", incus), \
             mock.patch.object(vm.subprocess, "run",
                               return_value=mock.Mock(returncode=0, stderr="")) as run:
            with self.assertRaises(RuntimeError):
                vm._push_file("vm1", PATH, CONTENT, "ubuntu")
            staged = pushed_path(run)
        self.assertTrue(incus.ran("exec", "vm1", "--", "rm", "-f", staged))
        self.assertFalse(incus.ran("exec", "vm1", "--", "mv", "-f", staged, PATH))

    def test_failed_push_raises(self):
        with mock.patch.object(vm, "_incus") as incus, \
             mock.patch.object(vm.subprocess, "run",
                               return_value=mock.Mock(returncode=1, stderr="boom")):
            with self.assertRaises(RuntimeError) as ctx:
                vm._push_file("vm1", PATH, CONTENT, "ubuntu")
        self.assertIn("boom", str(ctx.exception))
        self.assertFalse(
            any(call[:4] == ("exec", "vm1", "--", "mv") for call in incus.call_args_list))

    def test_multibyte_content_sized_in_bytes(self):
        body = "ssh-ed25519 AAAA key\u00e9\n"
        incus, run = self._run(len(body.encode()), content=body)
        self.assertTrue(incus.ran("exec", "vm1", "--", "mv", "-f",
                                  pushed_path(run), PATH))


if __name__ == "__main__":
    unittest.main()
