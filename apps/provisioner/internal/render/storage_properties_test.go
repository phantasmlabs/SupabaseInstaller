package render

import (
	"supabase-manager/internal/contracts"
	"testing"
)

// ecfcc650 and the R2 HTTPS regression. Legacy placement hints are not
// signing regions, and S3 values must not be rewritten as R2.
func FuzzStorageRendering(f *testing.F) {
	f.Add("APAC", "example.org")
	f.Add("", "")
	f.Add("us-east-1", "bucket.example:9000/path")
	f.Fuzz(func(t *testing.T, region, host string) {
		cfg := contracts.StorageConfig{Backend: contracts.StorageBackendR2, Region: region}
		if storageRegion(cfg) != "auto" {
			t.Fatal("R2 region")
		}
		cfg.Backend = contracts.StorageBackendS3
		if storageRegion(cfg) != region {
			t.Fatal("S3 region changed")
		}
		if storageProtocol("  hTTps://"+host) != "https" || storageProtocol("http://"+host) != "http" || storageProtocol("ftp://"+host) != "" {
			t.Fatal("protocol changed")
		}
	})
}
