package main

import (
	"encoding/json"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const (
	copyLimit = 4 * time.Second
	liveLimit = time.Second
)

func main() {
	listen := flag.String("listen", ":6432", "address the app connects to")
	live := flag.String("live", "", "live database, host:port")
	unchanged := flag.String("unchanged", "", "unchanged copy, host:port")
	changed := flag.String("changed", "", "changed copy, host:port")
	user := flag.String("user", "", "user for the copies, the same one the app uses")
	db := flag.String("db", "", "database name")
	flag.Parse()
	if *live == "" || *unchanged == "" || *changed == "" || *user == "" || *db == "" {
		log.Fatal("-live, -unchanged, -changed, -user and -db are required")
	}

	// An environment variable, because flags are visible to every process.
	password := os.Getenv("PGPASSWORD")
	database := func(name, addr string, limit time.Duration) func() *copyConn {
		server := &copyServer{name: name, addr: addr, user: *user, password: password, db: *db,
			live: name == "live", limit: limit}
		return func() *copyConn { return &copyConn{server: server} }
	}
	// A database that cannot be reached is only logged. The app must keep
	// working without its copies.
	check := newChecker(database("live", *live, liveLimit),
		database("unchanged", *unchanged, copyLimit), database("changed", *changed, copyLimit))
	p := &proxy{live: *live, user: *user, db: *db, check: check}

	l, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		for {
			app, err := l.Accept()
			if err != nil {
				return
			}
			go p.serve(app)
		}
	}()

	// One report per line: a running total every few seconds, then the last.
	out := json.NewEncoder(os.Stdout)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	for {
		select {
		case <-time.After(5 * time.Second):
			out.Encode(check.report())
		case <-stop:
			out.Encode(check.report())
			return
		}
	}
}
