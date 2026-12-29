"""Conservative UTC cost estimates. Amounts are in cents, not cloud invoices."""
import calendar
import math
import time


def _month(now):
    return time.strftime("%Y-%m", time.gmtime(now))


def _start(now):
    t = time.gmtime(now)
    return calendar.timegm((t.tm_year, t.tm_mon, 1, 0, 0, 0))


def next_reservation(rate, now):
    """Reserve through the next UTC month boundary, rounding up to a whole cent."""
    return math.ceil((_start(_start(now) + 32 * 86400) - now) * rate / 3600)


def current(data, rate, now):
    month = _month(now)
    if data["month"] > month:
        raise ValueError("clock moved backwards")
    if data["month"] == month:
        return data["reserved"], data.get("estimatedCents", 0)
    # An unresolved create must not disappear from the next month's view.
    pending = data.get("pending")
    count = len(data["workers"]) + int(bool(pending and pending["action"] in
                                          ("creating", "provisioning", "joining")))
    return count * next_reservation(rate, _start(now)), 0


def _cost(start, end, rate):
    if start > end:
        raise ValueError("clock moved backwards")
    return max(1, math.ceil((end - start) * rate / 3600))


def _audit(data, event):
    data["settlements"] = (data.get("settlements", []) + [event])[-100:]


def settle(data, worker, rate, now):
    """Called only on the removing-complete transition, in that same checkpoint."""
    if "started" not in worker:
        return  # unknown historical worker, keep the hold
    reserved, estimated = current(data, rate, now)
    start = max(worker["started"], _start(now))
    if start == _start(now) and _month(worker["started"]) != _month(now):
        hold = next_reservation(rate, start)
    else:
        hold = worker.get("heldCents", rate * 744)
    charge = _cost(start, now, rate)
    if reserved < estimated + hold:
        return  # insufficient evidence to clear this hold
    data.update(month=_month(now), reserved=reserved - hold + charge, estimatedCents=estimated + charge)
    _audit(data, dict(name=worker["name"], operation=worker["operation"], started=start, at=now,
                      heldCents=hold, estimatedCents=charge, hourlyCents=rate))


def migrate(pool, now):
    """Reconcile old full-month reservations once, only from complete serial cycles.

    Pre-ESS-policy cold-start ledgers changed from operation name to node
    name at joining. Never guess at parallel, partial, or truncated histories.
    """
    data = pool.data
    if ("estimatedCents" in data or not data["reserved"] or data["month"] != _month(now)
            or data["workers"] or data["pending"] or not pool.group):
        return False
    rate = pool.cfg["ecs"]["maxHourlyCents"]
    hold = 744 * rate
    phase = None
    cycles = []
    last = _start(now)
    for e in data["events"]:
        at, action, name = e["at"], e["action"], e["name"]
        if at < _start(now):
            continue
        if not last <= at <= now:
            return False
        last = at
        if action == "creating":
            if phase:
                return False
            started, operation, phase = at, name, "creating"
        elif action == "provisioning":
            if phase != "creating" or operation != name:
                return False
            phase = "provisioning"
        elif action == "joining":
            if phase != "provisioning":
                return False
            node, phase = name, "joining"
        elif action == "removing-complete":
            if phase != "joining" or name != node:
                return False
            cycles.append(dict(name=node, operation=operation, started=started, at=at,
                               heldCents=hold, estimatedCents=_cost(started, at, rate), hourlyCents=rate))
            phase = None
    if phase or len(cycles) * hold != data["reserved"]:
        return False
    # The dedicated group must agree with the complete release journal.
    pool.group.check_inventory([])
    if pool.group.check_group()["TotalCapacity"] != 0:
        return False
    total = sum(c["estimatedCents"] for c in cycles)
    for cycle in cycles:
        _audit(data, cycle)
    data.update(legacyHeldCents=data["reserved"], estimatedCents=total, reserved=total,
                revision=data.get("revision", 0) + 1)
    pool.event("ess-reconciled", {"name": pool.app}, now)
    return True
