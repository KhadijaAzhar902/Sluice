"""API key generation. Must match the Go gateway: prefix, alphabet and SHA-256 hex."""

import hashlib
import secrets

PREFIX = "sk-sluice-"
ALPHABET = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"


def generate() -> str:
    return PREFIX + "".join(secrets.choice(ALPHABET) for _ in range(32))


def hash_key(key: str) -> str:
    return hashlib.sha256(key.encode()).hexdigest()


def display_prefix(key: str) -> str:
    """The first characters after the prefix, enough to recognise a key in lists."""
    return key[: len(PREFIX) + 6]
