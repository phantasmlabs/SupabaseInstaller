package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"supabase-manager/internal/hamanagement"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "check" && os.Args[1] != "serve" && os.Args[1] != "prepare-next-term" {
		fmt.Fprintln(os.Stderr, "usage: ha-management check|serve|prepare-next-term --config-dir PATH")
		os.Exit(2)
	}
	flags := flag.NewFlagSet("ha-management", flag.ExitOnError)
	config := flags.String("config-dir", "", "private configuration directory")
	flags.Parse(os.Args[2:])
	if flags.NArg() != 0 || *config == "" {
		flags.Usage()
		os.Exit(2)
	}
	if os.Args[1] == "prepare-next-term" {
		doc, err := hamanagement.PrepareNextTerm(*config, os.Stdin)
		if err == nil {
			_, err = os.Stdout.Write(append(doc, '\n'))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "management proposal unavailable")
			os.Exit(1)
		}
		return
	}
	if os.Args[1] == "check" {
		if err := hamanagement.Check(*config); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("ha-management-v1-ready")
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := hamanagement.Serve(ctx, *config); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
