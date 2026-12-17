//go:build sociallab

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"log"
	"net/http"
	"os"

	"supabase-manager/apps/manager/internal/authadmin"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/socialstate"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/social"
)

func labRSA(name string) *rsa.PrivateKey {
	data, err := os.ReadFile("/run/alipay/" + name + ".key")
	if err != nil {
		panic(err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		panic("missing RSA key")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		panic(err)
	}
	return k.(*rsa.PrivateKey)
}

func serveK3sManager() {
	ctx := context.Background()
	const master = "/data/master.key"
	raw, err := os.ReadFile(master)
	if errors.Is(err, os.ErrNotExist) {
		raw = make([]byte, 32)
		rand.Read(raw)
		err = os.WriteFile(master, raw, 0600)
	}
	if err != nil {
		panic(err)
	}
	cipher, err := secrets.NewCipher(raw)
	if err != nil {
		panic(err)
	}
	db, err := store.Open("/data/manager.db")
	if err != nil {
		panic(err)
	}
	defer db.Close()
	auth := authadmin.New(db, cipher, nil, nil)
	auth.SocialOrigin = os.Getenv("SOCIAL_GATEWAY_ORIGIN")
	if err = auth.BindK3sSocial(ctx, os.Getenv("K3S_SOCIAL_BINDING_FILE")); err != nil {
		panic(err)
	}
	for _, provider := range []string{"wechat", "weibo", "alipay", "taobao", "douyin", "tiktok"} {
		current, err := auth.Social(ctx, auth.K3sID(), provider, nil)
		if err != nil {
			panic(err)
		}
		if current.Registered {
			if !current.Enabled || current.NeedsSync {
				panic("saved provider changed")
			}
			continue
		}
		credentials := contracts.SocialCredentials{AppID: "1234567890123456", AppSecret: "fake"}
		switch provider {
		case "wechat":
			credentials.AppID = "wx12345678"
		case "alipay":
			pub, err := x509.MarshalPKIXPublicKey(&labRSA("platform").PublicKey)
			if err != nil {
				panic(err)
			}
			credentials.AppSecret = base64.StdEncoding.EncodeToString(x509.MarshalPKCS1PrivateKey(labRSA("app")))
			credentials.PublicKey = base64.StdEncoding.EncodeToString(pub)
		}
		input := authadmin.SocialInput{SocialCredentials: credentials, Enabled: true, Revision: current.Revision}
		if _, err = auth.Social(ctx, auth.K3sID(), provider, &input); err != nil {
			log.Fatal(provider, ": ", err)
		}
	}
	ledger, err := socialstate.Configured("/data/grants.db", cipher)
	if err != nil {
		panic(err)
	}
	defer ledger.Close()
	listener, err := social.ListenRemote(":8443", "/run/social-tls")
	if err != nil {
		panic(err)
	}
	handler := auth.SocialBridge(ledger)
	go func() { log.Fatal(http.Serve(listener, handler)) }()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	log.Fatal(http.ListenAndServe(":8080", mux))
}
