"""Test-only handoff to the read-only account state helper (ADR 0030 §5)."""
import json
import subprocess

import relay


def read_state(helper, recording_format, path, input_sequence):
    """Return the requested state or raise ResolveRefused with the helper's diagnostic.

    A refusal returns no state or fallback (ADR 0030 §5).
    """
    try:
        result = subprocess.run([helper, recording_format, path, str(input_sequence)],
                                capture_output=True, timeout=10)
        if result.returncode:
            refusal = json.loads(result.stderr)
            raise relay.ResolveRefused(f"{refusal['file']}: {refusal['error']}")
        return json.loads(result.stdout)
    except (OSError, subprocess.TimeoutExpired, json.JSONDecodeError) as error:
        raise relay.ResolveRefused(f"{path}: {error}") from error
