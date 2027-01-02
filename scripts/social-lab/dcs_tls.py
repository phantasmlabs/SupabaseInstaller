"""Disposable mTLS material and fault checks for this run's private etcd only."""
import base64
import json
from pathlib import Path
import re
import subprocess
import time

from fixture import DCS, NODES, WRITERS, Failure
from scenarios import TTL, _staged_rows, _strict_policy, require, wait
from seat_load import reconcile, writing

ROOT = Path(__file__).resolve().parents[2]
DIR = "/opt/lab/tls/"
ETCD_FILES = {"server.crt", "server.key", "client-ca.crt", "peer-ca.crt", "peer.crt", "peer.key",
              "gateway.crt", "gateway.key"}
CLIENT_FILES = {"client.crt", "client.key", "server-ca.crt"}
CLIENT = ["--cacert", DIR + "server-ca.crt", "--cert", DIR + "client.crt", "--key", DIR + "client.key"]


def _unique(items):
    result = dict(items)
    require(len(items) == len(result), "duplicate TLS fixture field")
    return result


def _decode(raw):
    """Only known roles and fixed filenames may enter the per-container tar."""
    try:
        files = json.loads(raw, object_pairs_hook=_unique)
        require(isinstance(files, dict) and set(files) == {*NODES, *DCS, "probe", "rejoin-a"}, "unexpected TLS roles")
        seen = set()
        for role, group in files.items():
            expected = ETCD_FILES if role in DCS else CLIENT_FILES
            require(isinstance(group, dict) and set(group) == expected, "unexpected TLS file set")
            for name, encoded in group.items():
                content = base64.b64decode(encoded, validate=True)
                private = name.endswith(".key")
                kind = b"PRIVATE KEY" if private else b"CERTIFICATE"
                require(len(content) < 8192 and content.startswith(b"-----BEGIN " + kind + b"-----\n")
                        and content.endswith(b"-----END " + kind + b"-----\n")
                        and content.count(b"-----BEGIN") == 1, "malformed TLS input")
                if private:
                    require(content not in seen, "private key reused across roles")
                    seen.add(content)
                group[name] = content
        return files
    except (ValueError, TypeError, RecursionError):
        raise Failure("invalid TLS input") from None


class DCSTLS:
    # Only files destined for a single service enter its container. The
    # certificate directory is outside all nine persistent database volumes.
    setup = "chown postgres:postgres /opt/lab/tls /opt/lab/tls/*\nchmod 700 /opt/lab/tls\n"

    def __init__(self, scope, workspace=False):
        self.directory = "/run/supabase-ha/tls/" if workspace else DIR
        if workspace:
            self.setup = self.setup.replace(DIR.rstrip("/"), self.directory.rstrip("/"))
        require(re.fullmatch("sbi-ha-[a-f0-9]{32}", scope), "invalid certificate scope")
        result = subprocess.run(["go", "run", "-buildvcs=false", "./scripts/social-lab/tlsfixture", scope],
                                cwd=ROOT, stdout=subprocess.PIPE, check=True, timeout=120)
        self._files = _decode(result.stdout)

    def files(self, role):
        require(role in self._files, "unrecognized or repeated TLS recipient")
        directory = DIR if role == "probe" else self.directory
        return {directory.lstrip("/") + name: data for name, data in self._files.pop(role).items()}

    @staticmethod
    def request(d, member, path, body=None):
        require(member in DCS and path in ("health", "v3/kv/range", "v3/maintenance/status"),
                "unexpected etcd request")
        args = ["-d", json.dumps(body)] if body is not None else []
        return d.run("probe", "curl", "-fsS", "--max-time", "2", *CLIENT,
                     "https://" + member + ":2379/" + path, *args, timeout=4, optional=True)


def raft(lab, members):
    """Require every surviving voter to agree on the elected member and term."""
    ids = {}
    votes = set()
    for member in members:
        raw = lab.dcs_request(member, "v3/maintenance/status", {})
        if not raw:
            return None
        try:
            data = json.loads(raw)
            header = data["header"]
            ident = int(header["member_id"])
            vote = int(header["cluster_id"]), int(data.get("leader", 0)), int(data["raftTerm"])
        except (TypeError, ValueError, KeyError):
            raise Failure("unexpected etcd status") from None
        require(ident > 0 and ident not in ids, "duplicate etcd member")
        ids[ident] = member
        votes.add(vote)
    if len(votes) != 1:
        return None
    cluster, elected, term = votes.pop()
    if elected not in ids or not cluster or not term:
        return None
    return cluster, ids[elected], term, ids


def _transport(d, source, url, flags, expected):
    # Require the precise rejection, not a timeout or a Docker/DNS failure.
    # HTTP/1.1 also works on etcd's peer-only /version listener.
    raw = d.run(source, "sh", "-c",
                'curl --http1.1 -sS --max-time 3 -o /dev/null -w "\\n%{http_code}\\n" "$@" 2>&1; echo $?',
                "curl", *flags, url, timeout=5)
    parts = raw.rsplit("\n", 2)
    require(len(parts) >= 2, "missing curl status")
    message, status, code = parts if len(parts) == 3 else ("", *parts)
    if expected == "accepted":
        require(code == "0" and status == "200", "missing TLS positive control")
        return
    require(status == "000" and code in ("35", "52", "55", "56", "60") and expected in message.lower(),
            "unexpected etcd transport result: " + expected)


def negative_checks(lab):
    for i, member in enumerate(DCS):
        other = DCS[(i + 1) % 3]
        endpoint = "https://" + member + ":2379/health"
        peer = "https://" + member + ":2380/version"
        peer_ca = ["--cacert", DIR + "peer-ca.crt"]
        peer_id = [*peer_ca, "--cert", DIR + "peer.crt", "--key", DIR + "peer.key"]
        wrong_id = [*peer_ca, "--cert", DIR + "gateway.crt", "--key", DIR + "gateway.key"]
        for phase in ("before", "after"):
            _transport(lab.d, "probe", endpoint, CLIENT, "accepted")
            _transport(lab.d, other, peer, peer_id, "accepted")
            if phase == "before":
                _transport(lab.d, "probe", "http://" + member + ":2379/health", [], "empty reply")
                _transport(lab.d, "probe", endpoint, CLIENT[:2], "certificate required")
                _transport(lab.d, "probe", endpoint,
                           [*CLIENT, "--connect-to", member + ":2379:" + other + ":2379"], "subject name")
                _transport(lab.d, other, peer, peer_ca, "certificate required")
                _transport(lab.d, other, peer, wrong_id, "unknown ca")
    lab.log("client and peer TLS rejection controls passed", checkedMembers=list(DCS))


def _account(lab, nodes, routes):
    check = _staged_rows(lab)
    wait("replicas to replay every acknowledged row", lambda: all(lab.sql(n, check, True) == "t" for n in nodes))
    require(all(lab.query(r, check) == "t" for r in routes), "writer routes disagree on committed IDs")


def _timeline(lab, node):
    return int(lab.sql(node, "SELECT left(pg_walfile_name(pg_current_wal_lsn()),8);"), 16)


def _domain_loss(lab, leader, compare_retries):
    """Lose seat A as a group. Keep the stopped primary's disks out of service."""
    d = lab.d
    failed = (NODES[0], DCS[0], WRITERS[0])
    live = NODES[1:]
    require(leader == NODES[0] and lab.stable(leader) and lab.majority(3), "invalid seat A baseline")
    _account(lab, NODES, WRITERS)
    before = _timeline(lab, leader)
    with writing(lab, leader, compare_retries) as window:
        winner, after, promoted, committed = _stop_seat(lab, failed, live, before, window)
    old = (lab.data[leader], lab.custom[leader])
    require(all(d.state(n) == "exited" for n in failed), "seat A returned during failover")

    # Retire the old container before allowing the fresh Patroni identity.
    d.discard(leader)
    d.act("start", DCS[0], WRITERS[0])
    wait("return of coordinator and router", lambda: lab.majority(3) and lab.routes(winner))
    lab.member(leader, source=winner, replacement=True, logical=False)
    require(all(prior != current and d.owned_volume(prior) and d.owned_volume(current)
                for prior, current in zip(old, (lab.data[leader], lab.custom[leader]))),
            "failed primary disk was reused")
    wait("seat A cloned on new disks as a standby", lambda: lab.stable(winner), limit=100)
    require(lab.role(leader) == "replica" and _timeline(lab, winner) == after, "unexpected role after rejoin")
    lab.write(WRITERS[0], "rejoined route")
    _account(lab, NODES, WRITERS)
    reconcile(lab)
    lab.report["seatLoss"] = dict(stoppedTogether=list(failed), promoted=winner, oldTimeline=before,
        newTimeline=after, observedReadyMs=promoted, firstCommitMs=committed, freshClone=True,
        oldDisksIsolated=True, rejoinedAsReplica=leader, confirmedRows=len(lab.writes))
    lab.log("replacement A joined as a standby on fresh volumes", writer=winner)
    return winner


def _stop_seat(lab, failed, live, before, window):
    d = lab.d
    started = time.monotonic()
    window["start"] = started
    d.act("kill", *failed)
    require(all(d.state(n) == "exited" for n in failed), "seat A is not fenced")
    window["fenced"] = time.monotonic()

    def elected():
        owner = lab.lock()
        roles = {n: lab.role(n) for n in live}
        require(list(roles.values()).count("primary") <= 1, "multiple surviving writers")
        if owner not in live or roles[owner] != "primary":
            return None
        standby = next(n for n in live if n != owner)
        if roles[standby] == "replica" and lab.sync(owner) == standby and lab.majority(2):
            if lab.routes(owner, (WRITERS[1], "writer")):
                return owner
        return None

    winner = wait("single synchronous writer on B or C", elected, limit=100)
    promoted = round((time.monotonic() - started)*1000)
    after = _timeline(lab, winner)
    require(after > before, "database timeline did not advance")
    _strict_policy(lab, winner)
    lab.write(WRITERS[1], "seat A offline")
    committed = round((time.monotonic() - started)*1000)
    _account(lab, live, (WRITERS[1], "writer"))
    lab.log("seat A down, surviving route committed", writer=winner, firstCommitMs=committed)
    return winner, after, promoted, committed


def exercise_quorum(lab, leader, compare_retries=False):
    from faults import quorum_window
    negative_checks(lab)
    cluster, old, term, voters = wait("etcd leader agreement", lambda: raft(lab, DCS), limit=20)
    remaining = tuple(member for member in DCS if member != old)
    started = time.monotonic()
    lab.d.act("kill", old)
    require(lab.d.state(old) == "exited", "etcd leader did not stop")
    live, new, next_term, ids = wait("new etcd leader", lambda: raft(lab, remaining), limit=35)
    require(live == cluster and next_term > term and new != old and
            ids == {k: v for k, v in voters.items() if v != old}, "unexpected etcd election")
    wait("stable database after etcd election", lambda: lab.stable(leader))
    lab.write(WRITERS[0], "etcd leader offline")
    committed = round((time.monotonic() - started)*1000)
    while time.monotonic() < started + TTL + 3:
        require(lab.lock() == leader and lab.role(leader) == "primary", "lost primary lease with two voters")
        time.sleep(1)
    require(lab.d.state(old) == "exited" and lab.stable(leader), "unstable two-voter cluster")
    lab.write(WRITERS[1], "etcd leader offline beyond lease TTL")
    _account(lab, NODES, WRITERS)
    lab.log("etcd leader replaced with two voters", stoppedVoter=old, elected=new, firstCommitMs=committed,
            observedMs=round((time.monotonic() - started)*1000), confirmedRows=len(lab.writes))
    lab.d.act("start", old)
    wait("all etcd voters rejoined", lambda: lab.majority(3) and raft(lab, DCS))
    primary = _domain_loss(lab, leader, compare_retries)
    winner = quorum_window(lab, primary)
    restored, _, _, final = wait("restored etcd membership", lambda: raft(lab, DCS))
    require(restored == cluster and voters == final, "etcd membership changed")
    standby = wait("restored synchronous standby", lambda: lab.sync(winner))
    _strict_policy(lab, winner)
    _account(lab, NODES, WRITERS)
    require(lab.stable(winner), "writer mismatch after quorum recovery")
    reconcile(lab)
    lab.report["seatLoad"]["verifiedAfterQuorumRecovery"] = True
    lab.report["dcsTLS"].update(clientAuth=True, peerAuth=True, checkedMembers=list(DCS),
        plaintextRejected=True, missingCertificateRejected=True, wrongPeerCARejected=True,
        wrongServerNameRejected=True, sameVoters=True, oldTerm=term, newTerm=next_term,
        stoppedLeader=old, newLeader=new, recoveredWriter=winner, confirmedRows=len(lab.writes))
    lab.report.update(confirmedRows=len(lab.writes), writer=winner, replicas=[n for n in NODES if n != winner],
                      synchronousStandby=standby, totalVolumes=len(lab.d.volumes))
    lab.log("authenticated quorum and all acknowledged rows restored", writer=winner, confirmedRows=len(lab.writes))
