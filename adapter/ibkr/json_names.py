"""JSON object names in engine replies (ADR 0014) and Flex ledgers (internal/event decodeFlexObject)."""


def stated_once(pairs):
    """Build one object for json.loads' object_pairs_hook, raising ValueError on a repeated name.

    json.loads otherwise keeps the last value, while engine_client._member finds the first for the payload hash
    (event.Envelope.Validate). The engine's Flex decoders refuse repeats in all three ledgers. Names differing
    in case are distinct here. The Flex reader checks their spelling separately.
    """
    stated = dict(pairs)
    if len(stated) != len(pairs):
        raise ValueError("a field is stated twice")
    return stated
