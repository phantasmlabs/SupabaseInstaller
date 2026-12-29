//go:build integration

package haapps

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Only local, disposable credentials and an empty tmpfs bucket are used.
const objectStoreImage = "cgr.dev/chainguard/minio@sha256:8f5871e8b468f4495c6c25abd7823e8b41dd8e74eb3c6befc0447a22bcb24ad5"

func startObjectStore(t *testing.T, ctx context.Context, scope, dir string, cert, key []byte) func() {
	t.Helper()
	certs := filepath.Join(dir, "minio")
	if err := os.Mkdir(certs, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"public.crt": cert, "private.key": key} {
		if err := os.WriteFile(filepath.Join(certs, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"MINIO_ROOT_USER=" + os.Getenv("HA_STORAGE_S3_ACCESS_KEY_ID"), "MINIO_ROOT_PASSWORD=" + os.Getenv("HA_STORAGE_S3_SECRET_ACCESS_KEY")}
	raw, err := docker(ctx, env, "run", "-d", "--pull=never", "--network", scope, "--network-alias", "writer-c", "--user", currentUser(), "--tmpfs", "/data:mode=1777", "--mount", "type=bind,src="+certs+",dst=/cert", "-e", "MINIO_ROOT_USER", "-e", "MINIO_ROOT_PASSWORD", "-e", "MINIO_BROWSER=off", objectStoreImage, "server", "--certs-dir", "/cert", "/data")
	id := strings.TrimSpace(string(raw))
	if err != nil || !dockerID.MatchString(id) {
		t.Fatal("cannot start MinIO", err)
	}
	cleanup := func() {
		if _, err := docker(context.Background(), nil, "rm", "-fv", id); err != nil {
			t.Error("MinIO cleanup", err)
		}
	}
	_, err = docker(ctx, env, "run", "--rm", "--pull=never", "--network", scope, "--mount", "type=bind,src="+filepath.Join(dir, "pg-ca.crt")+",dst=/ca.crt,readonly", "-e", "NODE_EXTRA_CA_CERTS=/ca.crt", "-e", "MINIO_ROOT_USER", "-e", "MINIO_ROOT_PASSWORD", "--entrypoint", "node", storageImage, "-e", `
const { S3Client, CreateBucketCommand } = require('@aws-sdk/client-s3')
const s3=new S3Client({region:'us-east-1',endpoint:'https://writer-c:9000',forcePathStyle:true,maxAttempts:8,
 credentials:{accessKeyId:process.env.MINIO_ROOT_USER,secretAccessKey:process.env.MINIO_ROOT_PASSWORD}})
s3.send(new CreateBucketCommand({Bucket:'ha-objects'}),{abortSignal:AbortSignal.timeout(20000)}).finally(()=>s3.destroy())`)
	if err != nil {
		cleanup()
		t.Fatal("MinIO bucket initialization", err)
	}
	return cleanup
}

func verifySharedObjects(t *testing.T, ctx context.Context, scope string) {
	t.Helper()
	const check = `
const crypto=require("node:crypto")
const { S3Client,ListObjectsV2Command,GetObjectCommand }=require("@aws-sdk/client-s3")
const env=process.env
const s3 = new S3Client({endpoint:env.GLOBAL_S3_ENDPOINT,region:env.REGION,forcePathStyle:true})
const encode=o=>Buffer.from(JSON.stringify(o)).toString('base64url')
const token=encode({alg:"HS256",typ:"JWT"})+"."+encode({role:"service_role",iss:"supabase-manager",exp:Math.floor(Date.now()/1000)+60})
const authorization="Bearer "+token+"."+crypto.createHmac("sha256",env.AUTH_JWT_SECRET).update(token).digest('base64url')
const bucket="shared-test"
const path="/object/"+bucket+"/test.bin"
const payload=Buffer.from([0,255,1,65,66,67,10])
async function api(method,path,body,type="application/octet-stream"){
 const res=await fetch("http://127.0.0.1:5000"+path,{method,headers:{authorization,"content-type":type},body,signal:AbortSignal.timeout(8000)})
 if(!res.ok) throw new Error(method+" "+path+" "+res.status)
 return Buffer.from(await res.arrayBuffer())
}
async function run(){
 if (process.argv[1]==="write") {
  await api("POST","/bucket",JSON.stringify({id:bucket,name:bucket}),"application/json")
  await api("POST",path,Buffer.from("initial"))
  await api("PUT",path,payload)
 } else {
  if(!(await api("GET",path)).equals(payload)) throw new Error("cross-replica mismatch")
  const Bucket=env.GLOBAL_S3_BUCKET
  const list=await s3.send(new ListObjectsV2Command({Bucket}))
  for(const {Key} of list.Contents??[]) {
   const {Body}=await s3.send(new GetObjectCommand({Bucket,Key}))
   if(Buffer.from(await Body.transformToByteArray()).equals(payload)) return
  }
  throw new Error("object unavailable in MinIO")
 }
}
run().catch(e=>{console.log(e.message);process.exitCode=1}).finally(()=>s3.destroy())`
	for _, op := range []string{"write", "read"} {
		name := scope + "-storage-a-1"
		if op == "read" {
			// The upload replica must not be involved in the subsequent read.
			if _, err := docker(ctx, nil, "container", "stop", "--time", "5", name); err != nil {
				t.Fatal("could not stop upload replica", err)
			}
			name = scope + "-storage-a-2"
		}
		out, err := docker(ctx, nil, "exec", name, "node", "-e", check, op)
		if err != nil {
			t.Fatalf("Storage %s failed: %v %s", op, err, out)
		}
	}
}
