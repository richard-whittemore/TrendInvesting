"""The adapter and the engine hold one frame limit.

ADR 0014 sets 1 MiB as the limit. Each side holds it as a constant,
transport.DefaultMaxFrameBytes in Go and engine_client.MAX_FRAME_BYTES here,
and this test keeps the two equal. If they differed, the adapter could send
an input the engine refuses, or refuse one the engine would take.
"""
import re
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import engine_client  # noqa: E402

repo = Path(__file__).resolve().parents[3]


def go_frame_limit():
    """The value of transport.DefaultMaxFrameBytes, written as a shift (1 << 20)."""
    text = (repo / "transport/frame.go").read_text()
    m = re.search(r"^const DefaultMaxFrameBytes = (\d+) << (\d+)$", text, re.M)
    if not m:
        raise AssertionError("DefaultMaxFrameBytes not found as a shift in transport/frame.go")
    return int(m.group(1)) << int(m.group(2))


class FrameLimitTest(unittest.TestCase):
    def test_the_adapter_and_the_engine_hold_the_same_limit(self):
        self.assertEqual(engine_client.MAX_FRAME_BYTES, go_frame_limit())


if __name__ == "__main__":
    unittest.main()
