package main

import (
	"slices"
	"testing"
	"time"
)

func TestDoubt(t *testing.T) {
	start := time.Now()
	at := func(s int) time.Time { return start.Add(time.Duration(s) * time.Second) }
	// The live database moves on by 10 every second.
	run := func(seconds int, copyAt func(s int) (uint64, bool)) (string, bool) {
		m := newMonitor()
		for s := range seconds {
			m.liveIsAt(at(s), uint64(100+10*s))
			for _, name := range []string{"unchanged", "changed"} {
				lsn, up := copyAt(s)
				m.copyIsAt(at(s), name, lsn, up)
			}
		}
		return m.doubt(at(seconds))
	}
	cases := []struct {
		name    string
		seconds int
		copyAt  func(s int) (uint64, bool)
		want    string
	}{
		{"keeping up", 40, func(s int) (uint64, bool) { return uint64(100 + 10*s), true }, ""},
		{"far behind but still moving", 40, func(s int) (uint64, bool) { return uint64(100 + s), true }, ""},
		{"held up for a few seconds", 40, func(s int) (uint64, bool) {
			if s > 35 {
				s = 35
			}
			return uint64(100 + 10*s), true
		}, ""},
		{"stopped", 40, func(s int) (uint64, bool) { return uint64(100 + 10*min(s, 20)), true }, "a copy stopped updating"},
		{"crashed, which each read notices by itself", 40, func(s int) (uint64, bool) { return 150, s < 10 }, ""},
	}
	for _, c := range cases {
		if got, _ := run(c.seconds, c.copyAt); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}

	quiet := newMonitor()
	for s := range 60 {
		quiet.liveIsAt(at(s), 100)
		quiet.copyIsAt(at(s), "unchanged", 100, true)
		quiet.copyIsAt(at(s), "changed", 100, true)
	}
	if got, _ := quiet.doubt(at(60)); got != "" {
		t.Errorf("quiet database: got %q", got)
	}
	if got, _ := quiet.doubt(at(80)); got == "" {
		t.Error("lost sight of the live database and did not say so")
	}
	if got, wait := newMonitor().doubt(start); got == "" || !wait {
		t.Error("counted reads before knowing anything")
	}
}

func TestNeverRead(t *testing.T) {
	m := newMonitor()
	m.tables = []string{"archive", "customers", "payments", "refunds"}
	m.views = map[string][]string{"daily": {"summary"}, "summary": {"refunds"}}
	got := m.neverRead([]string{"select * from public.payments", "select 'archive' from daily"})
	if !slices.Equal(got, []string{"archive", "customers"}) {
		t.Errorf("got %q", got)
	}
}

func TestShapeKey(t *testing.T) {
	same := []string{
		"select * from p where id in (1, 2) and note = 'a'",
		"SELECT * FROM p WHERE id IN (7) /* request 9 */ AND note = 'b'",
	}
	if shapeKey(same[0]) != shapeKey(same[1]) {
		t.Errorf("%q and %q", shapeKey(same[0]), shapeKey(same[1]))
	}
	if shapeKey("select a from p") == shapeKey("select b from p") {
		t.Error("different queries got one key")
	}
}
