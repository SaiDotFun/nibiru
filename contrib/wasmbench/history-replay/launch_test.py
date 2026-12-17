import os
import socket
import subprocess
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory

from launch import listener_inode, mapped_library, verify_listener


@unittest.skipUnless(Path("/proc/net/tcp").exists(), "requires Linux procfs")
class ProcessChecks(unittest.TestCase):
    def test_rejects_listener_in_another_process(self):
        with socket.socket() as listener, subprocess.Popen(["sleep", "30"]) as other:
            listener.bind(("127.0.0.1", 0))
            listener.listen()
            port = listener.getsockname()[1]
            inode = listener_inode(port)
            self.assertIsNotNone(inode)
            try:
                verify_listener(Path(f"/proc/{os.getpid()}"), port, inode)
                with self.assertRaisesRegex(ValueError, "does not own the loopback listener"):
                    verify_listener(Path(f"/proc/{other.pid}"), port, inode)
            finally:
                other.terminate()

    def test_rejects_library_not_mapped_by_process(self):
        with TemporaryDirectory() as tmp:
            library = Path(tmp, "libwasmvm.x86_64.so")
            library.touch()
            with self.assertRaisesRegex(ValueError, "no libwasmvm"):
                mapped_library(Path(f"/proc/{os.getpid()}"), library)


if __name__ == "__main__":
    unittest.main()
