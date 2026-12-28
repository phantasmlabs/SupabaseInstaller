"""Compatibility helpers for the existing social login adapter."""
import time

def wait(check):
    for _ in range(45):
        if check():
            return
        time.sleep(2)
    raise ValueError("replication convergence timed out")
