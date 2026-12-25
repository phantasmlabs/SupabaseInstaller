package httpapi

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"strings"
	"supabase-manager/apps/manager/internal/secrets"
	"testing"
	"time"
)

func TestDeliveryBindingAndTransitions(t *testing.T) {
	db := deploymentDatabase(t)
	box, e := secrets.NewCipher(bytes.Repeat([]byte{8}, 32))
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	id := "ha.k3s-" + strings.Repeat("d", 32)
	if _, e = db.DB().Exec("INSERT INTO k3s_social_bindings VALUES(?,randomblob(32))", id); e != nil {
		t.Fatal(e)
	}
	o := RouterOptions{ClusterAudit: db, HACipher: box, Auth: AuthOptions{k3sSocial: map[string]string{"id": id}}}
	d := secrets.Delivery{Endpoint: "https://notify.example.org/events?key=private-route", Key: strings.Repeat("z", 32), Heartbeat: true}
	event, e := saveDelivery(ctx, o, "actor", "configure", 0, d)
	if e != nil {
		t.Fatal(e)
	}
	status, got, e := delivery(ctx, o)
	if e != nil || !status.Configured || !status.Heartbeat || got != d {
		t.Fatal("delivery not available")
	}
	var raw []byte
	var details string
	if e = db.DB().QueryRow("SELECT ciphertext,details FROM cluster_alert_delivery,cluster_audit WHERE id=?", event).Scan(&raw, &details); e != nil || bytes.Contains(raw, []byte(d.Key)) || strings.Contains(details, d.Key) || strings.Contains(details, "private-route") {
		t.Fatal("sensitive delivery data exposed")
	}
	if _, e = saveDelivery(ctx, o, "actor", "disable", 0, secrets.Delivery{}); !errors.Is(e, errPolicyChanged) {
		t.Fatal("stale disable")
	}
	c := context.WithValue(ctx, eventKey{}, &observation{db: db, project: id, managedDelivery: true})
	if e = alarms(c, "health", time.Now().Unix(), []string{"disk"}); e != nil {
		t.Fatal(e)
	}
	if _, e = saveDelivery(ctx, o, "actor", "disable", 1, secrets.Delivery{}); !errors.Is(e, errPolicyChanged) {
		t.Fatal("pending event lost")
	}
	d.Endpoint = "https://another.example.net/events"
	if _, e = saveDelivery(ctx, o, "actor", "configure", 1, d); !errors.Is(e, errPolicyChanged) {
		t.Fatal("event redirected")
	}
	if _, e = db.DB().Exec("UPDATE cluster_alert_delivery SET revision=2"); e != nil {
		t.Fatal(e)
	}
	if _, _, e = delivery(ctx, o); e == nil {
		t.Fatal("credential replay succeeded")
	}
}
func TestDeliveryDestinations(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.2", "100.100.100.200", "fc00::1", "::1", "::ffff:192.168.0.1", "64:ff9b::a00:1", "192.0.2.1"} {
		if publicDestination(netip.MustParseAddr(s)) {
			t.Fatal(s)
		}
	}
	for _, url := range []string{"http://example.org", "https://127.0.0.1", "https://example.org:444", "https://user@example.org", "https://a.internal", "https://a.local", "https://a.org/#secret"} {
		if (secrets.Delivery{Endpoint: url, Key: strings.Repeat("a", 32)}).Valid() {
			t.Fatal(url)
		}
	}
}
