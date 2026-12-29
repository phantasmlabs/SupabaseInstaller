package hapreflight

import (
	"bytes"
	"context"
	"testing"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
)

type functionFixture struct {
	ReservationStore
	digest     string
	ciphertext []byte
}

func (f *functionFixture) StageHAFunction(_ context.Context, _, _, digest string, b []byte) (contracts.HAFunctionVersion, error) {
	f.digest = digest
	f.ciphertext = bytes.Clone(b)
	return contracts.HAFunctionVersion{SHA256: digest}, nil
}
func (f *functionFixture) HAFunctionCiphertext(context.Context, string, string, string) ([]byte, error) {
	return f.ciphertext, nil
}
func TestHAFunctionSourceBinding(t *testing.T) {
	cipher, err := secrets.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	f := &functionFixture{}
	s := Reservations{Store: f, Cipher: cipher}
	src := bytes.Repeat([]byte("a"), contracts.MaxHAFunctionSourceBytes)
	if _, err := s.StageFunction(t.Context(), "server", "echo", src); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(f.ciphertext, src) || len(f.ciphertext) > 24<<10 {
		t.Fatal("invalid envelope")
	}
	if got, err := s.functionSource(t.Context(), "server", "echo", f.digest); err != nil || !bytes.Equal(got, src) {
		t.Fatal("cannot open source")
	}
	for _, args := range [][3]string{{"other", "echo", f.digest}, {"server", "other", f.digest}, {"server", "echo", "other"}} {
		if _, err := s.functionSource(t.Context(), args[0], args[1], args[2]); err == nil {
			t.Fatal("cross-release substitution accepted")
		}
	}
}

func TestHAFunctionModuleBinding(t *testing.T) {
	c, err := secrets.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	f := &functionFixture{}
	s := Reservations{Store: f, Cipher: c}
	files := map[string]string{"index.ts": "import './reply.ts'", "reply.ts": "export const secretMarker = 1"}
	src, err := contracts.PackHAFunction(files)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StageFunction(t.Context(), "server", "echo", src); err != nil {
		t.Fatal(err)
	}
	digest := f.digest
	if bytes.Contains(f.ciphertext, []byte("secretMarker")) {
		t.Fatal("plaintext module")
	}
	got, err := s.functionSource(t.Context(), "server", "echo", digest)
	if err != nil || !bytes.Equal(src, got) {
		t.Fatal("lost module")
	}
	files["reply.ts"] = "export const secretMarker = 2"
	changed, err := contracts.PackHAFunction(files)
	if _, stageErr := s.StageFunction(t.Context(), "server", "echo", changed); err != nil || stageErr != nil || digest == f.digest {
		t.Fatal("helper change did not change release")
	}
	if _, err := s.functionSource(t.Context(), "server", "echo", digest); err == nil {
		t.Fatal("opened changed release under previous digest")
	}
}
