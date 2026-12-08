"""Names the tests patch. The binary has its own copies, which a patch here cannot reach: tests that depend on
such a patch are marked `inprocess` (see conftest)."""
WARM = False
_models_seen: dict = {}


def _fetch_models(cfg):
    return []
