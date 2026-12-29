"""Ordered Elastic HA deployment shared by Manager and the installer."""
import time
import ssh_deploy as ssh


def check(condition, message):
    if not condition:
        raise ssh.CheckFailure(message)


def ready_for(roles, live):
    check(live.get("available") and not live.get("witness") and (
        (roles == ["mixed", "witness"] and live["phase"] == "single" and not live.get("standby"))
        or (roles == ["witness"] and live["phase"] == "awaiting-witness"
            and live.get("synchronous") and live.get("standby"))),
        "Start with a healthy single server or a verified synchronous mixed node.")
    check(live.get("entry", {}).get("phase") == "available",
          "Configure the project HTTPS certificate and ingress binding before deploying Elastic HA.")


def deploy(roles, join, status, entry, progress):
    live = status()
    ready_for(roles, live)
    if roles[0] == "mixed":
        progress("mixed", "Joining the mixed node and verifying synchronous replication.")
        peer = join("mixed")
        live = status()
        ready_for(["witness"], live)
        check(peer["name"] == live["standby"], "The synchronous standby identity changed.")
    standby = live["standby"]
    progress("witness", "Joining the witness and verifying automatic failover.")
    witness = join("witness")

    def protected():
        state = status()
        check(state["phase"] == "protected" and state.get("automatic") and state.get("synchronous")
              and state.get("witness") == witness["name"] and state.get("standby") == standby,
              "Verify the witness, synchronous standby and automatic failover before deploying ingress.")
        return state.get("entry", {}).get("phase")

    progress("entry", "Deploying HAProxy and checking the authenticated HTTPS gateways.")
    phase = protected()
    submitted = phase == "available"
    if submitted:
        check(entry(witness["uid"]) is True, "Ingress deployment was not confirmed.")
        phase = protected()
    deadline = time.monotonic() + 300
    # Pods may become Ready before HAProxy observes both healthy gateways.
    # Wait only on our own rollout and recheck replication on every sample.
    while (phase == "deploying" or (submitted and phase == "degraded")) and time.monotonic() < deadline:
        time.sleep(3)
        phase = protected()
    check(phase == "ready", "Check ingress health and retry ingress deployment on the existing cluster.")
    progress("complete", "Synchronous replication, automatic failover and ingress verified.")
    return witness
