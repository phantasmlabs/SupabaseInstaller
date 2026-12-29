"""Opt-in two-data-node starter policy. The witness never receives user workloads."""
from ecs import require

LIMITS = {"a": (2,4096), "b": (2,2048), "w": (1,1024), "c": (2,4096)}


def can_promote(armed, live, fenced, majority):
    require(armed and fenced is True and majority is True, "no synchronous sample, fence or quorum")
    require(armed["primary"] != armed["standby"] and armed["standby"] == live["standby"]
            and armed["system"] == live["system"], "standby changed")
    require(live["recovery"] is True and live["connected"] is False and live["paused"] is False
            and live["replay"] >= live["received"] >= armed["floor"] > 0,
            "standby not caught up")
    return True
