package hareadcache

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Policy is an explicit assertion that every authenticated subject sees
// identical JSON for the configured public relation. Never opt in RLS-filtered
// data, claim-dependent views, or relations protected by additional auth hooks.
// Unknown requests bypass the shared cache and retain upstream authorization.
type Policy struct {
	Relation string
	Secret   []byte
	Issuer   string
	Audience string
}

var publicRelation = regexp.MustCompile(`^[a-z_][a-z_0-9]{0,62}$`)

// Key must be called before adding proxy headers, including for cache hits and
// followers of an in-flight request. Never use a request as an authorization
// oracle for subsequent requests.
func (p Policy) Key(r *http.Request, now time.Time) (string, bool) {
	return p.key(r, now, p.subject)
}

func (p Policy) key(r *http.Request, now time.Time, subject func(string, int64) string) (string, bool) {
	if !p.mayRead(r, p.Relation) {
		return "", false
	}
	page, ok := catalogPage(r.URL.RawQuery)
	if !ok || subject(r.Header.Get("Authorization"), now.Unix()) == "" {
		return "", false
	}

	// Separate projects and key rotations even if a Redis database is shared.
	m := hmac.New(sha256.New, p.Secret)
	io.WriteString(m, "public-page-v1\x00"+p.Issuer+"\x00"+p.Audience+"\x00"+p.Relation+"\x00"+page)
	return hex.EncodeToString(m.Sum(nil)), true
}

// Parse only literal decimal paging values. Alternate encodings, duplicate
// parameters, computed columns, joins and other filters must go upstream.
func catalogPage(raw string) (string, bool) {
	if len(raw) > 160 {
		return "", false
	}
	var category, limit, offset string
	var order, selectAll bool
	for arg := range strings.SplitSeq(raw, "&") {
		k, v, ok := strings.Cut(arg, "=")
		if !ok {
			return "", false
		}
		switch {
		case k == "order" && !order && v == "id":
			order = true
		case k == "select" && !selectAll && v == "*":
			selectAll = true
		case k == "category" && category == "" && strings.HasPrefix(v, "eq.") && decimalInRange(v[3:], 2147483647):
			category = v[3:]
		case k == "limit" && limit == "" && v != "0" && decimalInRange(v, 100):
			limit = v
		case k == "offset" && offset == "" && decimalInRange(v, 1000000):
			offset = v
		default:
			return "", false
		}
	}
	return category + ":" + limit + ":" + offset, order && category != "" && limit != "" && offset != ""
}

func decimalInRange(v string, max uint64) bool {
	n, err := strconv.ParseUint(v, 10, 32)
	return err == nil && n <= max && (len(v) == 1 || v[0] != '0')
}

func (p Policy) mayRead(r *http.Request, relation string) bool {
	if r == nil || r.URL == nil || r.Method != http.MethodGet || r.ContentLength != 0 ||
		(r.Body != nil && r.Body != http.NoBody) || len(r.TransferEncoding) != 0 || len(r.Trailer) != 0 ||
		r.URL.RawPath != "" || r.URL.Opaque != "" || r.URL.User != nil || r.URL.Fragment != "" ||
		r.URL.Path != "/rest/v1/"+relation || !publicRelation.MatchString(relation) ||
		len(p.Secret) < 32 || r.Header.Get("X-SBI-Read-Consistency") != "eventual" {
		return false
	}
	for name, vs := range r.Header {
		if len(vs) != 1 {
			return false
		}
		switch name {
		case "Authorization", "X-Sbi-Read-Consistency", "User-Agent":
		case "Content-Type":
			if vs[0] != "application/json" {
				return false
			}
		case "Accept":
			if vs[0] != "*/*" && vs[0] != "application/json" {
				return false
			}
		case "Accept-Encoding":
			if vs[0] != "gzip" && vs[0] != "identity" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (p Policy) subject(auth string, now int64) string {
	token, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || len(token) > 8192 || strings.ContainsAny(token, "\r\n") {
		return ""
	}
	h, rest, ok := strings.Cut(token, ".")
	if !ok {
		return ""
	}
	body, sig, ok := strings.Cut(rest, ".")
	if !ok || len(sig) != 43 {
		return ""
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(sig)
	if err != nil {
		return ""
	}
	m := hmac.New(sha256.New, p.Secret)
	io.WriteString(m, token[:len(h)+1+len(body)])
	if !hmac.Equal(signature, m.Sum(nil)) {
		return ""
	}
	header := jwtObject(h)
	if claimString(header["alg"]) != "HS256" || header["crit"] != nil || header["b64"] != nil ||
		(header["typ"] != nil && claimString(header["typ"]) != "JWT") {
		return ""
	}
	claims := jwtObject(body)
	subject := claimString(claims["sub"])
	if claimString(claims["role"]) != "authenticated" || strings.TrimSpace(subject) == "" ||
		(p.Issuer != "" && claimString(claims["iss"]) != p.Issuer) {
		return ""
	}
	for _, name := range []string{"exp", "nbf", "iat"} {
		raw := claims[name]
		if raw == nil && name != "exp" {
			continue
		}
		t, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil || t < 0 || t > 9007199254740991 || (name == "exp") != (t > now) {
			return ""
		}
	}
	if p.Audience == "" || claimString(claims["aud"]) == p.Audience {
		return subject
	}
	var audiences []string
	if json.Unmarshal(claims["aud"], &audiences) != nil {
		return ""
	}
	for _, aud := range audiences {
		if aud == p.Audience {
			return subject
		}
	}
	return ""
}

func claimString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// Reject duplicate top-level fields rather than relying on the upstream JWT
// parser choosing the same occurrence of alg, role, sub or exp.
func jwtObject(segment string) map[string]json.RawMessage {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(segment)
	if err != nil || !utf8.Valid(raw) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	fields := make(map[string]json.RawMessage)
	for d.More() {
		tok, err := d.Token()
		name, ok := tok.(string)
		if err != nil || !ok || fields[name] != nil {
			return nil
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil
		}
		fields[name] = value
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return nil
	}
	if _, err := d.Token(); err != io.EOF {
		return nil
	}
	return fields
}
