package contracts

import (
	"strings"
	"testing"
)

func TestHAWriterEndpoint(t *testing.T) {
	for _, host := range []string{"db", "127.0.0.1", "::1", "writer.localhost", "writer.example:5000", "writer.example/extra", "writer.example\n", "a..example", "-writer.example", strings.Repeat("a.", 128) + "test"} {
		if (HAWriterEndpoint{host, 5432}).Valid() {
			t.Fatalf("accepted %q", host)
		}
	}
	for _, port := range []int{-1, 0, 1, 5432, 65535, 65536} {
		if (HAWriterEndpoint{"writer.example.test", port}).Valid() != (port > 0 && port <= 65535) {
			t.Fatal(port)
		}
	}
}
