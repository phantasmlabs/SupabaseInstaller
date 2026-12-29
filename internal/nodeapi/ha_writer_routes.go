package nodeapi

import (
	"encoding/json/v2"
	"net/netip"
	"os"
	"reflect"
	"strings"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgprimary"
)

// Gate addresses are installed locally. A Manager request cannot opt out,
// select another cluster or substitute a PostgreSQL backend.
func writerRoutes(value string, c WriterIngressConfig) ([3]netip.AddrPort, error) {
	var out [3]netip.AddrPort
	entries := strings.Split(value, ",")
	w := c.Switch.DCS.Workspace
	if len(entries) != 3 || (w.Seat != "A" && w.Seat != "B" && w.Seat != "C") {
		return out, hapgprimary.ErrWriterIngress
	}
	for i, entry := range entries {
		a, err := netip.ParseAddrPort(entry)
		if err != nil || a.String() != entry || !a.Addr().Is4() || !a.Addr().IsPrivate() || a.Port() < 1024 || a.Port() == 5432 || int(a.Port()) != w.Placements[i].WriterPort {
			return out, hapgprimary.ErrWriterIngress
		}
		for j := 0; j < i; j++ {
			if out[j].Addr() == a.Addr() {
				return out, hapgprimary.ErrWriterIngress
			}
		}
		out[i] = a
	}
	if out[w.Seat[0]-'A'].Addr() != c.Listen {
		return out, hapgprimary.ErrWriterIngress
	}
	return out, nil
}

func CheckWriterRoutes(q *contracts.HAWriterRequest) ([3]netip.AddrPort, error) {
	var zero [3]netip.AddrPort
	value := os.Getenv("NODE_HA_WRITER_GATES")
	s3 := os.Getenv("NODE_HA_S3_GATE")
	if value == "" && s3 != "" || s3 == "" && os.Getenv("NODE_HA_SINGLETON_GATES") != "" {
		return zero, hapgprimary.ErrWriterIngress
	}
	if value == "" {
		return zero, nil
	}
	if os.Getenv("NODE_HA_WRITER_INGRESS") != "1" || !writerEnabled() {
		return zero, hapgprimary.ErrWriterIngress
	}
	raw, e := readWriterConfig(os.Getenv("NODE_HA_WRITER_DIR"))
	defer clear(raw)
	var c WriterIngressConfig
	if e != nil || json.Unmarshal(raw, &c, json.RejectUnknownMembers(true)) != nil {
		return zero, hapgprimary.ErrWriterIngress
	}
	if q != nil {
		d := q.DCS
		d.Action = "check"
		s := c.Switch
		if q.PrimaryID != s.PrimaryID || q.SystemID != s.SystemID || q.StandbyID != s.StandbyID || q.SeedID != s.SeedID || !reflect.DeepEqual(s.DCS, d) {
			return zero, hapgprimary.ErrWriterIngress
		}
	}
	return writerRoutes(value, c)
}
