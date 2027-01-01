// Command check runs the SQL check on the load-test stack's database
// (docs/api-design.md 7.5, step 4c, R6 A): every rule that must hold
// whatever the load, one line each, and exit status 1 if any doesn't.
// The rush runner (go run ./loadtest/run rush) runs it after every rush;
// run it alone at any time:
//
//	go run ./loadtest/check
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/loadtest/internal/check"
	"github.com/bigmohyy/ticketsmaster-clone/loadtest/internal/stack"
)

func main() {
	dbURL := flag.String("db", stack.DefaultDatabaseURL, "the stack's Postgres")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := stack.Connect(ctx, *dbURL, "ticketsmaster-loadcheck")
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
	defer pool.Close()
	problems, err := check.Run(ctx, pool)
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
	check.Print(os.Stdout, problems)
	if len(problems) > 0 {
		fmt.Printf("the SQL check found %d problems\n", len(problems))
		os.Exit(1)
	}
	fmt.Println("the SQL check passed")
}
