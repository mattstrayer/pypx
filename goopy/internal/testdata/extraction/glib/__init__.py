"""A small library that uses each docstring style."""

from typing import TYPE_CHECKING

from _gcore.engine import Engine, run
from .google_style import fetch
from .numpy_style import add, transpose, unique
from .sphinx_style import get

if TYPE_CHECKING:
    from _gcore.engine import Job

__all__ = ["Engine", "run", "fetch", "add", "transpose", "unique", "get", "VERSION"]

VERSION = "1.0"
"""The library version."""
