package main

import (
	"bytes"
	"context"
	"github.com/minio/minio-go/v7"
	"os"
	"testing"
	"time"
)

func TestArchive(t *testing.T) {
	t.Chdir(t.TempDir())
	key = make([]byte, 32)
	must(os.MkdirAll("src/empty", 0700))
	must(os.WriteFile("src/check", []byte("sample"), 0600))
	if e := archive("src", "point"); e != nil {
		t.Fatal(e)
	}
	data, e := os.ReadFile("point.sio")
	if e != nil {
		t.Fatal(e)
	}
	if e = unpack(bytes.NewReader(data), "point", "dst"); e != nil {
		t.Fatal(e)
	}
	if b, _ := os.ReadFile("dst/check"); string(b) != "sample" {
		t.Fatal("missing file")
	}
	if _, e = os.Stat("dst/empty"); e != nil {
		t.Fatal(e)
	}
	data[len(data)-1] ^= 1
	if unpack(bytes.NewReader(data), "point", "bad") == nil {
		t.Fatal("accepted tampering")
	}
}
func TestRetention(t *testing.T) {
	t.Chdir(t.TempDir())
	now := time.Now()
	old := now.AddDate(0, 0, -31)
	points := []Entry{{ID: "latest", At: old}, {ID: "expired", At: old}, {ID: "recent", At: now}, {ID: "legacy", At: old, Legacy: true}, {ID: "failed", At: old, Destination: "S3"}}
	for _, b := range points {
		must(os.WriteFile(b.ID+".sio", nil, 0600))
	}
	keep, e := expire(context.Background(), Policy{Days: 30}, now, points)
	if e != nil || len(keep) != 4 {
		t.Fatal(keep, e)
	}
	if _, e = os.Stat("expired.sio"); !os.IsNotExist(e) {
		t.Fatal("expired not removed")
	}
}
func TestMinio(t *testing.T) {
	if os.Getenv("RECOVERY_LOCAL_MINIO") != "1" {
		t.Skip()
	}
	p := Policy{Days: 7, UTC: "00:00", Provider: "S3", Bucket: "recovery-test", Region: "us-east-1", Access: "minioadmin", Secret: "minioadmin"}
	c, e := p.remote()
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	if ok, _ := c.BucketExists(ctx, p.Bucket); !ok {
		if e = c.MakeBucket(ctx, p.Bucket, minio.MakeBucketOptions{}); e != nil {
			t.Fatal(e)
		}
	}

	t.Chdir(t.TempDir())
	project = "smoke"
	key = make([]byte, 32)
	must(os.Mkdir("source", 0700))
	must(os.WriteFile("source/row", []byte("65127"), 0600))
	for _, provider := range []string{"S3", "R2", "OSS"} {
		t.Run(provider, func(t *testing.T) {
			p.Provider = provider
			p.Account = "0123456789abcdef0123456789abcdef"
			id := provider + "-probe"
			if e := archive("source", id); e != nil {
				t.Fatal(e)
			}
			if e := upload(ctx, p, id); e != nil {
				t.Fatal(e)
			}
			if e := download(ctx, p, id, provider); e != nil {
				t.Fatal(e)
			}
			b, e := os.ReadFile(provider + "/row")
			if e != nil || string(b) != "65127" {
				t.Fatal(e)
			}
			keep, e := expire(ctx, p, time.Now(), []Entry{{ID: "latest"}, {ID: id, At: time.Now().AddDate(0, 0, -9), Remote: true, Destination: p.dest()}})
			if e != nil || len(keep) != 1 {
				t.Fatal(e)
			}
			if _, e = c.StatObject(ctx, p.Bucket, object(id), minio.StatObjectOptions{}); minio.ToErrorResponse(e).Code != "NoSuchKey" {
				t.Fatal(e)
			}
		})
	}
}
