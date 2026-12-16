package install

import (
	"fmt"

	managersecrets "supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/authkeys"
	"supabase-manager/internal/contracts"
)

type CryptoGenerator = managersecrets.CryptoGenerator

// validateAuthKeyBundle is deliberately not called by Generate: legacy
// installations must not opt into asymmetric keys implicitly.
func validateAuthKeyBundle(secrets contracts.ProjectSecrets) error {
	bundle := authkeys.Bundle{SupabasePublishableKey: secrets.SupabasePublishableKey, SupabaseSecretKey: secrets.SupabaseSecretKey, AnonKeyAsymmetric: secrets.AnonKeyAsymmetric, ServiceRoleKeyAsymmetric: secrets.ServiceRoleKeyAsymmetric, JWTKeys: secrets.JWTKeys, JWTJWKS: secrets.JWTJWKS}
	count := 0
	for _, value := range []string{bundle.SupabasePublishableKey, bundle.SupabaseSecretKey, bundle.AnonKeyAsymmetric, bundle.ServiceRoleKeyAsymmetric, bundle.JWTKeys, bundle.JWTJWKS} {
		if value != "" {
			count++
		}
	}
	if count == 0 {
		return nil
	}
	if count != 6 {
		return fmt.Errorf("incomplete asymmetric auth key bundle")
	}
	return bundle.Validate(secrets.JWTSecret)
}
