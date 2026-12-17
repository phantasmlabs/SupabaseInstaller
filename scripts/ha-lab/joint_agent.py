"""Build the provisioner daemon for the one-container database fixture only."""
import json
import os
from pathlib import Path
import subprocess


def build_agent(root, work):
    # The lab never gets the host Docker socket. Only substitute host ownership
    # and container inspection, and address the three PGs on separate ports.
    # Leave enrollment, mTLS, grant delivery, history, gating and expiry intact.
    files = {}

    def adapt(path, before, after):
        source = root / "internal" / path
        target = work / source.name
        body = source.read_text()
        if body.count(before) != 1:
            raise RuntimeError("Agent fixture no longer matches " + path)
        target.write_text(body.replace(before, after))
        files[str(source)] = str(target)

    adapt("hapgprimary/gate_agent.go", "result, err = r.observePinnedLeader(ctx, q, run, database)",
          "result, err = jointObserve(ctx, previous)")
    adapt("nodeapi/ha_writer_ingress.go", "netip.AddrPortFrom(cfg.Database, 5432)",
          "netip.AddrPortFrom(netip.MustParseAddr(\"127.0.0.1\"), uint16(5401+int(w.Seat[0]-'A')))")
    ingress = work / "ha_writer_ingress.go"
    body = ingress.read_text()
    start = body.index("return haworkspace.WithDCS(")
    body = body[:start] + """if ctx.Err() != nil { return ctx.Err() }
        if err := observe(); err != nil { return err }
        current, err := readWriterConfig(dir)
        defer clear(current)
        if err != nil || sha256.Sum256(current) != hash { return hapgprimary.ErrWriterIngress }
        return nil
    }
    """ + body[body.index("p := &writerPin{", start):]
    # Remove setup needed only by the host-side locks.
    body = body[:body.index("_, op, proof := standbyPin(pin)")] + body[body.index("check := func(ctx context.Context"):]
    for pkg in ("haworkspace", "hatruststore", "hadcs"):
        body = body.replace('"supabase-manager/internal/' + pkg + '"', '')
    ingress.write_text(body)
    files[str(root / "internal/hapgprimary/joint_observe.go")] = str(Path(__file__).with_name("joint_observe.go.in"))
    overlay = work / "agent-overlay.json"
    overlay.write_text(json.dumps({"Replace": files}))
    binary = work / "joint-agent"
    subprocess.run(["go", "build", "-overlay", str(overlay), "-o", str(binary),
                    "./apps/provisioner/cmd/provisioner"], check=True, cwd=root,
                   env=dict(os.environ, GOOS="linux", GOARCH="arm64", CGO_ENABLED="0"))
    return binary.read_bytes()
