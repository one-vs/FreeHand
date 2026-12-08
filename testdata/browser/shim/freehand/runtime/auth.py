import os
from pathlib import Path


def home() -> Path:
    return Path(os.environ["FREEHAND_HOME"])


def google_installed() -> bool:      # a name tests patch; the binary decides this on its own
    return False
