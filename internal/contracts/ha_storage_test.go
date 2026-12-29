package contracts

import "testing"

func TestHAStorageBackendIdentity(t *testing.T) {
	const url = "https://s3.example.test:9000"
	id := HAStorageBackendSHA256(url, "objects", "us-east-1")
	if len(id) != 64 || id == HAStorageBackendSHA256(url, "objects-b", "us-east-1") || id == HAStorageBackendSHA256(url, "objects", "eu-west-1") {
		t.Fatal("storage namespace not bound")
	}
	for _, endpoint := range []string{"", "http://s3", "https://s3:0", "https://s3:99999", "https://s3:", "https://me:secret@s3", "https://localhost", "https://127.0.0.1", "https://s3/path", "https://s3?token=x", "https://s3#test"} {
		if HAStorageBackendSHA256(endpoint, "objects", "us-east-1") != "" {
			t.Errorf("accepted %q", endpoint)
		}
	}
	for _, b := range []string{"", "a", "../objects", "other/name", "objects..name", "a_b"} {
		if HAStorageBackendSHA256(url, b, "us-east-1") != "" {
			t.Errorf("accepted bucket %q", b)
		}
	}
}
