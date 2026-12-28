"""Compatibility helpers for the existing social login adapter."""
import subprocess

import time

BOX = "busybox:1.37.0"

def docker(*args, stdin=None, timeout=150):
    return subprocess.run(["docker", *args], stdin=stdin, stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, check=True, timeout=timeout).stdout.decode().strip()

def wait(check, seconds=150):
    end = time.monotonic() + seconds
    while True:
        try:
            if check():
                return
        except subprocess.CalledProcessError as exc:
            if exc.returncode == 137:
                raise
        if time.monotonic() >= end:
            raise RuntimeError("K3s readiness timeout")
        time.sleep(2)
