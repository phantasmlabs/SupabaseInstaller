"""Compatibility helpers for the existing social login adapter."""
import compute_nodes as nodes

def require(condition, message):
    if not condition:
        raise ValueError(message)

def unique(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs), "duplicate policy field")
    return result

def pin(worker):
    return worker["name"], worker["ip"], worker["uid"]
