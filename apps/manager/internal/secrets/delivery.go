package secrets

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Manager-configured webhooks are write-only credentials. URL paths and query
// strings often contain bearer tokens, so seal both fields in one envelope.
type Delivery struct {
	Endpoint  string `json:"endpoint"`
	Key       string `json:"key"`
	Heartbeat bool   `json:"heartbeat"`
}

var hostLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
var topLabel = regexp.MustCompile(`^[a-zA-Z]{2,63}$`)
var invalidDelivery = errors.New("invalid notification credentials")

func (d Delivery) Valid() bool {
	u, e := url.Parse(d.Endpoint)
	if e != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.Hostname() == "" || len(u.Hostname()) > 253 ||
		u.Port() != "" && u.Port() != "443" || len(d.Endpoint) > 2048 || strings.ContainsAny(d.Endpoint, "# \r\n\t\\") ||
		len(d.Key) < 32 || len(d.Key) > 512 || strings.TrimSpace(d.Key) != d.Key || strings.ContainsAny(d.Key, "\r\n\x00") {
		return false
	}
	labels := strings.Split(strings.ToLower(u.Hostname()), ".")
	if len(labels) < 2 || !topLabel.MatchString(labels[len(labels)-1]) {
		return false
	}
	for _, label := range labels {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	switch labels[len(labels)-1] {
	case "local", "internal", "localhost", "arpa", "onion":
		return false
	}
	return true
}

func (c *Cipher) SealDelivery(id string, rev int64, d Delivery) (Envelope, error) {
	if c == nil || id == "" || rev < 1 || !d.Valid() {
		return Envelope{}, invalidDelivery
	}
	data, e := json.Marshal(d)
	if e != nil {
		return Envelope{}, invalidDelivery
	}
	defer clear(data)
	return c.Encrypt(id, fmt.Sprintf("cluster-alert-delivery/%d", rev), data)
}
func (c *Cipher) OpenDelivery(id string, rev int64, env Envelope) (Delivery, error) {
	if c == nil || id == "" || rev < 1 {
		return Delivery{}, invalidDelivery
	}
	data, e := c.Decrypt(id, fmt.Sprintf("cluster-alert-delivery/%d", rev), env)
	defer clear(data)
	var d Delivery
	if e != nil || json.Unmarshal(data, &d) != nil || !d.Valid() {
		return Delivery{}, invalidDelivery
	}
	return d, nil
}
