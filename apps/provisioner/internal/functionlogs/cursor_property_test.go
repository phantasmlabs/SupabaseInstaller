package functionlogs

import (
	"encoding/base64"
	"supabase-manager/internal/contracts"
	"testing"
	"time"
)

func TestPropertyCursorFraming(t *testing.T) {
	for i := 0; i < 256; i++ {
		cur := contracts.FunctionLogCursor{Timestamp: time.Unix(1700000000, int64(i)).UTC(), ID: "event-" + string(rune(i))}
		valid, err := contracts.EncodeFunctionLogCursor(cur)
		if err != nil {
			t.Fatal(err)
		}
		got, err := contracts.DecodeFunctionLogCursor(valid)
		if err != nil || got.ID != cur.ID || !got.Timestamp.Equal(cur.Timestamp) {
			t.Fatalf("round trip byte %d", i)
		}
		raw, err := base64.RawURLEncoding.DecodeString(valid)
		if err != nil {
			t.Fatal(err)
		}
		invalid := base64.RawURLEncoding.EncodeToString(append(raw, byte(i), '{', '}'))
		for _, before := range []bool{false, true} {
			for _, token := range []string{valid, invalid} {
				query := contracts.FunctionLogQuery{Limit: 1 + i%200}
				if before {
					query.Before = token
				} else {
					query.After = token
				}
				if (contracts.ValidateFunctionLogQuery(query) == nil) != (token == valid) {
					t.Fatalf("cursor framing at %d, before=%v", i, before)
				}
			}
		}
	}
}
