"""Provider contract for managed groups with asynchronous scaling activities."""
from abc import ABC, abstractmethod


class ScalingGroup(ABC):
    @abstractmethod
    def check_inventory(self, workers):
        """Reject unknown or missing members before reserving capacity."""

    @abstractmethod
    def quote(self):
        """Validate the group and return an upper hourly price in cents."""

    @abstractmethod
    def submit(self, operation):
        """Idempotently request one worker and return a stable activity ID."""

    @abstractmethod
    def resolve(self, activity):
        """Return the new instance ID, or None while pending."""

    @abstractmethod
    def node_name(self, ident):
        """Return the hostname expected on the provisioned instance."""

    @abstractmethod
    def inspect_worker(self, worker):
        """Verify group membership and instance ownership before joining or removal."""

    @abstractmethod
    def remove_worker(self, worker):
        """Remove only the drained member. Return True after disappearance."""
