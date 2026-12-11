"""Keep demo sessions and task snapshots within one agent process."""

from harnest import lifecycle
from harnest.store import MemoryStore


@lifecycle.storage.sessions
@lifecycle.storage.checkpoints
def state_store():
    """Share one store across session and checkpoint ownership."""
    return MemoryStore()
