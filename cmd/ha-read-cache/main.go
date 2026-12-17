package main

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
	"supabase-manager/internal/hareadcache"
)

func secret(key string) string {
	b, err := os.ReadFile(os.Getenv(key))
	if err != nil || len(b) == 0 {
		log.Fatal("missing secret file for ", key)
	}
	return strings.TrimSpace(string(b))
}
func main() {
	ns := os.Getenv("CACHE_NAMESPACE")
	ttl, err := time.ParseDuration(os.Getenv("CACHE_TTL"))
	if err != nil || ttl < time.Second || ttl%time.Second != 0 || ttl > 30*time.Second || !regexp.MustCompile("^[0-9a-f]{32}$").MatchString(ns) {
		log.Fatal("invalid namespace or TTL")
	}
	origin, err := url.Parse(os.Getenv("CACHE_ORIGIN"))
	if err != nil || origin.Scheme != "http" || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		log.Fatal("invalid cache origin")
	}
	policy := hareadcache.Policy{Secret: []byte(secret("CACHE_JWT_FILE")), Relation: os.Getenv("CACHE_RELATION"), Issuer: os.Getenv("CACHE_ISSUER"), Audience: os.Getenv("CACHE_AUDIENCE")}
	if len(policy.Secret) < 32 || !regexp.MustCompile("^[a-z_][a-z0-9_]{0,62}$").MatchString(policy.Relation) {
		log.Fatal("invalid JWT configuration or relation")
	}
	opts, err := redis.ParseURL(secret("CACHE_REDIS_FILE"))
	if err != nil || opts.Network != "tcp" {
		log.Fatal("invalid Redis URL")
	}
	opts.DialTimeout = 100 * time.Millisecond
	opts.ReadTimeout = 30 * time.Millisecond
	opts.WriteTimeout = 30 * time.Millisecond
	opts.PoolTimeout = 20 * time.Millisecond
	opts.MaxRetries = -1
	opts.PoolSize = 24
	db := redis.NewClient(opts)
	defer db.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	var closers []func()
	defer func() {
		for _, closePool := range closers {
			closePool()
		}
	}()
	split := os.Getenv("CACHE_SHARDS")
	if split != "" && split != "2" {
		log.Fatal("invalid shard count")
	}
	p0 := os.Getenv("CACHE_SHARD_P0")
	seat := os.Getenv("CACHE_SEAT")
	switch p0 {
	case "", "off":
	case "on":
		if split != "2" || (seat != "0" && seat != "1" && seat != "2") {
			log.Fatal("shard P0 requires two shards and a seat 0..2")
		}
	default:
		log.Fatal("invalid shard P0 mode")
	}
	makeProxy := func(prefix, ns string, origin *url.URL, shard int) *hareadcache.Proxy {
		c := hareadcache.New(ctx, origin, policy, ns, ttl, db)
		c.P0 = p0 == "on"
		if split == "2" {
			if os.Getenv("CACHE_P6") != "on" || os.Getenv(prefix+"READ_POOL") == "" || os.Getenv(prefix+"BATCH_FILE") == "" || os.Getenv(prefix+"ORDER_REPLICAS_FILE") == "" {
				log.Fatal("shards require P6, read pools, order replicas and batch writers")
			}
			c.ShardPrimary = endpoint(prefix + "PRIMARY")
		}
		switch os.Getenv("CACHE_P6") {
		case "", "off":
		case "on":
			if os.Getenv("CACHE_COMMERCE") != "on" {
				log.Fatal("P6 requires commerce mode")
			}
			c.EnableP6()
		default:
			log.Fatal("invalid P6 mode")
		}
		dsn := secret(prefix + "DATABASE_FILE")
		switch os.Getenv("CACHE_COMMERCE") {
		case "", "off":
			go hareadcache.Watch(ctx, dsn, policy.Relation, c.Ready, c.Invalidate)
		case "on":
			if policy.Relation != "sbi_products" {
				log.Fatal("unexpected commerce relation")
			}
			if origins := os.Getenv(prefix + "READ_POOL"); origins != "" {
				c.EnableCommerce(40, 16)
				if err := c.EnableReadPool(origins); err != nil {
					log.Fatal("invalid read pool")
				}
			} else {
				c.EnableCommerce(24, 16)
			}
			if os.Getenv(prefix+"ORDER_REPLICAS_FILE") != "" {
				if err := c.EnableOrderReplicas(ctx, secret(prefix+"ORDER_REPLICAS_FILE")); err != nil {
					log.Fatal("invalid order replicas")
				}
				closers = append(closers, c.CloseOrderReplicas)
			}
			if os.Getenv(prefix+"BATCH_FILE") != "" {
				if err := c.EnableBatchWriter(ctx, secret(prefix+"BATCH_FILE")); err != nil {
					log.Fatal("invalid batch database configuration")
				}
			}
			if c.P0 {
				if err := c.EnableWriteCombining(int(seat[0]-'0'), shard); err != nil {
					log.Fatal("invalid write combining configuration")
				}
			}
			go hareadcache.WatchCommerce(ctx, dsn, policy.Relation, c.Ready, c.Invalidate, c.InvalidateOrder, c.Stock)
		default:
			log.Fatal("invalid commerce mode")
		}

		return c
	}
	mux := http.NewServeMux()
	var handler http.Handler
	if split == "2" {
		other := endpoint("CACHE_SECOND_ORIGIN")
		if other.Host == origin.Host {
			log.Fatal("duplicate shard origin")
		}
		first := makeProxy("CACHE_", ns+"-0", origin, 0)
		second := makeProxy("CACHE_SECOND_", ns+"-1", other, 1)
		if first.ShardPrimary.Host == second.ShardPrimary.Host {
			log.Fatal("duplicate shard primary")
		}
		shards := hareadcache.CommerceShards{first, second}
		if first.P0 {
			shards.StartResourceAllocator(ctx)
		}
		handler = shards
		mux.HandleFunc("GET /metrics", first.Metrics)
		mux.HandleFunc("GET /metrics/1", second.Metrics)
	} else {
		c := makeProxy("CACHE_", ns, origin, 0)
		handler = c
		mux.HandleFunc("GET /metrics", c.Metrics)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	admin := &http.Server{Addr: "127.0.0.1:9902", Handler: mux, ReadHeaderTimeout: 3 * time.Second}
	server := &http.Server{Addr: ":8081", Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	for _, srv := range []*http.Server{admin, server} {
		go func() {
			if err := srv.ListenAndServe(); err != http.ErrServerClosed {
				log.Fatal(err)
			}
		}()
	}
	<-ctx.Done()
	stop, done := context.WithTimeout(context.Background(), 25*time.Second)
	defer done()
	_ = server.Shutdown(stop)
	_ = admin.Shutdown(stop)
}

func endpoint(key string) *url.URL {
	u, err := url.Parse(os.Getenv(key))
	if err != nil || u.Scheme != "http" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		log.Fatal("invalid shard endpoint ", key)
	}
	return u
}
