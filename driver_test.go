package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// These run the most used Go driver, with its default settings, through a
// running tool. test/run.py starts one and sets the address.
func connect(t *testing.T, change func(*pgx.ConnConfig)) (*pgx.Conn, error) {
	t.Helper()
	address := os.Getenv("PGREHEARSE_TEST_URL")
	if address == "" {
		t.Skip("PGREHEARSE_TEST_URL is not set")
	}
	config, err := pgx.ParseConfig(address)
	if err != nil {
		t.Fatal(err)
	}
	if change != nil {
		change(config)
	}
	conn, err := pgx.ConnectConfig(context.Background(), config)
	if err == nil {
		t.Cleanup(func() { conn.Close(context.Background()) })
	}
	return conn, err
}

func mustConnect(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := connect(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestDriverWrongPassword(t *testing.T) {
	_, err := connect(t, func(c *pgx.ConnConfig) { c.Password = "wrong" })
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || refused.Code != "28P01" {
		t.Errorf("got %v", err)
	}
}

func TestDriverReusableQueries(t *testing.T) {
	conn := mustConnect(t)
	for id := range 200 {
		var got, amount int64
		var at time.Time
		err := conn.QueryRow(context.Background(),
			"select id, amount, created_at from payments where id = $1", id+1).Scan(&got, &amount, &at)
		if err != nil || got != int64(id+1) || at.IsZero() {
			t.Fatalf("id %d: got %d, %v", id+1, got, err)
		}
	}
}

func TestDriverTransaction(t *testing.T) {
	conn, ctx := mustConnect(t), context.Background()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var before, after int64
	tx.QueryRow(ctx, "select balance from merchants where id = $1", 1).Scan(&before)
	tx.Exec(ctx, "update merchants set balance = balance + 5 where id = $1", 1)
	tx.QueryRow(ctx, "select balance from merchants where id = $1", 1).Scan(&after)
	if err := tx.Rollback(ctx); err != nil || after != before+5 {
		t.Errorf("before %d, after %d, %v", before, after, err)
	}
}

func TestDriverErrorThenCarryOn(t *testing.T) {
	conn, ctx := mustConnect(t), context.Background()
	var n int
	if err := conn.QueryRow(ctx, "select 1 / $1::int", 0).Scan(&n); err == nil {
		t.Error("dividing by zero worked")
	}
	if err := conn.QueryRow(ctx, "select 6 / $1::int", 2).Scan(&n); err != nil || n != 3 {
		t.Errorf("got %d, %v", n, err)
	}
}

func TestDriverManyAtOnce(t *testing.T) {
	conn := mustConnect(t)
	batch := &pgx.Batch{}
	for id := range 50 {
		batch.Queue("select id from payments where id = $1", id+1)
	}
	results := conn.SendBatch(context.Background(), batch)
	defer results.Close()
	for id := range 50 {
		var got int
		if err := results.QueryRow().Scan(&got); err != nil || got != id+1 {
			t.Fatalf("got %d, %v", got, err)
		}
	}
}

func TestDriverLargeResult(t *testing.T) {
	conn := mustConnect(t)
	rows, err := conn.Query(context.Background(), "select id, reference from payments where id <= $1 order by id", 200000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	if rows.Err() != nil || n != 200000 {
		t.Errorf("%d rows, %v", n, rows.Err())
	}
}

func TestDriverLargeRequest(t *testing.T) {
	conn := mustConnect(t)
	var n int
	err := conn.QueryRow(context.Background(), "select length($1::text)", strings.Repeat("x", 3<<20)).Scan(&n)
	if err != nil || n != 3<<20 {
		t.Errorf("got %d, %v", n, err)
	}
}

func TestDriverBulkCopy(t *testing.T) {
	conn, ctx := mustConnect(t), context.Background()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	n, err := tx.CopyFrom(ctx, pgx.Identifier{"refunds"}, []string{"id", "payment_id", "amount"},
		pgx.CopyFromSlice(5000, func(i int) ([]any, error) { return []any{int64(900000 + i), int64(1), int64(1)}, nil }))
	if err != nil || n != 5000 {
		t.Errorf("copied %d, %v", n, err)
	}
}

func TestDriverCancel(t *testing.T) {
	conn := mustConnect(t)
	sent := time.AfterFunc(300*time.Millisecond, func() { conn.PgConn().CancelRequest(context.Background()) })
	defer sent.Stop()
	start := time.Now()
	_, err := conn.Exec(context.Background(), "select pg_sleep(20)")
	var stopped *pgconn.PgError
	if !errors.As(err, &stopped) || stopped.Code != "57014" || time.Since(start) > 5*time.Second {
		t.Errorf("after %v: %v", time.Since(start), err)
	}
	if err := conn.Ping(context.Background()); err != nil {
		t.Errorf("connection not usable after a cancel: %v", err)
	}
}

func TestDriverReadInPieces(t *testing.T) {
	conn, ctx := mustConnect(t), context.Background()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	tx.Exec(ctx, "declare page cursor for select id from payments order by id")
	for _, first := range []int{1, 101} {
		rows, _ := tx.Query(ctx, "fetch 100 from page")
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
		if err != nil || len(ids) != 100 || ids[0] != first {
			t.Errorf("%d rows, %v", len(ids), err)
		}
	}
}

func TestDriverOwnSettings(t *testing.T) {
	conn, ctx := mustConnect(t), context.Background()
	conn.Exec(ctx, "set timezone = 'Asia/Tokyo'")
	var zone string
	if err := conn.QueryRow(ctx, "select current_setting('timezone')").Scan(&zone); err != nil || zone != "Asia/Tokyo" {
		t.Errorf("got %q, %v", zone, err)
	}
}

// TestToolCrash plays ten app connections that reconnect when they lose the
// database, while run.py kills the tool.
func TestToolCrash(t *testing.T) {
	address := os.Getenv("PGREHEARSE_CRASH_URL")
	if address == "" {
		t.Skip("PGREHEARSE_CRASH_URL is not set")
	}
	const clients = 10
	type seen struct {
		requests, failed int
		outage           time.Duration
	}
	results := make(chan seen, clients)
	end := time.Now().Add(12 * time.Second)
	for range clients {
		go func() {
			var s seen
			var conn *pgx.Conn
			lastGood := time.Now()
			for time.Now().Before(end) {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				var err error
				if conn == nil {
					conn, err = pgx.Connect(ctx, address)
				}
				if err == nil {
					var id int
					err = conn.QueryRow(ctx, "select id from payments where id = $1", 7).Scan(&id)
				}
				cancel()
				s.requests++
				if err != nil {
					s.failed++
					if conn != nil {
						conn.Close(context.Background())
						conn = nil
					}
				} else {
					s.outage = max(s.outage, time.Since(lastGood))
					lastGood = time.Now()
				}
				time.Sleep(5 * time.Millisecond)
			}
			results <- s
		}()
	}
	var all seen
	for range clients {
		s := <-results
		all.requests += s.requests
		all.failed += s.failed
		all.outage = max(all.outage, s.outage)
	}
	t.Logf("%d requests, %d failed, longest time without an answer %v", all.requests, all.failed, all.outage.Round(time.Millisecond))
}
