package httpapi

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var sshFingerprint = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)
var sshLogin = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

type sshRequest struct {
	Action      string            `json:"action"`
	Name        string            `json:"name,omitempty"`
	Host        string            `json:"host,omitempty"`
	Port        uint16            `json:"port,omitempty"`
	User        string            `json:"user,omitempty"`
	Origin      string            `json:"origin,omitempty"`
	Fingerprint string            `json:"fingerprint,omitempty"`
	PrivateKey  string            `json:"privateKey,omitempty"`
	Approval    string            `json:"approval,omitempty"`
	S3          map[string]string `json:"s3,omitempty"`
}

// The response is deliberately separate from the command. Never reflect key material.
type sshProject struct {
	Name        string `json:"name"`
	Host        string `json:"host"`
	Port        uint16 `json:"port"`
	User        string `json:"user"`
	Origin      string `json:"origin"`
	Fingerprint string `json:"fingerprint"`
	Approval    string `json:"approval,omitempty"`
	Expires     int64  `json:"expires,omitempty"`
	Cluster     string `json:"cluster,omitempty"`
	Phase       string `json:"phase"`
	Error       string `json:"error,omitempty"`
}
type sshResult struct {
	Busy        *bool        `json:"busy"`
	Ready       *bool        `json:"ready"`
	Projects    []sshProject `json:"projects"`
	Error       string       `json:"error,omitempty"`
	Fingerprint string       `json:"fingerprint,omitempty"`
}

func readSSHRequest(r io.Reader, c *sshRequest) bool {
	d := json.NewDecoder(r)
	fields := map[string]any{"name": &c.Name, "action": &c.Action, "host": &c.Host, "port": &c.Port, "user": &c.User, "origin": &c.Origin, "privateKey": &c.PrivateKey, "fingerprint": &c.Fingerprint, "approval": &c.Approval, "s3": &c.S3}
	if tok, e := d.Token(); e != nil || tok != json.Delim('{') {
		return false
	}
	for d.More() {
		tok, e := d.Token()
		k, ok := tok.(string)
		if !ok || e != nil || fields[k] == nil {
			return false
		}
		if k == "s3" {
			if tok, e := d.Token(); e != nil || tok != json.Delim('{') {
				return false
			}
			c.S3 = map[string]string{}
			for d.More() {
				tok, e := d.Token()
				key, ok := tok.(string)
				var val string
				if e != nil || !ok || c.S3[key] != "" || d.Decode(&val) != nil || len(val) == 0 || len(val) > 4096 {
					return false
				}
				c.S3[key] = val
			}
			if tok, e := d.Token(); e != nil || tok != json.Delim('}') || len(c.S3) != 5 {
				return false
			}
			for _, k := range []string{"endpoint", "region", "bucket", "accessKeyId", "secretAccessKey"} {
				if c.S3[k] == "" {
					return false
				}
			}
		} else if d.Decode(fields[k]) != nil {
			return false
		}
		delete(fields, k)
	}
	if tok, e := d.Token(); e != nil || tok != json.Delim('}') || d.Decode(new(any)) != io.EOF {
		return false
	}
	required := map[string]string{"fingerprint": "host port", "plan": "name host port user origin fingerprint privateKey", "apply": "name approval privateKey", "inspect": "name privateKey"}[c.Action]
	if required == "" {
		return false
	}
	if c.S3 != nil && (c.Action == "plan" || c.Action == "apply") {
		required += " s3"
	}
	for _, k := range strings.Fields(required) {
		if fields[k] != nil {
			return false
		}
	}
	if len(fields) != 9-len(strings.Fields(required)) {
		return false
	}
	if c.Action == "fingerprint" || c.Action == "plan" {
		ip, e := netip.ParseAddr(c.Host)
		if e != nil || !ip.Is4() || !ip.IsGlobalUnicast() || c.Host == "100.100.100.200" || c.Host == "168.63.129.16" || c.Port == 0 {
			return false
		}
		if c.Action == "fingerprint" {
			return true
		}
		if !sshLogin.MatchString(c.User) || !sshFingerprint.MatchString(c.Fingerprint) || !strings.HasPrefix(c.Origin, "https://") || len(c.Origin) > 255 {
			return false
		}
		for _, label := range strings.Split(strings.TrimPrefix(c.Origin, "https://"), ".") {
			if !aliyunDNSLabel.MatchString(label) {
				return false
			}
		}
	}
	return aliyunName.MatchString(c.Name) && len(c.PrivateKey) > 64 && len(c.PrivateKey) < 32768 && strings.HasPrefix(c.PrivateKey, "-----BEGIN ") && strings.Contains(c.PrivateKey, "PRIVATE KEY-----") && (c.Action != "apply" || aliyunApproval.MatchString(c.Approval))
}

func sshDeployHandler(socket, local string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if u, ok := IdentityFromContext(r.Context()); !ok || u.MustChangePassword {
			writeError(w, 403, "PASSWORD_CHANGE_REQUIRED", "Change your password before managing servers")
			return
		}
		var c sshRequest
		if r.Method == http.MethodPost {
			if !readSSHRequest(http.MaxBytesReader(w, r.Body, 96<<10), &c) {
				writeError(w, 400, "INVALID_SSH_REQUEST", "Check the server, SSH credentials and deployment inputs.")
				return
			}
			if local != "" && c.Name == local {
				writeError(w, 409, "PROJECT_IN_USE", "This project is already managed on this host.")
				return
			}
		} else {
			c.Action = "status"
		}
		fail := func() {
			writeError(w, 503, "SSH_DEPLOY_OFFLINE", "Server deployment service unavailable. Refresh before retrying.")
		}
		if !filepath.IsAbs(socket) {
			fail()
			return
		}
		dialer := net.Dialer{Timeout: 2 * time.Second}
		conn, err := dialer.DialContext(r.Context(), "unix", socket)
		if err != nil {
			fail()
			return
		}
		defer conn.Close()
		if conn.SetDeadline(time.Now().Add(65*time.Second)) != nil || json.NewEncoder(conn).Encode(c) != nil {
			fail()
			return
		}
		line, err := bufio.NewReader(io.LimitReader(conn, 256<<10)).ReadBytes('\n')
		var out sshResult
		if err != nil || json.Unmarshal(line, &out) != nil || !safeAliyunMessage(out.Error) {
			fail()
			return
		}
		if out.Error != "" {
			for _, secret := range []string{c.PrivateKey, c.S3["secretAccessKey"], c.S3["accessKeyId"]} {
				if secret != "" && strings.Contains(out.Error, secret) {
					fail()
					return
				}
			}
			writeError(w, 409, "SSH_DEPLOY_BLOCKED", out.Error)
			return
		}
		if c.Action == "fingerprint" {
			if !sshFingerprint.MatchString(out.Fingerprint) {
				fail()
				return
			}
			writeJSON(w, 200, map[string]string{"fingerprint": out.Fingerprint})
			return
		}
		if out.Ready == nil || out.Busy == nil || out.Projects == nil || len(out.Projects) > 100 {
			fail()
			return
		}
		for _, row := range out.Projects {
			if !safeAliyunMessage(row.Error) || !aliyunName.MatchString(row.Name) || !sshFingerprint.MatchString(row.Fingerprint) {
				fail()
				return
			}
		}
		writeJSON(w, 200, out)
	}
}
