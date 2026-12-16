package authadmin

import (
	"testing"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/social"
)

func TestDisableOnlyWithExpiredCertificates(t *testing.T) {
	c := social.Config{Provider: "alipay", AppID: "1234567890123456", Mode: "certificate", Registered: true, Enabled: true}
	input := SocialInput{SocialCredentials: contracts.SocialCredentials{AppID: c.AppID, Mode: c.Mode}}
	if !input.disableOnly(c) {
		t.Fatal("must allow disable without revalidating expired certificates")
	}
	input.Enabled = true
	if input.disableOnly(c) {
		t.Fatal("allowing enable without validation")
	}
	input.Enabled = false
	input.RootCert = "new root"
	if input.disableOnly(c) {
		t.Fatal("allowing unverified credential replacement")
	}
}
