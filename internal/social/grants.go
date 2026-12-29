package social

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

// All gateway replicas use the same private bridge. A transport error
// must never cause a local retry of a one-time consume.
type Grants interface {
	Issue(context.Context, string, string, time.Duration) (string, error)
	Take(context.Context, string, string) (string, error)
	Ready(context.Context) bool
}

func grantScope(id string, c Config, stage string) string {
	raw, _ := json.Marshal([]string{id, c.Provider, c.ClientID, c.Generation, c.Redirect, c.Base, stage})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// Keep old subject-only grants readable. A separate scope prevents a legacy
// replica from ever treating a serialized profile as a different account ID.
const profileKeyPrefix = "p1."
const maxGrantBytes = 8192

func (g *Gateway) issueIdentity(ctx context.Context, scope func(string) string, stage string, identity loginIdentity) (string, error) {
	if identity.Name != "" || identity.Picture != "" {
		payload, err := json.Marshal(identity)
		if err != nil {
			return "", err
		}
		if len(payload) <= maxGrantBytes {
			key, err := g.grants.Issue(ctx, scope(stage+"/profile-v1"), string(payload), time.Minute)
			if err != nil || key == "" {
				return "", err
			}
			return profileKeyPrefix + key, nil
		}
	}
	return g.grants.Issue(ctx, scope(stage), identity.Subject, time.Minute)
}

func (g *Gateway) takeIdentity(ctx context.Context, scope func(string) string, stage, key string) (loginIdentity, error) {
	key, profiled := strings.CutPrefix(key, profileKeyPrefix)
	if profiled {
		stage += "/profile-v1"
	}
	value, err := g.grants.Take(ctx, scope(stage), key)
	if err != nil || value == "" {
		return loginIdentity{}, err
	}
	if !profiled {
		return loginIdentity{Subject: value}, nil
	}
	var identity loginIdentity
	if err := json.Unmarshal([]byte(value), &identity); err != nil {
		return loginIdentity{}, err
	}
	return identity, nil
}

type grantRequest struct {
	Scope string
	Value string
	TTL   time.Duration
}

func grantHandler(store Grants) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var in grantRequest
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536)).Decode(&in) != nil || len(in.Scope) != 64 || in.Value == "" || len(in.Value) > maxGrantBytes {
			w.WriteHeader(400)
			return
		}
		var value string
		var err error
		switch r.PathValue("action") {
		case "issue":
			if in.TTL != time.Minute && in.TTL != 5*time.Minute {
				w.WriteHeader(400)
				return
			}
			value, err = store.Issue(r.Context(), in.Scope, in.Value, in.TTL)
		case "take":
			value, err = store.Take(r.Context(), in.Scope, in.Value)
		default:
			w.WriteHeader(404)
			return
		}
		if err != nil {
			w.WriteHeader(503)
			return
		}
		respond(w, 200, value)
	}
}

func (b *Bridge) grant(ctx context.Context, action string, in grantRequest) (string, error) {
	payload, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", b.origin+"/grants/"+action, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	res, err := b.client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var value string
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&value) != nil {
		return "", errors.New("grant store unavailable")
	}
	return value, nil
}
func (b *Bridge) Issue(ctx context.Context, scope, value string, ttl time.Duration) (string, error) {
	return b.grant(ctx, "issue", grantRequest{scope, value, ttl})
}
func (b *Bridge) Take(ctx context.Context, scope, key string) (string, error) {
	if key == "" || len(key) > 128 {
		return "", nil
	}
	return b.grant(ctx, "take", grantRequest{scope, key, 0})
}
func (b *Bridge) Ready(ctx context.Context) bool { return Ready(ctx, b.client, b.origin+"/ready") }
