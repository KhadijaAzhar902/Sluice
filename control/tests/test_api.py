import hashlib

from sluice_control import keys as keygen


def test_key_format_matches_the_gateway():
    # The Go gateway hashes keys with SHA-256 hex (auth.Hash); both sides must agree.
    assert keygen.hash_key("sk-sluice-dev") == hashlib.sha256(b"sk-sluice-dev").hexdigest()
    assert len({keygen.generate() for _ in range(100)}) == 100
