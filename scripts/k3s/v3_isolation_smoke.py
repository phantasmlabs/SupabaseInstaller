"""Disposable network-policy rehearsal. No kubeconfig or existing project input."""
import json
import os
import re
import subprocess
import time

from compute import require
import p8_control as lab
import starter_manager_smoke
import standard_entry_smoke
import v3_fault_smoke
import v3_smoke

DNS = "rancher/mirrored-coredns-coredns:1.14.1"


class ReadUnavailable(RuntimeError):
    """Only the outer read-only audit may retry this transport failure."""


def request(server,args,body,timeout):
    # Do not attach stdin to read-only calls. A transport failure may repeat
    # a read once. Admission errors and write outcomes are never retried.
    command = ["docker","exec"]+(["-i"] if body is not None else [])+[server,"kubectl","-n","lab",*args]
    listing = body is None and args[0]=="get"
    for attempt in range(2):
        result = subprocess.run(command,input=body,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=timeout)
        if not result.returncode:
            # An exec may return an exact file or binary payload. Match the
            # production kubectl adapter for byte-for-byte HBA verification.
            return result.stdout if args[0]=="exec" else result.stdout.strip()
        # Never disclose raw admission errors, command payloads or secrets.
        reason = next((s for s in ("Conflict","Forbidden","NotFound","AlreadyExists","Invalid","Unauthorized","ServiceUnavailable",
                       "connection refused","unexpected EOF","connection reset","error from daemon","Cannot connect to the Docker daemon",
                       "timeout","no space","unable to upgrade connection","OCI runtime")
                       if s.lower().encode() in result.stderr.lower()),"unclassified")
        if attempt or not listing or reason not in ("connection refused","unexpected EOF","connection reset",
                                                     "error from daemon","Cannot connect to the Docker daemon","timeout","OCI runtime"):
            error = ReadUnavailable if reason in ("connection refused","connection reset","unexpected EOF") else RuntimeError
            raise error("kubectl failed: "+" ".join(args[:3])+f" ({result.returncode}, {reason})")
        time.sleep(1)


def run(call,args,journal,join):
    network = args.database_node.removesuffix("-db")
    require(re.fullmatch("sbi-v3-[0-9a-f]{8}",network) and args.namespace=="lab" and args.name=="shop"
            and args.replica_node==[network+"-b",network+"-w"]
            and json.loads(lab.docker("network","inspect",network))[0]["Internal"],"isolated lab required")
    def system(*cmd):
        return lab.docker("exec",args.database_node,"kubectl","-n","kube-system",*cmd)
    image = system("get","deployment/coredns","-o","jsonpath={.spec.template.spec.containers[0].image}")
    if image.removeprefix("docker.io/")!=DNS:
        # Only this new offline cluster uses the locally staged CoreDNS image.
        system("set","image","deployment/coredns","coredns="+DNS)
    system("rollout","status","deployment/coredns","--timeout=100s")
    print("dedicated cluster, CoreDNS ready",flush=True)
    class Drill(v3_fault_smoke.Faults):
        entry_controller = True

        def stop_writer(self,call,r):
            import v3_isolation_probe
            self.plan = v3_isolation_probe.prepare(call,r)
            super().stop_writer(call,r)

    drill = Drill()
    starter_manager_smoke.verify(call,args,journal,join,faults=drill)
    import v3_isolation_probe
    def test(*values):
        v3_isolation_probe.verify(drill.plan,*values)
    standard_entry_smoke.exercise(call,args,journal,"isolation",workload=test)


if __name__=="__main__":
    require(__debug__,"assertions required")
    os.umask(0o077)
    v3_smoke.run(run,evolving=True,starter=True,mixed_mib=2560,extra_images=(DNS,),isolation=True)
