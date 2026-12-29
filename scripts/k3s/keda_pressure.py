"""Isolated Prometheus -> KEDA -> HPA validation for p8_upgrade's private Docker lab."""
import json
import time
from concurrent.futures import ThreadPoolExecutor
import threading

import metrics
import scaling
import release


def observations(call,size):
    """Require current external samples from both KEDA HPAs, even at idle."""
    objects=json.loads(call("get","horizontalpodautoscalers.autoscaling","-o","json"))["items"]
    values={}
    for role in metrics.PORTS:
        obj,=[h for h in objects if h["metadata"]["name"]=="keda-hpa-shop-"+role]
        status=obj.get("status",{})
        if status.get("desiredReplicas")!=size or status.get("currentReplicas")!=size:
            return None
        if not any(c["type"]=="ScalingActive" and c["status"]=="True" for c in status.get("conditions",[])):
            return None
        readings=status.get("currentMetrics",[])
        if len(readings)!=1 or readings[0].get("type")!="External":
            return None
        current=readings[0]["external"]
        value=current["current"].get("averageValue")
        if value is None or (value=="0")!=(size==1):
            return None
        values[role]=dict(metric=current["metric"]["name"],average=value)
    return values


def exercise(lab, root, token, result):
    from lab_meter import traffic
    call=release.kubectl("/p8up","p8up")
    print("checking direct REST and Functions",flush=True)
    lab.publish(root,"v1")
    lab.probe(token,"v1",3)
    def status():
        return json.loads(lab.command("autoscale","status",*lab.APP))
    def require_size(state,n):
        return all(state[r]["desired"]==state[r]["ready"]==n for r in metrics.PORTS)
    original=status()
    lab.require(not original["controllers"] and require_size(original,1),"unexpected initial workload")
    output=result["pressure"]=dict(thresholdRps=2,stabilizationSeconds=30,states=[])
    print("enabling both ScaledObjects",flush=True)
    lab.command("autoscale","enable",*lab.APP,"--pool","4","--budget","40",
                "--rest-max","2","--functions-max","2","--rest-rps","2","--functions-rps","2",
                "--stabilization","30")
    lab.publish(root,"v2",reject="disable K3s autoscaling")
    output["releaseFenced"]=True
    start=time.monotonic()
    def sample(size,phase):
        state=status()
        if not require_size(state,size) or not state.get("rps"):
            return False
        if size==2 and not all(state["rps"][r]>2 for r in metrics.PORTS):
            return False
        if size==1 and any(state["rps"].values()):
            return False
        scaling.controllers(call,"p8up","shop",ready=True)
        readings=observations(call,size)
        if not readings:
            return False
        lab.require(all(state[r]["locked"] and state[r]["metered"] for r in metrics.PORTS),"missing traffic binding")
        output["states"].append(dict(phase=phase,seconds=round(time.monotonic()-start,2),external=readings,**state))
        print(phase,state["rps"],flush=True)
        return True
    while not sample(1,"initial"):
        lab.require(time.monotonic()-start<100,"missing baseline or valid metrics")
        time.sleep(3)
    stop=threading.Event()
    def load():
        pairs=0
        while not stop.is_set():
            lab.probe(token,"v1",24)
            pairs+=24
            stop.wait(.25)
        return pairs
    with ThreadPoolExecutor(1) as pool:
        future=pool.submit(load)
        try:
            deadline=time.monotonic()+180
            while not sample(2,"up"):
                if future.done():
                    future.result()
                lab.require(time.monotonic()<deadline,"KEDA did not scale both workloads")
                time.sleep(3)
            # Keep requests running through headless DNS refresh.
            time.sleep(12)
            pods=json.loads(call("get","pods","-l","app.kubernetes.io/component=meter","-o","json"))["items"]
            lab.require(len(pods)==metrics.METERS,"unexpected Envoy count")
            output["backendRequests"]=traffic(call,[p["metadata"]["name"] for p in pods],metrics.PORTS)
        finally:
            stop.set()
        output["verifiedPairs"]=future.result()
    deadline=time.monotonic()+210
    while not sample(1,"down"):
        lab.require(time.monotonic()<deadline,"KEDA did not settle with valid zero metrics")
        time.sleep(4)
    lab.command("autoscale","disable",*lab.APP)
    end=status()
    lab.require(not end["controllers"] and require_size(end,1) and
                all(not end[r]["locked"] and not end[r]["metered"] for r in metrics.PORTS),
                "KEDA controller or routing remained after disable")
    lab.probe(token,"v1",3)
    output["directProbeAfterDisable"]=True
