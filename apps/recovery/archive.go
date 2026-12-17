package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/sio"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type Policy struct {
	Enabled                                           bool
	UTC                                               string
	Days                                              int
	Provider, Region, Bucket, Account, Access, Secret string
}

var invalid = errors.New("invalid policy")

func (p Policy) validate() error {
	if p.Days < 1 || p.Days > 3650 || !regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`).MatchString(p.UTC) {
		return invalid
	}
	if p.Provider == "Local" {
		return nil
	}
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`).MatchString(p.Bucket) || p.Access == "" || p.Secret == "" {
		return invalid
	}
	switch p.Provider {
	case "R2":
		if regexp.MustCompile(`^[a-f0-9]{32}$`).MatchString(p.Account) {
			return nil
		}
	case "S3", "OSS":
		if regexp.MustCompile(`^[a-z][a-z0-9-]{1,39}$`).MatchString(p.Region) {
			return nil
		}
	}
	return invalid
}
func (p Policy) remote() (*minio.Client, error) {
	if p.validate() != nil || p.Provider == "Local" {
		return nil, invalid
	}
	region := p.Region
	host := "s3." + region + ".amazonaws.com"
	lookup := minio.BucketLookupPath
	switch p.Provider {
	case "OSS":
		host = "oss-" + region + ".aliyuncs.com"
		lookup = minio.BucketLookupDNS
	case "R2":
		host = p.Account + ".r2.cloudflarestorage.com"
		region = "auto"
	}
	// Only an operator-provided local integration fixture may override TLS.
	test := os.Getenv("RECOVERY_LOCAL_MINIO") == "1"
	if test {
		host = "minio:9000"
		lookup = minio.BucketLookupPath
		region = "us-east-1"
	}
	return minio.New(host, &minio.Options{Creds: credentials.NewStaticV4(p.Access, p.Secret, ""), Region: region, Secure: !test, BucketLookup: lookup})
}
func config(id string) sio.Config {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(project + "/" + id))
	return sio.Config{Key: h.Sum(nil), MinVersion: sio.Version20}
}
func seal(data []byte) ([]byte, error) {
	var b bytes.Buffer
	_, e := sio.Encrypt(&b, bytes.NewReader(data), config("policy"))
	return b.Bytes(), e
}
func archive(dir, id string) error {
	f, e := os.OpenFile(id+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer os.Remove(id + ".tmp")
	defer f.Close()
	enc, e := sio.EncryptWriter(struct{ io.Writer }{f}, config(id))
	if e != nil {
		return e
	}
	t := tar.NewWriter(enc)
	if e = t.AddFS(os.DirFS(dir)); e != nil {
		return e
	}
	for _, close := range []func() error{t.Close, enc.Close, f.Sync, f.Close} {
		if e = close(); e != nil {
			return e
		}
	}
	return os.Rename(id+".tmp", id+".sio")
}
func unpack(src io.Reader, id, dir string) error {
	dec, e := sio.DecryptReader(src, config(id))
	if e != nil {
		return e
	}
	t := tar.NewReader(dec)
	for {
		h, e := t.Next()
		if e == io.EOF {
			_, e = io.Copy(io.Discard, dec)
			return e
		}
		if e != nil {
			return e
		}
		if !fs.ValidPath(strings.TrimSuffix(h.Name, "/")) {
			return invalid
		}
		dest := filepath.Join(dir, h.Name)
		switch h.Typeflag {
		case tar.TypeDir:
			if e = os.MkdirAll(dest, 0700); e != nil {
				return e
			}
		case tar.TypeReg:
			if e = os.MkdirAll(filepath.Dir(dest), 0700); e != nil {
				return e
			}
			f, e := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if e != nil {
				return e
			}
			_, e = io.Copy(f, t)
			ce := f.Close()
			if e != nil {
				return e
			}
			if ce != nil {
				return ce
			}
		default:
			return invalid
		}
	}
}
func object(id string) string { return "supabase-manager/" + project + "/" + id + ".sio" }
func upload(ctx context.Context, p Policy, id string) error {
	c, e := p.remote()
	if e != nil {
		return e
	}
	_, e = c.FPutObject(ctx, p.Bucket, object(id), id+".sio", minio.PutObjectOptions{ContentType: "application/octet-stream"})
	return e
}
func download(ctx context.Context, p Policy, id, dir string) error {
	c, e := p.remote()
	if e != nil {
		return e
	}
	obj, e := c.GetObject(ctx, p.Bucket, object(id), minio.GetObjectOptions{})
	if e != nil {
		return e
	}
	defer obj.Close()
	return unpack(obj, id, dir)
}
