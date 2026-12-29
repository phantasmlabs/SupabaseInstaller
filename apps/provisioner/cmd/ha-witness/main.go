package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"supabase-manager/internal/hawitness"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "check" && os.Args[1] != "serve" && os.Args[1] != "prepare-next-term" && os.Args[1] != "verify-next-term" {
		fmt.Fprintln(os.Stderr, "usage: ha-witness check|serve|prepare-next-term|verify-next-term --config-dir PATH --state-dir PATH")
		os.Exit(2)
	}
	flags := flag.NewFlagSet("ha-witness", flag.ExitOnError)
	config := flags.String("config-dir", "", "private configuration directory")
	state := flags.String("state-dir", "", "persistent private witness journal")
	flags.Parse(os.Args[2:])
	if flags.NArg() != 0 || *config == "" || *state == "" {
		flags.Usage()
		os.Exit(2)
	}
	if os.Args[1] == "prepare-next-term" || os.Args[1] == "verify-next-term" {
		prepare := hawitness.PrepareNextTerm
		if os.Args[1] == "verify-next-term" {
			prepare = hawitness.VerifyNextTerm
		}
		doc, err := prepare(*config, *state, os.Stdin)
		if err == nil {
			_, err = os.Stdout.Write(append(doc, '\n'))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "witness proposal unavailable")
			os.Exit(1)
		}
		return
	}
	if os.Args[1] == "check" {
		if err := hawitness.Check(*config, *state); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("ha-witness-v1-ready")
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := hawitness.Serve(ctx, *config, *state); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
