"""Read only the sealed historical receipts. Never issue approvals or change the journal."""
import hmac
import re

from installer_host import digest, need


# BGS's approved 5 -> 3 pool transition, witnessed before the maintenance
# handoff. Bind the signed intent, both complete states and all evidence.
# This is a receipt reader only. It cannot authorize a new topology plan.
_BGS_PAIR_SEAL = "a42af57885e12fafa42c736cde90ebeaf5c616fd4346082cfad825924f8075ad"


def paired_projection(before,after,review,evidence):
    return (review["name"]=="pair" and digest([review,before,after,evidence])==_BGS_PAIR_SEAL
            and review["references"][review["source"]]==evidence["source"])


# Only the independently reviewed BGS predecessor and its original assets.
# The seal covers the pre-upgrade writer, volume, units, grant, recovery
# point, controller, source references and both reviewed candidate specs.
_BGS_RETURN = "154272abf6faa197017a14db8f043b0f31ca6ef36f9cf0685ef90672db7b9afa"


def return_bound(review):
    fields = ("predecessor","origin","state","grant","recovery","controller","writer",
              "invariant","candidate","legacy","previousStart","source","references","rollback")
    return digest({k:review.get(k) for k in fields})==_BGS_RETURN


def original_candidate(review,evidence):
    from db_promote import _lsn
    old,new=review["controller"],evidence["controller"]
    if not (return_bound(review) and evidence["rollback"]==review["rollback"]
            and evidence["configUID"]==review["rollback"]["sourceUID"]
            and evidence["candidate"]==review["legacy"]
            and evidence["started"]>=review["previousStart"]):
        return False
    if new==old:
        return ("intermediate" not in evidence and evidence["journal"]==review["origin"]
                and evidence["started"]==review["previousStart"])
    if evidence["journal"]==review["origin"]:
        return False
    chain=[old,new]
    if "intermediate" in evidence:
        # A second term requires an independently signed observation before
        # returning to the original unit. Never infer it from the final term.
        mid=evidence["intermediate"]["record"]
        if not (mid["invariant"]==review["invariant"] and mid["writer"]==review["writer"]
                and mid["candidate"] in (review["legacy"],review["candidate"])
                and _lsn(review["floor"])<=_lsn(mid["floor"])<=_lsn(evidence["floor"])):
            return False
        chain.insert(1,mid["controller"])
    return (len({c["epoch"] for c in chain})==len({c["holder"] for c in chain})==len(chain)
            and all(c["uid"]==old["uid"] and type(c["term"]) is int and c["term"]==old["term"]+i
                    and re.fullmatch("[a-f0-9]{64}",c["epoch"])
                    and re.fullmatch(re.escape(review["writer"])+"/[a-f0-9]{32}",c["holder"])
                    for i,c in enumerate(chain)))


def verify_step(signature,secret,entry,saved,evidence):
    if "intermediate" in evidence:
        step=evidence["intermediate"]
        expected=signature(secret,b"worker-bgs-return-v1",[digest(entry),digest(saved),step["record"]])
        need("rollback" in evidence and hmac.compare_digest(expected,step["mac"]),
             "unverified intermediate controller")


_ORIGINAL_PAIR="808a2df3633b6b92b25730bb19eafc96890121bac549ba1cebee4d61c6bed2d3"


def paired_restart(review):
    return review.get("kind")=="topology" and review.get("name")=="paired-controller-renewal"


def check_restart(signature,secret,entry,scope,head,journal):
    """Require a pre-change authorization. Never accept a replacement registered after restart."""
    plan=entry["review"]
    issued=plan["issued"]
    proof=str(issued)+"."+signature(secret,b"worker-review-v1",[issued,plan])
    need(entry["scope"]==scope==plan["scope"] and entry["previous"]==head==plan["head"]
         and plan["origin"]==journal and digest(entry["before"])==plan["state"]
         and type(issued) is int and 0<=entry["at"]-issued<=300
         and hmac.compare_digest(entry["approved"],digest(proof)),
         "unbound or stale controller authorization")


def restart_matches(before,after,plan,evidence):
    """One new process term, no database election, source, or membership change."""
    from db_promote import _lsn
    original,current=plan["controller"],evidence["controller"]
    old,new=plan["packages"],plan["nextPackages"]
    return (before==after and plan["revision"]==before["revision"] and
            plan["state"]==evidence["target"]==digest(after) and
            plan["writer"]==evidence["writer"] and evidence["realtime"]=={} and
            plan["sourceUID"]==evidence["configUID"] and
            plan["references"][plan["source"]]==evidence["source"] and
            plan["grant"]==evidence["grant"] and evidence["review"]==digest(plan) and
            plan["invariant"]==evidence["invariant"] and plan["recovery"]==evidence["recovery"] and
            plan["origin"]!=evidence["journal"] and _lsn(evidence["floor"])>=_lsn(plan["floor"]) and
            set(old)==set(new)=={"primary","peer"} and new==evidence["packages"] and
            all(old[k]!=new[k] for k in old) and original["uid"]==current["uid"] and original["uid"] and
            type(original["term"]) is type(current["term"]) is int and original["term"]>0 and
            current["term"]==original["term"]+1 and original["epoch"]!=current["epoch"] and
            original["holder"]!=current["holder"] and
            all(re.fullmatch(re.escape(plan["writer"])+"/[0-9a-f]{32}",i["holder"])
                for i in (original,current)) and
            all(re.fullmatch("[0-9a-f]{64}",v) for v in (
                 plan["origin"],evidence["journal"],plan["grant"],plan["recovery"],plan["invariant"],
                 original["epoch"],current["epoch"],*old.values(),*new.values())))


def renewal_matches(before,after,review,evidence):
    old,new=review["members"],evidence["renewed"]
    returned=review["prior"]==evidence["spec"]
    if returned:
        back=review.get("compensation",{})
        stamp=evidence.get("offline",{})
        if not (review["name"]=="renew-compact" and review["generation"]==0
                and back.get("pair")==_ORIGINAL_PAIR
                and back.get("spec")==review["prior"]!=review["targets"]["realtime"][0]
                and stamp.get("review")==digest(review) and stamp.get("origin")==review["origin"]
                and stamp.get("spec")==review["prior"] and stamp.get("closed") is True
                and stamp.get("generation")==back["generation"]+1
                and all(re.fullmatch("[0-9a-f]{64}",stamp.get(k,"")) for k in ("reservation","binding"))):
            return False
    elif "offline" in evidence or evidence["spec"]!=review["targets"]["realtime"][0]:
        return False
    return (len(old)==2 and old.keys()==new.keys() and
            all(len(old[h])==len(new[h])==3 and all(a and b and a!=b for a,b in zip(old[h],new[h]))
                for h in old)
            and review["references"][review["source"]]==evidence["source"]
            and evidence["review"]==digest(review) and before["projection"]==after["projection"]
            and before["revision"]==after["revision"]==review["revision"]
            and before["functions"]==after["functions"] and before["assets"]!=after["assets"]
            and review["grant"]==evidence["grant"] and review["origin"]!=evidence["journal"]
            and evidence["target"]==digest(after))
