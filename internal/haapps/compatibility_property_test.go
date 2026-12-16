package haapps

import (
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Existing workers are identified by their exact command, including line breaks.
func TestWorkerCommandCompatibility(t *testing.T) {
	for command, want := range map[string]string{
		edgeScript:                "0ae55e3802a647d1c68102aeb161f53b5d4bc48b9ee73edcf0a5b02679eb19a8",
		workerScript:              "0317041aa45f2fe1207c76cdb69caf65d33585043c2547a868cb3ad09b970e00",
		authenticatedWorkerScript: "664bf4d3fb85156f968262be1a6f0383b5700d979afee7c91e686c107cde485a",
	} {
		if got := fmt.Sprintf("%x", sha256.Sum256([]byte(command))); got != want {
			t.Fatalf("worker command hash %s, want %s", got, want)
		}
	}
}

func TestReplicaReceiptAndWriterDistributionProperties(t *testing.T) {
	q := storageRequest(t)
	r := Runner{Root: t.TempDir()}
	rng := rand.New(rand.NewPCG(900, 200))
	for _, seat := range []string{"A", "B", "C"} {
		q.DCS.Workspace.Seat = seat
		for n := 1; n <= 100; n++ {
			q.Storage = n
			q.StoragePool = 1 + rng.IntN(100)
			counts := make([]int, len(q.Hosts))
			for i := 1; i <= n; i++ {
				host := writerHost(q, i)
				index := slices.Index(q.Hosts, host)
				if index != (int(seat[0]-'A')+i-1)%len(q.Hosts) {
					t.Fatalf("seat %s replica %d changed writer assignment", seat, i)
				}
				counts[index]++
			}
			if slices.Max(counts)-slices.Min(counts) > 1 {
				t.Fatalf("uneven placement %v", counts)
			}
			i := 1 + rng.IntN(n)
			member := r.member(q, "storage", i)
			if member.configErr != nil {
				t.Fatal(member.configErr)
			}
			// Reproduce the original on-disk ownership digest independently.
			w, trust := q.DCS.Workspace, q.DCS.Trust
			base := strings.Join([]string{"v1", q.ID, q.PrimaryID, q.StandbyID, q.SeedID, q.SystemID, q.DCS.ID, w.ID, w.SHA256, trust.ID, trust.SHA256, w.NodeID, w.Seat, w.ServerID, w.ManifestSHA256, member.alias, strconv.Itoa(q.Rest), strconv.Itoa(q.Functions), strconv.Itoa(q.Pool), strings.Join(q.Hosts, ",")}, "\x00")
			receipt := fmt.Sprintf("%x\x00%s\x00%d\x00%d\x00%s", sha256.Sum256([]byte(base)), storageImage, n, q.StoragePool, q.StorageBackendSHA256)
			if member.label != fmt.Sprintf("%x", sha256.Sum256([]byte(receipt))) {
				t.Fatal("legacy storage receipt changed")
			}
			stop := q
			stop.Action, stop.Password, stop.JWTSecret = "stop", "", ""
			if got := r.member(stop, "storage", i); got.label != member.label || got.configErr != nil || len(got.env) != 0 {
				t.Fatal("credential-free stop lost receipt")
			}
			if !strings.Contains(strings.Join(member.env, "\n"), "@"+writerHost(q, i)+":5432/") {
				t.Fatal("writer host differs from placement")
			}
		}
	}
}
