"""JSON field names in engine replies and Flex ledgers (ADR 0014, internal/event decodeFlexObject)."""
import json
import sys
import unittest
from pathlib import Path

adapter_dir = str(Path(__file__).resolve().parents[1])
if adapter_dir not in sys.path:
    sys.path.insert(0, adapter_dir)

from json_names import stated_once


class JsonNamesTests(unittest.TestCase):
    def test_a_repeated_name_raises_value_error_at_any_depth(self):
        for text in ('{"x":1,"x":2}', '{"outer":{"x":1,"x":2}}', '{"items":[{"x":1,"x":2}]}'):
            with self.subTest(text=text):
                with self.assertRaisesRegex(ValueError, "^a field is stated twice$"):
                    json.loads(text, object_pairs_hook=stated_once)


if __name__ == "__main__":
    unittest.main()
