package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

//go:embed rejoin_archive.py
var archiveScript string

// Only the fresh, detached, labelled volume is visible to the codec. Docker
// never receives a remote path or a client-selected image or command.
func archiveVolume(ctx context.Context, image string, v CleanStandby, in io.Reader, out io.Writer) error {
	if !strings.HasPrefix(image, "sha256:") || !dockerID.MatchString(strings.TrimPrefix(image, "sha256:")) || !dockerID.MatchString(v.Binding) || !detachedRewindVolume(ctx, docker, v.Volume, localRejoinOwner, v.Binding) {
		return ErrRewindQuarantine
	}
	mount := "type=volume,src=" + v.Volume + ",dst=/copy,volume-nocopy"
	mode, script := "export", `exec su-exec postgres python3 -I -B -c "$1" "$2" /copy`
	if in == nil {
		mount += ",readonly"
	} else {
		mode = "import"
		script = "chown postgres:postgres /copy && chmod 0700 /copy && " + script
	}
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-i", "--pull=never", "--network=none", "--read-only", "--log-driver=none", "--no-healthcheck", "--security-opt=no-new-privileges", "--cap-drop=ALL", "--cap-add=CHOWN", "--cap-add=FOWNER", "--cap-add=SETUID", "--cap-add=SETGID", "--mount", mount, "--entrypoint", "/bin/bash", image, "-euc", script, "archive", archiveScript, mode)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	cmd.Stdin, cmd.Stdout = in, out
	if cmd.Run() != nil || !detachedRewindVolume(ctx, docker, v.Volume, localRejoinOwner, v.Binding) {
		return ErrRewindQuarantine
	}
	return nil
}

// Verify the same final durable WAL against a fresh witness nonce on the
// target. A transfer receipt by itself cannot authorize starting PostgreSQL.
func (o RejoinOffer) CheckWitness(ctx context.Context, key ed25519.PublicKey, probe IsolationProbe) error {
	if len(key) != ed25519.PublicKeySize || probe == nil {
		return ErrOldWriter
	}
	d := PromotionDecision{candidate: ReplicaProgress{Source: o.Proof.Previous, Seat: o.Proof.Current.Seat}, vacancy: o.DeletedAt, key: key, probe: probe}
	n, e := d.isolation(ctx, o.Proof.Current)
	if e != nil || n != o.Proof.FlushLSN {
		return ErrOldWriter
	}
	return nil
}

func (r Runner) ImportRejoin(ctx context.Context, o RejoinOffer, in io.Reader) (CleanStandby, error) {
	var v CleanStandby
	if in == nil || !importedSeat(o.Standby, o.Proof) || o.Proof.Current.ValidateHandoff(o.Proof.Previous, &o.Proof, false) != nil || !dockerID.MatchString(o.Manifest) {
		return v, ErrRewindHandoff
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	v.Seat, v.Leader = o.Proof.Previous.Seat, o.Proof.Current
	v.Volume = fmt.Sprintf("%s-rejoin-%s-%x-data", v.Leader.Scope, strings.ToLower(v.Seat), nonce)
	v.Binding = o.targetBinding(v)
	raw, e := docker(ctx, nil, "volume", "create", "--driver", "local", "--label", localRejoinOwner+"="+v.Binding, v.Volume)
	if e != nil || string(raw) != v.Volume+"\n" || archiveVolume(ctx, r.Image, v, in, nil) != nil {
		return v, ErrRewindQuarantine
	}
	return v, nil
}

func (p RemoteReplicaPeer) publishShadow(ctx context.Context, pin ReplicaPin, own WriterPinCheck, claim PromotionClaim, flush uint64, term LeaderTerm, shadow LocalRejoin) error {
	proof, e := p.shadowProof(claim, flush, term)
	if e != nil || shadow.ContainerID != "" || shadow.pin != shadow.Standby || shadow.sourceID != pin.container {
		return ErrRewindHandoff
	}
	offer := RejoinOffer{Proof: proof, DeletedAt: claim.DeletedAt, Replay: shadow.Replay, Manifest: p.Request.DCS.Workspace.ManifestSHA256, Standby: shadow.Standby}
	check := func(ctx context.Context) error {
		sample, cancel := context.WithTimeout(ctx, leaderLifetime)
		defer cancel()
		if !p.valid() || offer.CheckWitness(sample, p.Witness, p.Fence) != nil {
			return ErrOldWriter
		}
		return own(sample, func() error {
			q := pin.request
			q.Action, q.Leader, q.Target = "ready", term.Seat, term.Seat
			id, e := shadow.source.runningID(sample, docker)
			if e != nil || id != pin.container {
				return ErrLeadershipUnknown
			}
			live, e := pin.runner.observeLeader(sample, q, func(c context.Context, in []byte, args ...string) ([]byte, error) {
				if len(args) >= 3 && args[0] == "container" && args[1] == "exec" && args[2] != pin.container {
					return nil, ErrLeadershipUnknown
				}
				return docker(c, in, args...)
			})
			if e != nil || live.term != term || live.Ready(proof.Previous, &proof) != nil {
				return ErrLeadershipUnknown
			}
			return nil
		})
	}
	return p.Export.Serve(ctx, offer, func(ctx context.Context, out io.Writer) error {
		if check(ctx) != nil || archiveVolume(ctx, pin.runner.Image, shadow.Standby, nil, out) != nil {
			return ErrRewindHandoff
		}
		return check(ctx)
	})
}

func (o RejoinOffer) targetBinding(v CleanStandby) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%v", o.Manifest, o.Standby.Binding, v.Volume, v.Leader))))
}

// MatchesImport ties the destination label back to the specific exported volume.
func (a TargetReceipt) MatchesImport(o RejoinOffer) bool {
	return importedSeat(o.Standby, o.Proof) && a.Lease != o.Proof.Previous.Lease &&
		a.Standby.Volume != o.Standby.Volume && a.Standby.Binding == o.targetBinding(a.Standby)
}
