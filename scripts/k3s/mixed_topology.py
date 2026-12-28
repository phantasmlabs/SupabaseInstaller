"""One mixed topology. Application seats are permanent, writer ownership is per election."""
from compute import require
import v3_recovery


def seats(r):
    layout=r["identity"]
    peer,=layout["replicas"]
    result=[layout["db"],peer]
    require(layout["starterRole"]=="mixed" and layout["app"]==result[0] and
            all(len({n[k] for n in result if n[k]})==2 for k in ("name","uid","ip")),
            "unregistered application seats")
    return result


def writer(r):
    s=r["database"]["failover"]
    gen=s["generation"]
    require(type(gen) is int and gen>=0 and s["phase"]=="watch" and
            not any(s.get(k) for k in ("failures","suspected","external","retiring")),
            "unstable writer term")
    if gen==0:
        require(s["anchor"]==r["identity"]["db"],"initial writer moved")
        return s
    import elastic_pg
    v3_recovery.registered_receivers(r)
    pair=seats(r)
    pin=r["database"]["replication"]["identity"]
    base=r["name"]+"-pg"
    require(r["identity"]["witness"] and s.get("armed") and s["armed"]["system"]==pin["system"]
            and s["serviceUID"]==pin["service"] and s["fenceUID"]
            and s["primary"]==s["winner"]==(base+"-g"+str(gen-1)+"-b" if gen>1 else r["expansion"]["refs"][0])
            and s["selector"]=={"sbi-writer":s["primary"]}
            and s["anchor"]==s["leader"]==pair[gen%2]
            and s["followers"]==s["remaining"]==[pair[1-gen%2]]
            and s["path"]==s["newPath"]==str(elastic_pg.ROOT/r["operation"]/s["primary"])
            and s["receiverNames"]==s["nextReceivers"]==[base+"-g"+str(gen)+"-b"]
            and set(s["receiverNames"])==set(s["armed"]["uids"])==set(s["armed"]["started"])
            and s["uid"] not in s["armed"]["uids"].values(),"unverified promoted writer")
    return s


def election(call,r):
    import v3_evolve
    s=writer(r)
    if s["generation"]:
        proof=v3_evolve._get(call,r,"configmap/"+r["name"]+"-pg-g"+str(s["generation"])+"-election")
        data=proof["data"]
        require(proof["immutable"] and data["winner"]==s["uid"] and data["fence"]==s["fenceUID"]
                and data["primary"]!=s["uid"] and (s["generation"]!=1 or
                data["primary"]==r["database"]["replication"]["identity"]["deployment"]),
                "conflicting election evidence")
        return data


def baseline(r,anchor):
    import v3
    layout=r["identity"]
    require(anchor in seats(r) and not layout.get("readers"),"unknown mixed writer")
    replication=layout["replicationHBA"] if anchor==layout["db"] else [
        "hostssl replication sbi_stream "+layout["cidr"]+" scram-sha-256"]
    return ("\n".join(v3.client_rules(layout)+replication)+"\n").encode()
